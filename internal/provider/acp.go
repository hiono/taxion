package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxACPOutputBytes        = 4 * 1024 * 1024
	maxACPResultCacheBytes   = 64 * 1024 * 1024
	maxACPResultCacheEntries = 256
	maxACPResultRetention    = 15 * time.Minute
)

var errACPWriteNotDispatched = errors.New("ACP request was cancelled before dispatch")

var errACPProcessFailed = errors.New("ACP process exited unsuccessfully")
var errACPProcessTerminated = errors.New("ACP process was interrupted; operation outcome may be unknown")
var errACPOutputUnconfirmed = errors.New("ACP stdout did not finish draining after process exit")
var errACPStdoutClosed = errors.New("ACP stdout closed")
var errACPTransportFailed = errors.New("ACP transport failed")

// ErrACPInvalidForm identifies a schema the form handler cannot present.
var ErrACPInvalidForm = errors.New("invalid or unsupported ACP form schema")

const maxACPQueuedUpdateBytes = 8 * 1024 * 1024

// ACPConfig selects one Copilot CLI ACP process for each RoleExecution.
// Tool permission requests are denied by default; this adapter does not infer
// Job authority from ACP prompts or tool metadata.
type ACPConfig struct {
	Command          string
	Args             []string
	WorkingDirectory string
	// HomeDirectory optionally selects an alternate profile; empty inherits the CLI's normal profile.
	HomeDirectory       string
	Identity            Identity
	RequiredModel       string
	AllowToolRequests   bool
	FormRoleExecutionID string
	FormHandler         func(context.Context, FormRequest) (FormResponse, error)
	// TextHandler observes assistant text, not completion, and may finish after a cancelled Turn.
	TextHandler func(string)
	// Environment lists additional non-secret host variables passed with an explicit alternate home.
	// The default profile inherits the normal host environment.
	Environment []string
}

type FormRequest struct {
	Message         string          `json:"message"`
	RequestedSchema json.RawMessage `json:"requestedSchema"`
}

type FormResponse struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

var allowedACPEnvironment = map[string]struct{}{
	"LANG": {}, "LC_ALL": {}, "GH_HOST": {}, "COPILOT_GH_HOST": {},
	"TAXION_ACP_HELPER": {},
}

type ACPAdapter struct {
	config                ACPConfig
	mu                    sync.Mutex
	closed                bool
	closeDone             chan struct{}
	closeErr              error
	processErr            error
	byRole                map[string]*acpSession
	byID                  map[string]*acpSession
	detached              map[string]*acpSession
	byOp                  map[string]StartResult
	retiredOps            map[string]struct{}
	startingRole          map[string]*acpStartReservation
	startingOp            map[string]*acpStartReservation
	processes             map[*acpProcess]struct{}
	resultCache           map[string]acpResultCacheEntry
	resultCacheBytes      int64
	resultCacheLimit      int64
	resultCacheEntryLimit int
	resultRetention       time.Duration
}

type acpResultCacheEntry struct {
	session     *acpSession
	operationID string
	storedAt    time.Time
	bytes       int64
}

type acpStartReservation struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type acpSession struct {
	roleExecutionID  string
	sessionID        string
	peerSessionID    string
	startOperationID string
	process          *acpProcess
	turnGate         chan struct{}
	stopping         atomic.Bool
	mu               sync.RWMutex
	turns            map[string]TurnResult
	turnStoredAt     map[string]time.Time
	retiredTurns     map[string]struct{}
}

type acpProcess struct {
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	exitErr           error
	allowToolRequests bool
	formHandler       func(context.Context, FormRequest) (FormResponse, error)
	formContext       context.Context
	cancelForms       context.CancelFunc
	pending           sync.Map
	updates           chan json.RawMessage
	done              chan struct{}
	readerDone        chan struct{}
	stop              chan struct{}
	failed            chan struct{}
	failMu            sync.Mutex
	failErr           error
	failOnce          sync.Once
	stopOnce          sync.Once
	killMu            sync.Mutex
	killed            bool
	closing           atomic.Bool
	readerStarted     atomic.Bool
	updateMu          sync.Mutex
	updateConsumers   int
	updateBytes       int64
	updateWake        chan struct{}
	writeGate         chan struct{}
	nextID            atomic.Uint64
}

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func NewACPAdapter(config ACPConfig) (*ACPAdapter, error) {
	// Copy caller-owned slices before validation so later mutation cannot
	// change the command or environment that will be passed to the child.
	config.Args = append([]string(nil), config.Args...)
	config.Environment = append([]string(nil), config.Environment...)
	if config.Command == "" || config.WorkingDirectory == "" {
		return nil, errors.New("ACP command and working directory are required")
	}
	if (config.FormHandler == nil) != (config.FormRoleExecutionID == "") ||
		config.FormRoleExecutionID != "" && !validIdentifier(config.FormRoleExecutionID) {
		return nil, errors.New("ACP form handler requires one role execution")
	}
	if err := config.Identity.Validate(); err != nil {
		return nil, fmt.Errorf("invalid ACP Provider identity: %w", err)
	}
	absolute, err := filepath.Abs(config.WorkingDirectory)
	if err != nil {
		return nil, errors.New("ACP working directory is invalid")
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return nil, errors.New("ACP working directory is unavailable")
	}
	if len(config.Args) == 0 {
		config.Args = []string{"--acp", "--stdio"}
	}
	seenEnvironment := make(map[string]struct{}, len(config.Environment))
	for _, name := range config.Environment {
		if _, allowed := allowedACPEnvironment[name]; !allowed {
			return nil, errors.New("ACP environment contains a disallowed variable")
		}
		if _, duplicate := seenEnvironment[name]; duplicate {
			return nil, errors.New("ACP environment contains a duplicate variable")
		}
		seenEnvironment[name] = struct{}{}
	}
	config.WorkingDirectory = absolute
	if config.HomeDirectory != "" {
		home, err := filepath.Abs(config.HomeDirectory)
		if err != nil {
			return nil, errors.New("ACP home directory is invalid")
		}
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, errors.New("ACP home directory is unavailable")
		}
		info, err := os.Lstat(home)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("ACP home directory must be a real directory")
		}
		config.HomeDirectory = home
	}
	return &ACPAdapter{
		config:                config,
		byRole:                make(map[string]*acpSession),
		byID:                  make(map[string]*acpSession),
		detached:              make(map[string]*acpSession),
		byOp:                  make(map[string]StartResult),
		retiredOps:            make(map[string]struct{}),
		startingRole:          make(map[string]*acpStartReservation),
		startingOp:            make(map[string]*acpStartReservation),
		processes:             make(map[*acpProcess]struct{}),
		resultCache:           make(map[string]acpResultCacheEntry),
		resultCacheLimit:      maxACPResultCacheBytes,
		resultCacheEntryLimit: maxACPResultCacheEntries,
		resultRetention:       maxACPResultRetention,
	}, nil
}

func (a *ACPAdapter) Identity() Identity {
	if a == nil {
		return Identity{}
	}
	return a.config.Identity
}

// Copilot CLI ACP currently provides no verified operation idempotency,
// durable lookup, usage identity, or cross-process reattachment evidence.
// Returning no capabilities keeps the production Runtime fail-closed.
func (a *ACPAdapter) Capabilities(ctx context.Context) (Capabilities, error) {
	if a == nil || ctx == nil {
		return Capabilities{}, ErrProviderInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Capabilities{}, err
	}
	return Capabilities{Identity: a.config.Identity}, nil
}

func acpInitialTurnID(roleExecutionID string) string {
	return "start_" + sha256Hex(roleExecutionID)[:32]
}

func acpReceiptID(prefix, value string) string {
	return prefix + sha256Hex(value)[:32]
}

func (a *ACPAdapter) Start(ctx context.Context, request StartRequest, _ CredentialLease) (StartResult, error) {
	if a == nil || ctx == nil || request.Validate() != nil {
		return StartResult{}, ErrProviderInvalidRequest
	}
	if request.TaskID != "" {
		return StartResult{}, ErrUnsupportedCapability
	}
	operationCtx, cancel := context.WithDeadline(ctx, request.Deadline)
	if err := operationCtx.Err(); err != nil {
		cancel()
		return StartResult{}, err
	}
	initialPrompt := acpStartPrompt(request)
	initialTurnID := acpInitialTurnID(request.RoleExecutionID)
	if !validIdentifier(initialTurnID) {
		cancel()
		return StartResult{}, ErrProviderInvalidRequest
	}
	reservation := &acpStartReservation{cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		cancel()
		return StartResult{}, &OperationError{Class: FailureDefinitive, Code: OperationCodeUnavailable}
	}
	if existing, ok := a.byOp[request.OperationID]; ok {
		if session := a.byID[existing.SessionID]; session != nil {
			if session.stopping.Load() {
				a.mu.Unlock()
				cancel()
				return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
			}
			select {
			case <-session.process.done:
				a.retireSessionLocked(session)
			default:
				a.mu.Unlock()
				cancel()
				return existing, nil
			}
		} else {
			delete(a.byOp, request.OperationID)
			if a.retiredOps == nil {
				a.retiredOps = make(map[string]struct{})
			}
			a.retiredOps[request.OperationID] = struct{}{}
		}
	}
	if _, retired := a.retiredOps[request.OperationID]; retired {
		a.mu.Unlock()
		cancel()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	if a.byRole[request.RoleExecutionID] != nil || a.startingRole[request.RoleExecutionID] != nil ||
		a.startingOp[request.OperationID] != nil {
		a.mu.Unlock()
		cancel()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	a.startingRole[request.RoleExecutionID] = reservation
	a.startingOp[request.OperationID] = reservation
	a.mu.Unlock()
	var process *acpProcess
	started := false
	defer func() {
		cancel()
		close(reservation.done)
		if process != nil && !started {
			a.mu.Lock()
			a.retiredOps[request.OperationID] = struct{}{}
			a.mu.Unlock()
			select {
			case <-process.done:
			default:
				go func() {
					<-process.done
					a.releaseStartReservation(request.RoleExecutionID, request.OperationID, reservation)
				}()
				return
			}
		}
		a.releaseStartReservation(request.RoleExecutionID, request.OperationID, reservation)
	}()
	var formHandler func(context.Context, FormRequest) (FormResponse, error)
	if request.RoleExecutionID == a.config.FormRoleExecutionID {
		formHandler = a.config.FormHandler
	}
	process, err := a.startProcess(formHandler)
	if err != nil {
		return StartResult{}, err
	}
	if err := a.trackProcess(process); err != nil {
		return StartResult{}, err
	}
	closeOnFailure := func() { _ = process.close(operationCtx) }
	clientCapabilities := map[string]any{}
	if formHandler != nil {
		clientCapabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	initialized, err := process.call(operationCtx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientInfo":         map[string]string{"name": "taxion", "version": "0.1"},
		"clientCapabilities": clientCapabilities,
	}, nil)
	if err != nil {
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	var negotiated map[string]json.RawMessage
	var protocolVersion int
	if json.Unmarshal(initialized, &negotiated) != nil ||
		json.Unmarshal(negotiated["protocolVersion"], &protocolVersion) != nil || protocolVersion != 1 {
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureDefinitive, Code: OperationCodeUnsupported}
	}
	if err := process.notify(operationCtx, "initialized", map[string]any{}); err != nil {
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	created, err := process.call(operationCtx, "session/new", map[string]any{
		"cwd":        a.config.WorkingDirectory,
		"mcpServers": []any{},
	}, nil)
	if err != nil {
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	var sessionReply map[string]json.RawMessage
	var peerSessionID string
	if json.Unmarshal(created, &sessionReply) != nil ||
		json.Unmarshal(sessionReply["sessionId"], &peerSessionID) != nil || !validIdentifier(peerSessionID) {
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	if a.config.RequiredModel != "" {
		var options []struct {
			ID           string `json:"id"`
			CurrentValue string `json:"currentValue"`
		}
		matches := false
		if json.Unmarshal(sessionReply["configOptions"], &options) == nil {
			for _, option := range options {
				if option.ID == "model" && option.CurrentValue == a.config.RequiredModel {
					matches = true
				}
			}
		}
		if !matches {
			closeOnFailure()
			return StartResult{}, fmt.Errorf("ACP session did not confirm the required model %q; check OpenCode configuration", a.config.RequiredModel)
		}
	}
	sessionID := acpReceiptID("acp-session-", request.RoleExecutionID+":"+request.OperationID)
	turnGate := make(chan struct{}, 1)
	turnGate <- struct{}{}
	session := &acpSession{
		roleExecutionID:  request.RoleExecutionID,
		sessionID:        sessionID,
		peerSessionID:    peerSessionID,
		startOperationID: request.OperationID,
		process:          process,
		turnGate:         turnGate,
		turns:            make(map[string]TurnResult),
		turnStoredAt:     make(map[string]time.Time),
		retiredTurns:     make(map[string]struct{}),
	}
	result := StartResult{
		OperationID:    request.OperationID,
		SessionID:      session.sessionID,
		ReceiptID:      acpReceiptID("acp-session-", request.RoleExecutionID),
		EvidenceSHA256: sha256Hex(string(created)),
	}
	a.mu.Lock()
	reservationOwned := a.startingRole[request.RoleExecutionID] == reservation &&
		a.startingOp[request.OperationID] == reservation
	_, processTracked := a.processes[process]
	if a.closed || !reservationOwned || a.byRole[request.RoleExecutionID] != nil || !processTracked {
		a.mu.Unlock()
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	select {
	case <-process.done:
		a.mu.Unlock()
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	default:
	}
	if _, exists := a.byID[session.sessionID]; exists {
		a.mu.Unlock()
		closeOnFailure()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	delete(a.startingRole, request.RoleExecutionID)
	a.byRole[request.RoleExecutionID] = session
	a.byID[session.sessionID] = session
	a.mu.Unlock()
	initialTurn := TurnRequest{
		OperationID:  request.OperationID,
		TurnID:       initialTurnID,
		SessionID:    session.sessionID,
		PromptSHA256: sha256Hex(initialPrompt),
		Prompt:       initialPrompt,
		Deadline:     request.Deadline,
	}
	initialResult, initialErr := a.send(operationCtx, session, initialTurn, nil)
	if initialErr != nil || initialResult.Status != "COMPLETED" {
		// Keep RoleExecution ownership until trackProcess observes process.done.
		// Detaching here would allow a replacement Start while this CLI is alive.
		session.stopping.Store(true)
		session.process.terminate()
		return StartResult{}, errors.Join(&OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}, initialErr)
	}
	a.mu.Lock()
	if a.closed || session.stopping.Load() {
		a.mu.Unlock()
		session.process.terminate()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	if a.byID[session.sessionID] != session {
		if a.detached[session.sessionID] == session {
			// The peer may exit immediately after returning the final Start
			// response. Preserve that successful operation result without
			// publishing a dead Session as an attached Start cache entry.
			if a.retiredOps == nil {
				a.retiredOps = make(map[string]struct{})
			}
			a.retiredOps[request.OperationID] = struct{}{}
			a.mu.Unlock()
			started = true
			return result, nil
		}
		a.mu.Unlock()
		session.process.terminate()
		return StartResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	a.byOp[request.OperationID] = result
	if a.startingOp[request.OperationID] == reservation {
		delete(a.startingOp, request.OperationID)
	}
	a.mu.Unlock()
	started = true
	return result, nil
}

func (a *ACPAdapter) trackProcess(process *acpProcess) error {
	if a == nil || process == nil {
		return errors.New("ACP process tracking requires an adapter and process")
	}
	a.mu.Lock()
	if a.processes == nil {
		a.processes = make(map[*acpProcess]struct{})
	}
	a.processes[process] = struct{}{}
	closed := a.closed
	a.mu.Unlock()
	go func() {
		<-process.done
		a.mu.Lock()
		var sessions []*acpSession
		for _, session := range a.byID {
			if session.process == process {
				sessions = append(sessions, session)
			}
		}
		for _, session := range a.detached {
			if session.process == process {
				sessions = append(sessions, session)
			}
		}
		a.mu.Unlock()
		// Let any in-flight turn consume its final response and persist its
		// output before detaching the dead process from the session indexes.
		for _, session := range sessions {
			if session.turnGate == nil {
				continue
			}
			<-session.turnGate
			session.turnGate <- struct{}{}
		}
		if process.readerStarted.Load() {
			process.discardQueuedUpdatesUntilReaderExit()
		}
		process.releaseTransportBuffers()
		a.mu.Lock()
		a.processErr = joinACPProcessErrors(a.processErr, process.exitErr)
		delete(a.processes, process)
		for _, session := range sessions {
			if a.byID[session.sessionID] == session {
				a.retireSessionLocked(session)
			}
		}
		a.mu.Unlock()
	}()
	if closed {
		// Close waits for the Start reservation and then takes a second process
		// snapshot, so a process launched after its first snapshot is still reaped.
		return errors.New("ACP adapter is closed")
	}
	return nil
}

func (a *ACPAdapter) retireSessionLocked(session *acpSession) {
	if session == nil {
		return
	}
	if a.detached == nil {
		a.detached = make(map[string]*acpSession)
	}
	if a.retiredOps == nil {
		a.retiredOps = make(map[string]struct{})
	}
	if session.startOperationID != "" {
		a.retiredOps[session.startOperationID] = struct{}{}
	}
	if a.byID[session.sessionID] == session {
		delete(a.byID, session.sessionID)
		a.detached[session.sessionID] = session
	}
	if a.byRole[session.roleExecutionID] == session {
		delete(a.byRole, session.roleExecutionID)
	}
	for operationID, result := range a.byOp {
		if result.SessionID == session.sessionID {
			delete(a.byOp, operationID)
			a.retiredOps[operationID] = struct{}{}
		}
	}
}

func (a *ACPAdapter) releaseStartReservation(roleExecutionID, operationID string, reservation *acpStartReservation) {
	a.mu.Lock()
	if a.startingRole[roleExecutionID] == reservation {
		delete(a.startingRole, roleExecutionID)
	}
	if a.startingOp[operationID] == reservation {
		delete(a.startingOp, operationID)
	}
	a.mu.Unlock()
}

func acpStartPrompt(request StartRequest) string {
	var prompt strings.Builder
	prompt.WriteString(request.Prompt)
	for _, document := range request.Context {
		prompt.WriteString("\n\n--- Context document: ")
		prompt.WriteString(document.ID)
		prompt.WriteString(" (sha256:")
		prompt.WriteString(document.SHA256)
		prompt.WriteString(") ---\n")
		prompt.WriteString(document.Content)
	}
	return prompt.String()
}

func (a *ACPAdapter) Send(ctx context.Context, request TurnRequest, lease CredentialLease) (TurnResult, error) {
	if a == nil || ctx == nil || request.Validate() != nil {
		return TurnResult{}, ErrProviderInvalidRequest
	}
	a.mu.Lock()
	session := a.byID[request.SessionID]
	a.mu.Unlock()
	if session == nil {
		return TurnResult{}, &OperationError{Class: FailureDefinitive, Code: OperationCodeNotFound}
	}
	return a.send(ctx, session, request, lease)
}

func (a *ACPAdapter) send(ctx context.Context, session *acpSession, request TurnRequest, _ CredentialLease) (TurnResult, error) {
	if a == nil || ctx == nil || session == nil || request.Validate() != nil ||
		request.SessionID != session.sessionID {
		return TurnResult{}, ErrProviderInvalidRequest
	}
	operationCtx, cancel := context.WithDeadline(ctx, request.Deadline)
	defer cancel()
	a.mu.Lock()
	a.evictResultCacheLocked(time.Now())
	owned := !a.closed && a.byID[session.sessionID] == session &&
		a.byRole[session.roleExecutionID] == session
	a.mu.Unlock()
	if !owned || session.stopping.Load() {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	session.mu.RLock()
	existing, cached := session.turns[request.OperationID]
	_, retired := session.retiredTurns[request.OperationID]
	session.mu.RUnlock()
	if cached {
		return existing, nil
	}
	if retired {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	select {
	case <-session.turnGate:
		defer func() { session.turnGate <- struct{}{} }()
	case <-operationCtx.Done():
		return TurnResult{}, operationCtx.Err()
	case <-session.process.stop:
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	case <-session.process.done:
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	case <-session.process.failed:
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	a.mu.Lock()
	a.evictResultCacheLocked(time.Now())
	owned = !a.closed && a.byID[session.sessionID] == session &&
		a.byRole[session.roleExecutionID] == session
	a.mu.Unlock()
	if !owned || session.stopping.Load() {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	if err := operationCtx.Err(); err != nil {
		return TurnResult{}, err
	}
	session.mu.RLock()
	existing, cached = session.turns[request.OperationID]
	_, retired = session.retiredTurns[request.OperationID]
	session.mu.RUnlock()
	if cached {
		return existing, nil
	}
	if retired {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}

	var output strings.Builder
	var lastMessageID string
	var lastMessageStart int
	var textStopped bool
	var childSessionSeen atomic.Bool
	onUpdate := func(raw json.RawMessage) error {
		var incoming acpMessage
		if err := json.Unmarshal(raw, &incoming); err != nil {
			return errors.New("invalid ACP message")
		}
		if incoming.Method == "elicitation/create" {
			var form struct {
				Mode      string `json:"mode"`
				SessionID string `json:"sessionId"`
				FormRequest
			}
			if session.process.formHandler == nil || json.Unmarshal(incoming.Params, &form) != nil ||
				form.SessionID != session.peerSessionID {
				return errors.New("invalid ACP form request")
			}
			invalidForm := func() error {
				return session.process.write(operationCtx, map[string]any{
					"jsonrpc": "2.0", "id": incoming.ID,
					"error": map[string]any{"code": -32602, "message": "Invalid form request"},
				}, session)
			}
			if form.Mode != "form" || strings.TrimSpace(form.Message) == "" || !json.Valid(form.RequestedSchema) {
				return invalidForm()
			}
			formCtx, cancelForm := context.WithCancel(operationCtx)
			stopCancel := context.AfterFunc(session.process.formContext, cancelForm)
			answer, err := session.process.formHandler(formCtx, form.FormRequest)
			stopCancel()
			cancelForm()
			if errors.Is(err, ErrACPInvalidForm) {
				return invalidForm()
			}
			if err != nil {
				return err
			}
			if answer.Action != "accept" && answer.Action != "decline" && answer.Action != "cancel" ||
				answer.Action == "accept" && answer.Content == nil ||
				answer.Action != "accept" && answer.Content != nil {
				return errors.New("invalid ACP form response")
			}
			result := map[string]any{"action": answer.Action}
			if answer.Action == "accept" {
				result["content"] = answer.Content
			}
			return session.process.write(operationCtx, map[string]any{
				"jsonrpc": "2.0", "id": incoming.ID, "result": result,
			}, session)
		}
		var notification struct {
			Method string `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				Update    struct {
					SessionUpdate string          `json:"sessionUpdate"`
					MessageID     json.RawMessage `json:"messageId"`
					Content       struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
					Meta map[string]json.RawMessage `json:"_meta"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal(raw, &notification); err != nil {
			return errors.New("invalid ACP session update")
		}
		if notification.Method != "session/update" || notification.Params.SessionID != session.peerSessionID {
			return errors.New("ACP session update belongs to another Session")
		}
		_, childSession := notification.Params.Update.Meta["opencode/child-session"]
		if childSession {
			childSessionSeen.Store(true)
		}
		if notification.Params.Update.SessionUpdate != "agent_message_chunk" ||
			notification.Params.Update.Content.Type != "text" {
			return nil
		}
		chunk := notification.Params.Update.Content.Text
		if output.Len()+len(chunk) > maxACPOutputBytes {
			return errors.New("ACP output limit exceeded")
		}
		var messageID string
		if json.Unmarshal(notification.Params.Update.MessageID, &messageID) == nil && messageID != "" {
			if lastMessageID != "" && messageID != lastMessageID {
				lastMessageStart = output.Len()
			}
			lastMessageID = messageID
		} else {
			lastMessageID = ""
			lastMessageStart = 0
		}
		output.WriteString(chunk)
		if a.config.TextHandler != nil && !childSession && !textStopped {
			handler := a.config.TextHandler
			written := make(chan struct{})
			// One write is in flight; a stalled sink must not retain the provider turn.
			go func() {
				handler(chunk)
				close(written)
			}()
			select {
			case <-written:
			case <-operationCtx.Done():
				return operationCtx.Err()
			case <-session.process.stop:
				// EOF can follow an already-buffered final reply; stop only the observer.
				textStopped = true
			}
		}
		return nil
	}
	response, err := session.process.callForSession(operationCtx, session, "session/prompt", map[string]any{
		"sessionId": session.peerSessionID,
		"prompt":    []map[string]string{{"type": "text", "text": request.Prompt}},
	}, onUpdate)
	if err != nil {
		if errors.Is(err, errACPWriteNotDispatched) {
			if contextErr := operationCtx.Err(); contextErr != nil {
				return TurnResult{}, contextErr
			}
			return TurnResult{}, err
		}
		if operationCtx.Err() != nil {
			session.stopping.Store(true)
			cancelCtx, cancelNotify := context.WithTimeout(context.Background(), 100*time.Millisecond)
			_ = session.process.notify(cancelCtx, "session/cancel", map[string]string{"sessionId": session.peerSessionID})
			cancelNotify()
		}
		session.stopping.Store(true)
		// Keep the RoleExecution reserved until trackProcess observes process.done.
		// A replacement Start must not overlap a CLI that is still shutting down.
		session.process.terminate()
		return TurnResult{}, errors.Join(&OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}, err)
	}
	var promptReply struct {
		StopReason string `json:"stopReason"`
	}
	if json.Unmarshal(response, &promptReply) != nil || childSessionSeen.Load() {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	status := "COMPLETED"
	switch promptReply.StopReason {
	case "end_turn":
		if output.Len() == 0 {
			return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
		}
	case "max_tokens", "max_turn_requests":
		status = "FAILED"
	default:
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	a.mu.Lock()
	owned = !a.closed && a.byID[session.sessionID] == session &&
		a.byRole[session.roleExecutionID] == session
	a.mu.Unlock()
	if !owned || session.stopping.Load() {
		return TurnResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
	}
	result := TurnResult{
		OperationID: request.OperationID, TurnID: request.TurnID,
		SessionID: request.SessionID, ReceiptID: acpReceiptID("acp-turn-", request.TurnID),
		Status:         status,
		EvidenceSHA256: sha256Hex(string(response) + "\n" + output.String()),
	}
	if status == "COMPLETED" {
		result.Output = output.String()
		result.LastMessageStart = lastMessageStart
	}
	a.cacheTurnResult(session, result)
	return result, nil
}

func acpResultCacheKey(sessionID, operationID string) string {
	return sessionID + "\x00" + operationID
}

// cacheTurnResult bounds retained output across active and detached Sessions.
// Operation tombstones remain in the Session after output eviction, preventing a
// replayed OperationID from being sent again merely because its result expired.
func (a *ACPAdapter) cacheTurnResult(session *acpSession, result TurnResult) {
	if a == nil || session == nil || result.OperationID == "" {
		return
	}
	now := time.Now().UTC()
	key := acpResultCacheKey(result.SessionID, result.OperationID)
	a.mu.Lock()
	if a.resultCache == nil {
		a.resultCache = make(map[string]acpResultCacheEntry)
	}
	if previous, found := a.resultCache[key]; found {
		a.resultCacheBytes -= previous.bytes
		delete(a.resultCache, key)
	}
	session.mu.Lock()
	if session.turns == nil {
		session.turns = make(map[string]TurnResult)
	}
	if session.turnStoredAt == nil {
		session.turnStoredAt = make(map[string]time.Time)
	}
	if session.retiredTurns == nil {
		session.retiredTurns = make(map[string]struct{})
	}
	session.turns[result.OperationID] = result
	session.turnStoredAt[result.OperationID] = now
	session.retiredTurns[result.OperationID] = struct{}{}
	session.mu.Unlock()
	resultBytes := int64(len(result.Output))
	if resultBytes == 0 {
		resultBytes = 1
	}
	a.resultCache[key] = acpResultCacheEntry{
		session: session, operationID: result.OperationID, storedAt: now, bytes: resultBytes,
	}
	a.resultCacheBytes += resultBytes
	a.evictResultCacheLocked(now)
	a.mu.Unlock()
}

func (a *ACPAdapter) evictResultCacheLocked(now time.Time) {
	if a.resultCache == nil {
		return
	}
	retention := a.resultRetention
	if retention <= 0 {
		retention = maxACPResultRetention
	}
	for key, entry := range a.resultCache {
		if now.Sub(entry.storedAt) >= retention {
			a.removeCachedResultLocked(key, entry)
		}
	}
	byteLimit := a.resultCacheLimit
	if byteLimit <= 0 {
		byteLimit = maxACPResultCacheBytes
	}
	entryLimit := a.resultCacheEntryLimit
	if entryLimit <= 0 {
		entryLimit = maxACPResultCacheEntries
	}
	for a.resultCacheBytes > byteLimit || len(a.resultCache) > entryLimit {
		oldestKey := ""
		var oldest acpResultCacheEntry
		for key, entry := range a.resultCache {
			if oldestKey == "" || entry.storedAt.Before(oldest.storedAt) {
				oldestKey, oldest = key, entry
			}
		}
		if oldestKey == "" {
			return
		}
		a.removeCachedResultLocked(oldestKey, oldest)
	}
}

func (a *ACPAdapter) removeCachedResultLocked(key string, entry acpResultCacheEntry) {
	delete(a.resultCache, key)
	a.resultCacheBytes -= entry.bytes
	if a.resultCacheBytes < 0 {
		a.resultCacheBytes = 0
	}
	if entry.session == nil {
		return
	}
	entry.session.mu.Lock()
	if storedAt, found := entry.session.turnStoredAt[entry.operationID]; found && storedAt.Equal(entry.storedAt) {
		delete(entry.session.turns, entry.operationID)
		delete(entry.session.turnStoredAt, entry.operationID)
	}
	entry.session.mu.Unlock()
}

func (a *ACPAdapter) detachSession(session *acpSession) {
	if a == nil || session == nil {
		return
	}
	a.mu.Lock()
	a.retireSessionLocked(session)
	a.mu.Unlock()
}

func (a *ACPAdapter) Stop(ctx context.Context, request StopRequest, _ CredentialLease) (StopResult, error) {
	if ctx == nil || request.Validate() != nil {
		return StopResult{}, ErrProviderInvalidRequest
	}
	a.mu.Lock()
	session := a.byID[request.SessionID]
	a.mu.Unlock()
	if session == nil {
		return StopResult{}, &OperationError{Class: FailureDefinitive, Code: OperationCodeNotFound}
	}
	session.stopping.Store(true)
	cancelCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_ = session.process.notify(cancelCtx, "session/cancel", map[string]string{"sessionId": session.peerSessionID})
	cancel()
	session.process.terminate()
	// Cancellation is not proof that tools or child processes are quiescent.
	return StopResult{}, &OperationError{Class: FailureAmbiguous, Code: OperationCodeUnknown}
}

func (a *ACPAdapter) Resume(context.Context, ResumeRequest, CredentialLease) (ResumeResult, error) {
	return ResumeResult{}, ErrUnsupportedCapability
}

func (a *ACPAdapter) Lookup(context.Context, LookupRequest, CredentialLease) (LookupResult, error) {
	return LookupResult{}, ErrUnsupportedCapability
}

func (a *ACPAdapter) Result(ctx context.Context, request ResultRequest, _ CredentialLease) (Result, error) {
	if ctx == nil || request.Validate() != nil {
		return Result{}, ErrProviderInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	a.mu.Lock()
	a.evictResultCacheLocked(time.Now())
	session := a.byID[request.SessionID]
	if session == nil {
		session = a.detached[request.SessionID]
	}
	a.mu.Unlock()
	if session == nil {
		return Result{}, ErrUnsupportedCapability
	}
	session.mu.RLock()
	turn, found := session.turns[request.OperationID]
	session.mu.RUnlock()
	if found && turn.Status == "COMPLETED" && (request.TurnID == "" || turn.TurnID == request.TurnID) {
		return Result{
			OperationID: turn.OperationID, SessionID: turn.SessionID, TurnID: turn.TurnID,
			Content: turn.Output, LastMessageStart: turn.LastMessageStart, ResultSHA256: sha256Hex(turn.Output), Final: true,
			EvidenceSHA256: turn.EvidenceSHA256,
		}, nil
	}
	return Result{}, ErrUnsupportedCapability
}

func (a *ACPAdapter) ReplayEvents(context.Context, ReplayEventsRequest, CredentialLease) (EventPage, error) {
	return EventPage{}, ErrUnsupportedCapability
}

func (a *ACPAdapter) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.closeDone != nil {
		done := a.closeDone
		a.mu.Unlock()
		<-done
		a.mu.Lock()
		err := a.closeErr
		if err != nil && len(a.processes) == 0 && len(a.startingRole) == 0 && len(a.startingOp) == 0 {
			// The previous attempt may have timed out just before the process
			// tracker observed exit. A later Close can confirm shutdown once all
			// processes and Start reservations have drained.
			a.closeErr = nil
			err = nil
		}
		processErr := a.processErr
		a.mu.Unlock()
		return joinACPProcessErrors(err, processErr)
	}
	a.closed = true
	a.closeDone = make(chan struct{})
	closeDone := a.closeDone
	for _, session := range a.byID {
		session.stopping.Store(true)
	}
	processes := make(map[*acpProcess]struct{}, len(a.processes))
	for process := range a.processes {
		processes[process] = struct{}{}
	}
	reservations := make(map[*acpStartReservation]struct{}, len(a.startingRole)+len(a.startingOp))
	for _, reservation := range a.startingRole {
		reservations[reservation] = struct{}{}
	}
	for _, reservation := range a.startingOp {
		reservations[reservation] = struct{}{}
	}
	for reservation := range reservations {
		reservation.cancel()
	}
	a.byID = make(map[string]*acpSession)
	a.byRole = make(map[string]*acpSession)
	a.detached = make(map[string]*acpSession)
	a.byOp = make(map[string]StartResult)
	a.retiredOps = make(map[string]struct{})
	a.mu.Unlock()

	var joined error
	closeProcesses := func(candidates map[*acpProcess]struct{}) {
		var wait sync.WaitGroup
		errorsCh := make(chan error, len(candidates))
		for process := range candidates {
			wait.Add(1)
			go func(process *acpProcess) {
				defer wait.Done()
				if err := process.close(context.Background()); err != nil {
					errorsCh <- err
				}
			}(process)
		}
		wait.Wait()
		close(errorsCh)
		for err := range errorsCh {
			joined = errors.Join(joined, err)
		}
	}
	closeProcesses(processes)
	for reservation := range reservations {
		<-reservation.done
	}

	// A Start may have launched its process after the first snapshot. All
	// reservations are complete now, so this second snapshot is exhaustive.
	a.mu.Lock()
	lateProcesses := make(map[*acpProcess]struct{})
	for process := range a.processes {
		if _, alreadyClosed := processes[process]; !alreadyClosed {
			lateProcesses[process] = struct{}{}
		}
	}
	a.mu.Unlock()
	closeProcesses(lateProcesses)

	a.mu.Lock()
	joined = joinACPProcessErrors(joined, a.processErr)
	a.closeErr = joined
	close(closeDone)
	a.mu.Unlock()
	return joined
}

func joinACPProcessErrors(current, incoming error) error {
	for _, kind := range [...]error{errACPProcessFailed, errACPProcessTerminated, errACPOutputUnconfirmed, errACPTransportFailed} {
		if errors.Is(incoming, kind) && !errors.Is(current, kind) {
			return errors.Join(current, incoming)
		}
	}
	return current
}

func (a *ACPAdapter) startProcess(formHandler func(context.Context, FormRequest) (FormResponse, error)) (*acpProcess, error) {
	homeDir := a.config.HomeDirectory
	if homeDir != "" {
		info, err := os.Lstat(homeDir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("ACP home must be a real directory")
		}
		for _, directory := range []string{".config", ".cache", ".local/share"} {
			if err := os.MkdirAll(filepath.Join(homeDir, directory), 0700); err != nil {
				return nil, errors.New("prepare ACP home failed")
			}
		}
	}
	command := exec.Command(a.config.Command, a.config.Args...)
	command.Dir = a.config.WorkingDirectory
	// Leave Stderr nil so os/exec connects it directly to the null device.
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, errors.New("start ACP stdin pipe failed")
	}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, errors.New("start ACP stdout pipe failed")
	}
	command.Stdout = stdoutWrite
	env := os.Environ()
	if homeDir != "" {
		env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + homeDir,
			"TMPDIR=" + os.TempDir(),
			"XDG_CONFIG_HOME=" + filepath.Join(homeDir, ".config"),
			"XDG_CACHE_HOME=" + filepath.Join(homeDir, ".cache"),
			"XDG_DATA_HOME=" + filepath.Join(homeDir, ".local", "share"),
		}
		if runtime.GOOS == "windows" {
			env = append(env,
				"USERPROFILE="+homeDir,
				"APPDATA="+filepath.Join(homeDir, ".config"),
				"LOCALAPPDATA="+filepath.Join(homeDir, ".local", "share"),
				"TEMP="+os.Getenv("TEMP"),
				"TMP="+os.Getenv("TMP"),
			)
		}
		for _, name := range a.config.Environment {
			if value, ok := os.LookupEnv(name); ok {
				env = append(env, name+"="+value)
			}
		}
	}
	command.Env = env
	if err := command.Start(); err != nil {
		for index := range env {
			env[index] = ""
		}
		command.Env = nil
		_ = stdin.Close()
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, errors.New("start Copilot CLI ACP process failed")
	}
	_ = stdoutWrite.Close()
	for index := range env {
		env[index] = ""
	}
	command.Env = nil
	process := newACPProcess(command, stdin)
	process.allowToolRequests = a.config.AllowToolRequests
	process.formHandler = formHandler
	if formHandler != nil {
		process.formContext, process.cancelForms = context.WithCancel(context.Background())
	}
	process.readerStarted.Store(true)
	go process.read(stdoutRead)
	go process.wait(stdoutRead)
	return process, nil
}

func (p *acpProcess) wait(stdoutRead io.ReadCloser) {
	if p.cancelForms != nil {
		defer p.cancelForms()
	}
	if err := p.cmd.Wait(); err != nil {
		if p.cmd.ProcessState == nil {
			// A wait error without process state cannot release process ownership.
			p.fail(errors.New("ACP process exit unconfirmed"))
			_ = stdoutRead.Close()
			return
		}
		p.exitErr = errACPProcessFailed
		p.killMu.Lock()
		killed := p.killed
		p.killMu.Unlock()
		if p.cmd.ProcessState.ExitCode() == -1 || runtime.GOOS == "windows" && killed {
			p.exitErr = errACPProcessTerminated
		}
	}
	// Preserve buffered protocol replies, but do not let a descendant that
	// inherited stdout retain the process lifecycle or isolated HOME forever.
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-p.readerDone:
	case <-timer.C:
		select {
		case <-p.readerDone:
		default:
			p.exitErr = errors.Join(p.exitErr, errACPOutputUnconfirmed)
			// Closing stdout alone cannot wake a reader waiting for queue space.
			p.terminate()
			_ = stdoutRead.Close()
			<-p.readerDone
		}
	}
	_ = stdoutRead.Close()
	if err := p.failure(); err != nil && !errors.Is(err, errACPStdoutClosed) {
		p.exitErr = errors.Join(p.exitErr, fmt.Errorf("%w: %v", errACPTransportFailed, err))
	}
	close(p.done)
}

func newACPProcess(command *exec.Cmd, stdin io.WriteCloser) *acpProcess {
	writeGate := make(chan struct{}, 1)
	writeGate <- struct{}{}
	return &acpProcess{
		cmd: command, stdin: stdin, updates: make(chan json.RawMessage, 256),
		done: make(chan struct{}), readerDone: make(chan struct{}),
		stop: make(chan struct{}), failed: make(chan struct{}),
		updateWake: make(chan struct{}, 1), writeGate: writeGate,
	}
}

func (p *acpProcess) read(stdout io.Reader) {
	defer close(p.readerDone)
	defer p.closePending()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		var message acpMessage
		if err := json.Unmarshal(line, &message); err != nil || validateACPMessage(message) != nil {
			p.fail(errors.New("invalid ACP JSON-RPC message"))
			return
		}
		if message.Method != "" {
			if len(message.ID) != 0 {
				if message.Method == "elicitation/create" && p.formHandler != nil {
					if !p.enqueueUpdate(line) {
						return
					}
					continue
				}
				response := map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(message.ID),
				}
				if message.Method == "session/request_permission" || message.Method == "requestPermission" {
					outcome := map[string]string{"outcome": "cancelled"}
					if p.allowToolRequests {
						var params struct {
							Options []struct {
								OptionID string `json:"optionId"`
								Kind     string `json:"kind"`
							} `json:"options"`
						}
						if json.Unmarshal(message.Params, &params) == nil {
							for _, option := range params.Options {
								if option.Kind == "allow_once" && option.OptionID != "" {
									outcome = map[string]string{"outcome": "selected", "optionId": option.OptionID}
									break
								}
							}
						}
					}
					response["result"] = map[string]any{"outcome": outcome}
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					err := p.write(ctx, response)
					cancel()
					if err != nil {
						p.fail(errors.New("ACP server request response failed"))
						return
					}
				} else {
					response["error"] = map[string]any{"code": -32601, "message": "Method not found"}
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					err := p.write(ctx, response)
					cancel()
					if err != nil {
						p.fail(errors.New("ACP server request response failed"))
						return
					}
				}
				continue
			}
			if message.Method == "session/update" {
				var notification struct {
					Update struct {
						SessionUpdate string                     `json:"sessionUpdate"`
						Meta          map[string]json.RawMessage `json:"_meta"`
					} `json:"update"`
				}
				if json.Unmarshal(message.Params, &notification) != nil || notification.Update.SessionUpdate == "" {
					p.fail(errors.New("invalid ACP session update"))
					return
				}
				_, childSession := notification.Update.Meta["opencode/child-session"]
				if notification.Update.SessionUpdate != "agent_message_chunk" && !childSession {
					continue
				}
				if !p.enqueueUpdate(line) {
					return
				}
			}
			continue
		}
		if waiter, ok := p.pending.LoadAndDelete(string(message.ID)); ok {
			select {
			case waiter.(chan acpMessage) <- message:
			default:
				p.fail(errors.New("duplicate ACP JSON-RPC response"))
				return
			}
		}
	}
	if err := scanner.Err(); err != nil {
		p.fail(errors.New("ACP stdout read failed"))
		return
	}
	if !p.closing.Load() {
		p.fail(errACPStdoutClosed)
	}
}

func (p *acpProcess) enqueueUpdate(line []byte) bool {
	lineBytes := int64(len(line))
	if lineBytes > maxACPQueuedUpdateBytes {
		p.fail(errors.New("ACP update frame exceeds the queued byte budget"))
		return false
	}
	for {
		p.updateMu.Lock()
		if p.updateConsumers == 0 {
			p.updateMu.Unlock()
			p.fail(errors.New("ACP agent output arrived without an active Turn consumer"))
			return false
		}
		if len(p.updates) < cap(p.updates) && p.updateBytes+lineBytes <= maxACPQueuedUpdateBytes {
			p.updateBytes += lineBytes
			p.updates <- line
			p.updateMu.Unlock()
			return true
		}
		p.updateMu.Unlock()
		select {
		case <-p.updateWake:
		case <-p.stop:
			return false
		case <-p.failed:
			return false
		}
	}
}

func validateACPMessage(message acpMessage) error {
	if message.JSONRPC != "2.0" {
		return errors.New("ACP JSON-RPC version is invalid")
	}
	hasID := len(bytes.TrimSpace(message.ID)) > 0
	hasMethod := message.Method != ""
	hasResult := len(bytes.TrimSpace(message.Result)) > 0
	errorValue := bytes.TrimSpace(message.Error)
	hasError := len(errorValue) > 0 && !bytes.Equal(errorValue, []byte("null"))
	if hasMethod {
		if hasResult || hasError {
			return errors.New("ACP JSON-RPC request contains response fields")
		}
		if hasID && !validACPJSONRPCID(message.ID) {
			return errors.New("ACP JSON-RPC request ID is invalid")
		}
		return nil
	}
	if !hasID || !validACPJSONRPCID(message.ID) || hasResult == hasError {
		return errors.New("ACP JSON-RPC response envelope is invalid")
	}
	return nil
}

func validACPJSONRPCID(raw json.RawMessage) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return false
	}
	switch typed := value.(type) {
	case string:
		return typed != ""
	case json.Number:
		return typed != ""
	default:
		return false
	}
}

func (p *acpProcess) closePending() {
	p.pending.Range(func(key, value any) bool {
		if waiter, ok := p.pending.LoadAndDelete(key); ok {
			close(waiter.(chan acpMessage))
		}
		return true
	})
}

func (p *acpProcess) fail(err error) {
	p.failOnce.Do(func() {
		p.failMu.Lock()
		p.failErr = err
		p.failMu.Unlock()
		close(p.failed)
		p.terminate()
	})
}

func (p *acpProcess) failure() error {
	select {
	case <-p.failed:
		p.failMu.Lock()
		defer p.failMu.Unlock()
		return p.failErr
	default:
		return nil
	}
}

func (p *acpProcess) terminate() {
	p.stopOnce.Do(func() {
		if p.cancelForms != nil {
			p.cancelForms()
		}
		p.closing.Store(true)
		close(p.stop)
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			p.killMu.Lock()
			p.killed = p.cmd.Process.Kill() == nil
			p.killMu.Unlock()
		}
	})
}

func (p *acpProcess) signalUpdateWake() {
	select {
	case p.updateWake <- struct{}{}:
	default:
	}
}

func (p *acpProcess) releaseUpdate(update json.RawMessage) {
	p.updateMu.Lock()
	p.updateBytes -= int64(len(update))
	if p.updateBytes < 0 {
		p.updateBytes = 0
	}
	p.updateMu.Unlock()
	p.signalUpdateWake()
}

func (p *acpProcess) releaseTransportBuffers() {
	if p == nil {
		return
	}
	p.discardQueuedUpdates()
	p.pending.Range(func(key, _ any) bool {
		p.pending.Delete(key)
		return true
	})
	p.updateMu.Lock()
	p.updateBytes = 0
	p.updates = nil
	p.updateMu.Unlock()
}

func (p *acpProcess) discardQueuedUpdatesUntilReaderExit() {
	if p == nil || p.readerDone == nil {
		return
	}
	for {
		select {
		case update := <-p.updates:
			p.releaseUpdate(update)
		case <-p.readerDone:
			p.discardQueuedUpdates()
			return
		}
	}
}

func (p *acpProcess) discardQueuedUpdates() {
	if p == nil {
		return
	}
	for {
		select {
		case update := <-p.updates:
			p.releaseUpdate(update)
		default:
			return
		}
	}
}

func (p *acpProcess) beginUpdateConsumer() {
	p.updateMu.Lock()
	p.updateConsumers++
	p.updateMu.Unlock()
}

func (p *acpProcess) endUpdateConsumer() error {
	p.updateMu.Lock()
	if p.updateConsumers > 0 {
		p.updateConsumers--
	}
	idle := p.updateConsumers == 0
	pending := len(p.updates)
	p.updateMu.Unlock()
	p.signalUpdateWake()
	if idle && pending > 0 {
		err := errors.New("ACP agent output remained after the Turn completed")
		p.fail(err)
		return err
	}
	return nil
}

func (p *acpProcess) drainUpdates(ctx context.Context, onUpdate func(json.RawMessage) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case update := <-p.updates:
			p.releaseUpdate(update)
			if onUpdate != nil {
				if err := onUpdate(update); err != nil {
					p.fail(errors.New("ACP update processing failed"))
					return err
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
}

// The operation deadline takes precedence: a response received after expiry is not accepted.
func (p *acpProcess) handleResponse(response acpMessage, ok bool, ctx context.Context, onUpdate func(json.RawMessage) error) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.drainUpdates(ctx, onUpdate); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("ACP process exited")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(response.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(response.Error), []byte("null")) {
		return nil, errors.New("ACP request failed")
	}
	if len(bytes.TrimSpace(response.Result)) == 0 {
		return nil, errors.New("ACP response result is missing")
	}
	return response.Result, nil
}

func (p *acpProcess) receiveResponse(waiter <-chan acpMessage, ctx context.Context, onUpdate func(json.RawMessage) error) (json.RawMessage, error, bool) {
	select {
	case response, ok := <-waiter:
		result, err := p.handleResponse(response, ok, ctx, onUpdate)
		return result, err, true
	default:
		return nil, nil, false
	}
}

func (p *acpProcess) call(ctx context.Context, method string, params any, onUpdate func(json.RawMessage) error) (json.RawMessage, error) {
	return p.callForSession(ctx, nil, method, params, onUpdate)
}

func (p *acpProcess) callForSession(ctx context.Context, session *acpSession, method string, params any, onUpdate func(json.RawMessage) error) (result json.RawMessage, callErr error) {
	if ctx == nil {
		return nil, ErrProviderInvalidRequest
	}
	if err := p.failure(); err != nil {
		return nil, errors.New("ACP transport failed")
	}
	if onUpdate == nil && (method == "initialize" || method == "session/new") {
		// Session setup can emit notifications before the first prompt.
		onUpdate = func(raw json.RawMessage) error {
			var message acpMessage
			if json.Unmarshal(raw, &message) != nil || message.Method != "session/update" || len(message.ID) != 0 {
				return errors.New("unexpected ACP request during session setup")
			}
			return nil
		}
	}
	if onUpdate != nil {
		p.beginUpdateConsumer()
		defer func() {
			if err := p.endUpdateConsumer(); err != nil && callErr == nil {
				result = nil
				callErr = err
			}
		}()
	}
	id := strconv.FormatUint(p.nextID.Add(1), 10)
	waiter := make(chan acpMessage, 1)
	p.pending.Store(id, waiter)
	if err := p.write(ctx, map[string]any{
		"jsonrpc": "2.0", "id": json.Number(id), "method": method, "params": params,
	}, session); err != nil {
		p.pending.Delete(id)
		return nil, err
	}
	for {
		if response, err, ok := p.receiveResponse(waiter, ctx, onUpdate); ok {
			return response, err
		}
		select {
		case response, ok := <-waiter:
			return p.handleResponse(response, ok, ctx, onUpdate)
		case update := <-p.updates:
			p.releaseUpdate(update)
			if onUpdate != nil {
				if err := onUpdate(update); err != nil {
					p.pending.Delete(id)
					p.fail(errors.New("ACP update processing failed"))
					return nil, err
				}
			}
		case <-ctx.Done():
			p.pending.Delete(id)
			return nil, ctx.Err()
		case <-p.failed:
			if response, err, ok := p.receiveResponse(waiter, ctx, onUpdate); ok {
				return response, err
			}
			p.pending.Delete(id)
			return nil, errors.New("ACP transport failed")
		case <-p.stop:
			if response, err, ok := p.receiveResponse(waiter, ctx, onUpdate); ok {
				return response, err
			}
			p.pending.Delete(id)
			return nil, errors.New("ACP transport closed")
		case <-p.done:
			if response, err, ok := p.receiveResponse(waiter, ctx, onUpdate); ok {
				return response, err
			}
			p.pending.Delete(id)
			return nil, errors.New("ACP process exited")
		}
	}
}

func (p *acpProcess) notify(ctx context.Context, method string, params any) error {
	return p.write(ctx, map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (p *acpProcess) write(ctx context.Context, message any, session ...*acpSession) error {
	if ctx == nil {
		return ErrProviderInvalidRequest
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return err
	}
	frame := append(encoded, '\n')
	select {
	case <-p.writeGate:
	case <-ctx.Done():
		return errors.Join(errACPWriteNotDispatched, ctx.Err())
	case <-p.failed:
		return errors.New("ACP transport failed")
	case <-p.stop:
		return errors.New("ACP transport closed")
	case <-p.done:
		return errors.New("ACP process exited")
	}
	defer func() { p.writeGate <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return errors.Join(errACPWriteNotDispatched, err)
	}
	if len(session) > 0 && session[0] != nil && session[0].stopping.Load() {
		return errors.Join(errACPWriteNotDispatched, errors.New("ACP Session is stopping"))
	}
	if p.failure() != nil {
		return errors.New("ACP transport failed")
	}
	written := make(chan error, 1)
	go func() {
		n, writeErr := p.stdin.Write(frame)
		if writeErr == nil && n != len(frame) {
			writeErr = io.ErrShortWrite
		}
		written <- writeErr
	}()
	select {
	case writeErr := <-written:
		if writeErr != nil {
			if !p.closing.Load() || !errors.Is(writeErr, os.ErrClosed) {
				p.fail(errors.New("ACP stdin write failed"))
			}
			return writeErr
		}
		return nil
	case <-ctx.Done():
		p.fail(errors.New("ACP stdin write interrupted"))
		return ctx.Err()
	case <-p.failed:
		return errors.New("ACP transport failed")
	case <-p.stop:
		return errors.New("ACP transport closed")
	case <-p.done:
		return errors.New("ACP process exited")
	}
}

func (p *acpProcess) close(ctx context.Context) error {
	if ctx == nil {
		return ErrProviderInvalidRequest
	}
	p.closing.Store(true)
	if p.cancelForms != nil {
		p.cancelForms()
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	// Allow Copilot's 10-second shutdown deadline and a short transport grace.
	timer := time.NewTimer(13 * time.Second)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.exitErr
	case <-ctx.Done():
		p.terminate()
		return ctx.Err()
	case <-timer.C:
		select {
		case <-p.done:
			return p.exitErr
		default:
		}
		p.terminate()
		confirmation := time.NewTimer(time.Second)
		defer confirmation.Stop()
		select {
		case <-p.done:
			if p.exitErr != nil {
				return fmt.Errorf("ACP shutdown timed out before exit was confirmed: %w", p.exitErr)
			}
			return p.exitErr
		case <-ctx.Done():
			select {
			case <-p.done:
				return errors.Join(ctx.Err(), p.exitErr)
			default:
			}
			return errors.Join(ctx.Err(), errors.New("ACP process termination requested; exit unconfirmed"))
		case <-confirmation.C:
			select {
			case <-p.done:
				if p.exitErr != nil {
					return fmt.Errorf("ACP shutdown timed out before exit was confirmed: %w", p.exitErr)
				}
				return nil
			default:
			}
			return errors.New("ACP process termination requested; exit unconfirmed")
		}
	}
}
