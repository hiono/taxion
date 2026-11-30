package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/hiono/taxion/internal/auth"
	"github.com/hiono/taxion/internal/domain"
	"github.com/hiono/taxion/internal/provider"
	"github.com/hiono/taxion/internal/store"
	"golang.org/x/oauth2"
)

func TestJobCreateShowAndList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"dev", "job", "create", "--store", path, "--request", "Help me turn these notes into a working plan."}, &stdout, &stderr, VersionInfo{Version: "test"})
	if code != 0 {
		t.Fatalf("create exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "State: DRAFT") {
		t.Fatalf("create output = %q, want DRAFT state", stdout.String())
	}
	lines := strings.Split(stdout.String(), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "ID: ") {
		t.Fatalf("unexpected create output: %q", stdout.String())
	}
	jobID := strings.TrimPrefix(lines[1], "ID: ")

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"job", "show", "--store", path, jobID}, &stdout, &stderr, VersionInfo{})
	if code != 0 {
		t.Fatalf("show exit code = %d, stderr = %s", code, stderr.String())
	}
	var job domain.Job
	if err := json.Unmarshal(stdout.Bytes(), &job); err != nil {
		t.Fatalf("show output is not Job JSON: %v", err)
	}
	if job.ID != jobID || job.State != domain.JobDraft {
		t.Fatalf("show Job = %#v", job)
	}

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"job", "list", "--store", path}, &stdout, &stderr, VersionInfo{})
	if code != 0 {
		t.Fatalf("list exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), jobID) {
		t.Fatalf("list output = %q, want Job ID", stdout.String())
	}
}

func TestJobListTruncatesLongUnicodeRequestWithoutBreakingUTF8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	request := strings.Repeat("日本語", 30)
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "job", "create", "--store", path, "--request", request}, &stdout, &stderr, VersionInfo{})
	if code != 0 {
		t.Fatalf("create exit code = %d, stderr = %s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"job", "list", "--store", path}, &stdout, &stderr, VersionInfo{})
	if code != 0 {
		t.Fatalf("list exit code = %d, stderr = %s", code, stderr.String())
	}
	if !utf8.Valid(stdout.Bytes()) {
		t.Fatalf("list output is not valid UTF-8: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "...") {
		t.Fatalf("list output = %q, want truncated request marker", stdout.String())
	}
}

func TestJobCreateRequiresRequest(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "job", "create"}, &stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--request") {
		t.Fatalf("stderr = %q, want request guidance", stderr.String())
	}
}

func TestProductionJobCreateRequiresOIDCConfigurationWithoutCreatingStore(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	t.Setenv("TAXION_OIDC_CLIENT_ID", "")
	t.Setenv("TAXION_OIDC_AUDIENCE", "")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "")
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"job", "create", "--store", path, "--request", "trusted request"}, &stdout, &stderr, VersionInfo{})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "TAXION_OIDC_ISSUER") {
		t.Fatalf("stderr = %q, want OIDC configuration guidance", stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after authentication failure: stat err = %v", err)
	}
}

func TestTrustedJobCreateRejectsEmptyAuthenticatedPrincipalBeforeOpeningStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := createTrustedJobWithPrincipal(context.Background(), "request", path, "cmd_invalid", time.Now().UTC(), auth.AuthenticatedPrincipal{}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("createTrustedJobWithPrincipal() code = %d, want 1", code)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after invalid principal: stat err = %v", err)
	}
}

func TestAuthLoginRequiresOIDCConfiguration(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	t.Setenv("TAXION_OIDC_CLIENT_ID", "")
	t.Setenv("TAXION_OIDC_AUDIENCE", "")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"auth", "login"}, &stdout, &stderr, VersionInfo{})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "TAXION_OIDC_ISSUER") {
		t.Fatalf("stderr = %q, want issuer configuration guidance", stderr.String())
	}
}

func TestProductionJobCreateRejectsInvalidUTF8BeforeAuthentication(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	invalidRequest := string([]byte{0xff, 0xfe})
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"job", "create", "--store", path, "--request", invalidRequest}, &stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "valid UTF-8") {
		t.Fatalf("stderr = %q, want UTF-8 validation error", stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after invalid request: stat err = %v", err)
	}
}

func TestAuthorizePlanningRequiresScopeBeforeAuthentication(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	t.Setenv("TAXION_OIDC_CLIENT_ID", "")
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"job", "authorize-planning", "--store", path, "job_missing"},
		&stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Provider") {
		t.Fatalf("stderr = %q, want required scope guidance", stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after invalid scope: stat err = %v", err)
	}
}

func TestAuthorizePlanningRequiresOIDCBeforeOpeningStore(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	t.Setenv("TAXION_OIDC_CLIENT_ID", "")
	t.Setenv("TAXION_OIDC_AUDIENCE", "")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "")
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	args := []string{
		"job", "authorize-planning",
		"--provider", "provider.test",
		"--account", "account.test",
		"--configuration-sha256", strings.Repeat("a", 64),
		"--repository", "https://github.com/example/project",
		"--commit", strings.Repeat("b", 40),
		"--read-only-mode", "snapshot",
		"--read-only-reference", "snapshot_1",
		"--read-only-sha256", strings.Repeat("c", 64),
		"--deadline", time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		"--store", path,
		"job_missing",
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "TAXION_OIDC_ISSUER") {
		t.Fatalf("stderr = %q, want OIDC configuration guidance", stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after authentication failure: stat err = %v", err)
	}
}

func TestAuthorizePlanningWithPrincipalRejectsEmptyPrincipalBeforeOpeningStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	request := domain.PlanningAuthorizationRequest{
		ProviderID:          "provider.test",
		AccountID:           "account.test",
		ConfigurationSHA256: strings.Repeat("a", 64),
		RepositoryID:        "https://github.com/example/project@" + strings.Repeat("b", 40),
		ReadOnlyBoundary: domain.PlanningReadOnlyBoundary{
			Mode:      domain.PlanningReadOnlyBoundarySnapshot,
			Reference: "snapshot_1",
			SHA256:    strings.Repeat("c", 64),
		},

		Deadline: time.Now().UTC().Add(time.Hour),
	}
	var stdout, stderr bytes.Buffer
	code := authorizePlanningWithPrincipal(context.Background(), "job_missing", request,
		"cmd_11111111111111111111111111111111", path, auth.AuthenticatedPrincipal{},
		&stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store path exists after invalid principal: stat err = %v", err)
	}
}

type cliSynchronizedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *cliSynchronizedBuffer) Write(value []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(value)
}

func (b *cliSynchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func newCLIAuthServer(t *testing.T) *httptest.Server {
	t.Helper()
	trustedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate OIDC signing key: %v", err)
	}
	provider := &oidctest.Server{PublicKeys: []oidctest.PublicKey{{
		PublicKey: trustedKey.Public(), KeyID: "taxion-cli-test-key", Algorithm: oidc.RS256,
	}}}
	var mu sync.Mutex
	var challenge, nonce string
	mux := http.NewServeMux()
	mux.Handle("/.well-known/openid-configuration", provider)
	mux.Handle("/keys", provider)
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		mu.Lock()
		challenge, nonce = query.Get("code_challenge"), query.Get("nonce")
		mu.Unlock()
		if query.Get("code_challenge_method") != "S256" || challenge == "" || nonce == "" || query.Get("state") == "" {
			http.Error(w, "invalid authorization request", http.StatusBadRequest)
			return
		}
		callback, err := url.Parse(query.Get("redirect_uri"))
		if err != nil {
			http.Error(w, "invalid callback", http.StatusBadRequest)
			return
		}
		values := callback.Query()
		values.Set("code", "one-time-code")
		values.Set("state", query.Get("state"))
		callback.RawQuery = values.Encode()
		http.Redirect(w, r, callback.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid token request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		expectedChallenge, expectedNonce := challenge, nonce
		mu.Unlock()
		if r.Form.Get("code_verifier") == "" || oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) != expectedChallenge {
			http.Error(w, "PKCE verification failed", http.StatusBadRequest)
			return
		}
		now := time.Now()
		claims, err := json.Marshal(map[string]any{
			"iss": "https://" + r.Host, "aud": "taxion-cli-test", "sub": "subject-cli-test",
			"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "nonce": expectedNonce,
		})
		if err != nil {
			http.Error(w, "encode claims", http.StatusInternalServerError)
			return
		}
		token := oidctest.SignIDToken(trustedKey, "taxion-cli-test-key", oidc.RS256, string(claims))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "test-access-token", "token_type": "Bearer",
			"expires_in": 300, "id_token": token,
		})
	})
	server := httptest.NewTLSServer(mux)
	provider.SetIssuer(server.URL)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	originalTransport := http.DefaultTransport
	transport, ok := originalTransport.(*http.Transport)
	if !ok {
		t.Fatal("default HTTP transport has an unexpected type")
	}
	trustedTransport := transport.Clone()
	trustedTransport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	http.DefaultTransport = trustedTransport
	t.Cleanup(func() {
		http.DefaultTransport = originalTransport
		trustedTransport.CloseIdleConnections()
		server.Close()
	})
	return server
}

func completeCLIAuth(t *testing.T, server *httptest.Server, output *cliSynchronizedBuffer) {
	t.Helper()
	var authorizationURL string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.HasPrefix(line, server.URL+"/auth?") {
				authorizationURL = strings.TrimSpace(line)
				break
			}
		}
		if authorizationURL != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if authorizationURL == "" {
		t.Fatalf("OIDC authorization URL was not written; output=%q", output.String())
	}
	response, err := server.Client().Get(authorizationURL)
	if err != nil {
		t.Fatalf("complete fake OIDC authorization: %v", err)
	}
	_ = response.Body.Close()
}

func runCLIWithFakeOIDC(t *testing.T, server *httptest.Server, args []string) (int, string, string) {
	t.Helper()
	stdout := &cliSynchronizedBuffer{}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(context.Background(), args, stdout, &stderr, VersionInfo{Version: "test"})
	}()
	completeCLIAuth(t, server, stdout)
	select {
	case code := <-done:
		return code, stdout.String(), stderr.String()
	case <-time.After(10 * time.Second):
		t.Fatal("CLI command did not finish after OIDC callback")
		return 1, stdout.String(), stderr.String()
	}
}

func TestJobMessageSavesAndRetriesOnlyForOwner(t *testing.T) {
	server := newCLIAuthServer(t)
	t.Setenv("TAXION_OIDC_ISSUER", server.URL)
	t.Setenv("TAXION_OIDC_CLIENT_ID", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_AUDIENCE", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "http://127.0.0.1:0/callback")
	principal := authenticateCLIPrincipal(t, server)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	ctx := context.Background()
	database, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const jobID = "job_cli_message"
	_, err = database.CreateTrustedDraftJob(ctx, jobID, "Plan the work.",
		"cmd_11111111111111111111111111111111", principal.AuthenticatedAt(), principal)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	const commandID = "cmd_22222222222222222222222222222222"
	args := []string{"job", "message", "--store", path, "--body", "安全性を優先してください。",
		"--command-id", commandID, jobID}
	for range 2 {
		code, output, stderr := runCLIWithFakeOIDC(t, server, args)
		if code != 0 || !strings.Contains(output, "Job message saved (not delivered)") ||
			!strings.Contains(output, "Revision: 2") {
			t.Fatalf("job message exit=%d, output=%q, stderr=%q", code, output, stderr)
		}
	}
	other := newCLIAuthServer(t)
	t.Setenv("TAXION_OIDC_ISSUER", other.URL)
	code, _, stderr := runCLIWithFakeOIDC(t, other, args)
	if code != 1 || !strings.Contains(stderr, "does not own the Job") {
		t.Fatalf("non-owner exit=%d, stderr=%q", code, stderr)
	}

	database, err = store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.JobMessages) != 1 || job.JobMessages[0].Body != "安全性を優先してください。" ||
		job.JobMessages[0].Recipient.ID != domain.ControllerActorID || job.Revision != 2 {
		t.Fatalf("persisted Job messages = %#v, revision = %d", job.JobMessages, job.Revision)
	}
}

func TestJobMessageRejectsMissingBodyBeforeAuthentication(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"job", "message", "job_missing"}, &stdout, &stderr, VersionInfo{}); code != 2 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
	}
}

func TestAuthorizePlanningIssuesBoundedGrantAndSupportsIdempotentRetry(t *testing.T) {
	server := newCLIAuthServer(t)
	t.Setenv("TAXION_OIDC_ISSUER", server.URL)
	t.Setenv("TAXION_OIDC_CLIENT_ID", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_AUDIENCE", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "http://127.0.0.1:0/callback")
	path := filepath.Join(t.TempDir(), "jobs.sqlite")

	code, output, stderr := runCLIWithFakeOIDC(t, server, []string{
		"job", "create", "--store", path, "--request", "Create a bounded planning grant for this request.",
	})
	if code != 0 {
		t.Fatalf("job create exit code = %d, stderr=%q", code, stderr)
	}
	var jobID string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "ID: ") {
			jobID = strings.TrimPrefix(line, "ID: ")
			break
		}
	}
	if jobID == "" {
		t.Fatalf("trusted Job ID missing from output: %q", output)
	}

	deadline := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	args := []string{
		"job", "authorize-planning",
		"--store", path,
		"--provider", "provider.test",
		"--account", "account.primary",
		"--configuration-sha256", strings.Repeat("a", 64),
		"--repository", "https://github.com/example/project",
		"--commit", strings.Repeat("b", 40),
		"--read-only-mode", "snapshot",
		"--read-only-reference", "snapshot_123",
		"--read-only-sha256", strings.Repeat("c", 64),
		"--deadline", deadline,
		jobID,
	}
	code, output, stderr = runCLIWithFakeOIDC(t, server, args)
	if code != 0 {
		t.Fatalf("authorize-planning exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(output, "PlanningAuthorization issued") || !strings.Contains(output, "State: DRAFT") {
		t.Fatalf("authorize-planning output = %q", output)
	}
	var commandID string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "Command ID: ") {
			commandID = strings.TrimPrefix(line, "Command ID: ")
			break
		}
	}
	if commandID == "" {
		t.Fatalf("Command ID missing from output: %q", output)
	}
	var authorizationID string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "ID: plan_auth_") {
			authorizationID = strings.TrimPrefix(line, "ID: ")
			break
		}
	}
	if authorizationID == "" {
		t.Fatalf("PlanningAuthorization ID missing from output: %q", output)
	}

	retryArgs := append(append([]string(nil), args[:len(args)-1]...), "--command-id", commandID, jobID)
	code, retryOutput, stderr := runCLIWithFakeOIDC(t, server, retryArgs)
	if code != 0 {
		t.Fatalf("idempotent authorize-planning retry exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(retryOutput, "Revision: 2") {
		t.Fatalf("retry output = %q, want original revision 2", retryOutput)
	}

	startArgs := []string{"job", "start-planning", "--store", path, "--authorization-id", authorizationID, jobID}
	code, startOutput, stderr := runCLIWithFakeOIDC(t, server, startArgs)
	if code != 0 {
		t.Fatalf("start-planning exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(startOutput, "Taskless PLANNER Start intent persisted") ||
		!strings.Contains(startOutput, "State: DRAFT") || !strings.Contains(startOutput, "Operation ID: provider_op_") {
		t.Fatalf("start-planning output = %q", startOutput)
	}
	var startCommandID string
	for _, line := range strings.Split(startOutput, "\n") {
		if strings.HasPrefix(line, "Command ID: ") {
			startCommandID = strings.TrimPrefix(line, "Command ID: ")
			break
		}
	}
	if startCommandID == "" {
		t.Fatalf("start Command ID missing from output: %q", startOutput)
	}
	startRetryArgs := []string{"job", "start-planning", "--store", path,
		"--authorization-id", authorizationID, "--command-id", startCommandID, jobID}
	code, startRetryOutput, stderr := runCLIWithFakeOIDC(t, server, startRetryArgs)
	if code != 0 {
		t.Fatalf("idempotent start-planning retry exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(startRetryOutput, "Revision: 3") {
		t.Fatalf("start retry output = %q, want original revision 3", startRetryOutput)
	}

	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open Job store: %v", err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if job.State != domain.JobDraft || job.Revision != 3 || len(job.PlanningAuthorizations) != 1 ||
		len(job.RoleExecutions) != 1 || len(job.ProviderStartIntents) != 1 {
		t.Fatalf("persisted Job = %#v", job)
	}
	grant := job.PlanningAuthorizations[0]
	if grant.CommandID != commandID ||
		grant.ReadOnlyBoundary.Mode != domain.PlanningReadOnlyBoundarySnapshot ||
		grant.ReadOnlyBoundary.Reference != "snapshot_123" || grant.ReadOnlyBoundary.SHA256 != strings.Repeat("c", 64) {
		t.Fatalf("persisted PlanningAuthorization = %#v", grant)
	}
	const messageCommand = "cmd_33333333333333333333333333333333"
	roleID := job.RoleExecutions[0].ID
	code, _, stderr = runCLIWithFakeOIDC(t, server, []string{"job", "message", "--store", path,
		"--body", "Please clarify the constraints.", "--to", roleID, "--command-id", messageCommand, jobID})
	if code != 0 {
		t.Fatalf("message to Planner exit=%d, stderr=%q", code, stderr)
	}
	code, _, stderr = runCLIWithFakeOIDC(t, server, []string{"job", "message", "--store", path,
		"--body", "Additional context.", "--reply-to", domain.JobMessageID(messageCommand), jobID})
	if code != 0 {
		t.Fatalf("message reply exit=%d, stderr=%q", code, stderr)
	}
	code, _, _ = runCLIWithFakeOIDC(t, server, []string{"job", "message", "--store", path,
		"--body", "Invalid recipient.", "--to", "missing_role", jobID})
	if code != 1 {
		t.Fatalf("message to missing role exit=%d, want 1", code)
	}
	job, err = database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.JobMessages) != 2 || job.JobMessages[0].Recipient.ID != roleID ||
		job.JobMessages[0].Recipient.Kind != domain.ActorPlanner ||
		job.JobMessages[1].ReplyToMessageID != job.JobMessages[0].ID {
		t.Fatalf("persisted messages = %#v", job.JobMessages)
	}
}

func TestAuthorizePlanningRejectsInvalidArgumentsBeforeAuthentication(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"job", "authorize-planning",
		"--provider", "provider.test",
		"--account", "account.primary",
		"--configuration-sha256", strings.Repeat("a", 64),
		"--repository", "https://github.com/example/project",
		"--commit", strings.Repeat("b", 40),
		"--read-only-mode", "invalid",
		"--read-only-reference", "snapshot_123",
		"--read-only-sha256", strings.Repeat("c", 64),
		"--deadline", time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"job_missing",
	}, &stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("authorize-planning exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "TAXION_OIDC_ISSUER") {
		t.Fatalf("invalid arguments reached OIDC authentication: %q", stderr.String())
	}
}

func authenticateCLIPrincipal(t *testing.T, server *httptest.Server) auth.AuthenticatedPrincipal {
	t.Helper()
	authenticator, err := auth.NewOIDCAuthenticator(auth.OIDCConfig{
		Issuer: server.URL, ClientID: "taxion-cli-test", Audience: "taxion-cli-test",
		RedirectURI: "http://127.0.0.1:0/callback", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOIDCAuthenticator: %v", err)
	}
	output := &cliSynchronizedBuffer{}
	type result struct {
		principal auth.AuthenticatedPrincipal
		err       error
	}
	done := make(chan result, 1)
	go func() {
		principal, err := authenticator.Authenticate(context.Background(), output)
		done <- result{principal: principal, err: err}
	}()
	completeCLIAuth(t, server, output)
	select {
	case completed := <-done:
		if completed.err != nil {
			t.Fatalf("Authenticate: %v", completed.err)
		}
		return completed.principal
	case <-time.After(10 * time.Second):
		t.Fatal("OIDC authentication did not complete")
		return auth.AuthenticatedPrincipal{}
	}
}

func TestJobApproveCLIRequiresOIDCAndApprovesExactRevision(t *testing.T) {
	server := newCLIAuthServer(t)
	t.Setenv("TAXION_OIDC_ISSUER", server.URL)
	t.Setenv("TAXION_OIDC_CLIENT_ID", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_AUDIENCE", "taxion-cli-test")
	t.Setenv("TAXION_OIDC_REDIRECT_URI", "http://127.0.0.1:0/callback")
	principal := authenticateCLIPrincipal(t, server)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	database, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	jobID := "job_cli_approval"
	if _, err := database.CreateTrustedDraftJob(
		ctx, jobID, "Deliver the approved bounded feature.",
		"cmd_78787878787878787878787878787878", principal.AuthenticatedAt(), principal,
	); err != nil {
		t.Fatalf("CreateTrustedDraftJob: %v", err)
	}
	job, err := database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	now := time.Now().UTC()
	grantCommandID := "cmd_89898989898989898989898989898989"
	grant, err := domain.NewPlanningAuthorization(job, principal.PrincipalID(), grantCommandID,
		domain.PlanningAuthorizationRequest{
			ProviderID: "provider.test", AccountID: "account.primary",
			ConfigurationSHA256: strings.Repeat("a", 64),
			RepositoryID:        "https://github.com/example/project@" + strings.Repeat("b", 40),
			ReadOnlyBoundary: domain.PlanningReadOnlyBoundary{
				Mode: domain.PlanningReadOnlyBoundarySnapshot, Reference: "snapshot_1",
				SHA256: strings.Repeat("c", 64),
			},

			Deadline: now.Add(time.Hour),
		}, now)
	if err != nil {
		t.Fatalf("NewPlanningAuthorization: %v", err)
	}
	if _, err := database.AddPlanningAuthorization(ctx, jobID, job.Revision, grantCommandID, grant, principal); err != nil {
		t.Fatalf("AddPlanningAuthorization: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob after grant: %v", err)
	}
	startCommandID := "cmd_90909090909090909090909090909090"
	_, execution, intent, err := database.StartTasklessPlanner(ctx, jobID, job.Revision, grant.ID, startCommandID, principal)
	if err != nil {
		t.Fatalf("StartTasklessPlanner: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob after Start intent: %v", err)
	}
	if _, _, err := database.AddProviderStartObservation(
		ctx, jobID, job.Revision, intent.ID,
		domain.ProviderStartObservationCommandID(intent.ID, domain.ProviderStartAccepted, "session_1", "receipt_1", strings.Repeat("d", 64), false),
		domain.ProviderStartAccepted, "session_1", "receipt_1", strings.Repeat("d", 64), false, principal,
	); err != nil {
		t.Fatalf("AddProviderStartObservation: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob before Planner Turn: %v", err)
	}
	_, turn, err := database.AddPlanningTurnIntent(
		ctx, jobID, job.Revision, execution.ID, "session_1",
		"cmd_d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4", strings.Repeat("a", 64), principal,
	)
	if err != nil {
		t.Fatalf("AddPlanningTurnIntent: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob before Planner Turn observation: %v", err)
	}
	if _, _, err := database.AddPlanningTurnObservation(
		ctx, jobID, job.Revision, turn.ID,
		"cmd_e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5",
		domain.PlanningTurnCompleted, strings.Repeat("b", 64), false, principal,
	); err != nil {
		t.Fatalf("AddPlanningTurnObservation: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob before Planner Result: %v", err)
	}
	resultContent := "Final Planner result"
	resultSum := sha256.Sum256([]byte(resultContent))
	resultDigest := hex.EncodeToString(resultSum[:])
	_, sourceResult, err := database.AddProviderResultObservation(
		ctx, jobID, job.Revision, execution.ID, turn.OperationID, turn.ID, "session_1",
		resultContent, resultDigest, true, strings.Repeat("c", 64), principal,
	)
	if err != nil {
		t.Fatalf("AddProviderResultObservation: %v", err)
	}
	contract := domain.JobContract{
		Purpose:            "Deliver the approved bounded feature",
		Constraints:        []string{"Preserve the authorization boundary"},
		TargetRepositories: []string{"https://github.com/example/project"},
		Workspaces:         []string{"workspace/main"},
		AcceptanceCriteria: []string{"Linux tests pass"},
		RequiredEvidence:   []string{"Linux CI"},

		ConcurrencyCeiling:      1,
		Deadline:                now.Add(45 * time.Minute),
		ProhibitedEffects:       []string{"publish"},
		ApprovalRequiredEffects: []string{"external.delete"},
		ConfigurationSHA256:     strings.Repeat("a", 64),
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob before proposal: %v", err)
	}
	_, revision, err := database.AddJobContractRevision(
		ctx, jobID, job.Revision, "cmd_b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", execution.ID,
		sourceResult.ID, sourceResult.ContentSHA256, contract,
	)
	if err != nil {
		t.Fatalf("AddJobContractRevision: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close setup Store: %v", err)
	}

	approvalCommandID := "cmd_c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	args := []string{
		"job", "approve", "--store", path,
		"--revision", "1",
		"--canonical-hash", revision.CanonicalHash,
		"--canonicalization-version", "1",
		"--reason", "Reviewed and approved the exact bounded scope",
		"--command-id", approvalCommandID,
		jobID,
	}
	code, output, stderr := runCLIWithFakeOIDC(t, server, args)
	if code != 0 {
		t.Fatalf("job approve exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(output, "JobApproval recorded") ||
		!strings.Contains(output, "Canonical Hash: "+revision.CanonicalHash) ||
		!strings.Contains(output, "State: ACTIVE") {
		t.Fatalf("job approve output = %q", output)
	}

	database, err = store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen Store: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil || job.State != domain.JobActive || len(job.JobApprovals) != 1 ||
		job.JobApprovals[0].CanonicalHash != revision.CanonicalHash ||
		job.JobApprovals[0].ApproverPrincipalID != principal.PrincipalID() {
		t.Fatalf("Job after approval = %#v err=%v", job, err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close Store: %v", err)
	}

	code, retryOutput, stderr := runCLIWithFakeOIDC(t, server, args)
	if code != 0 || !strings.Contains(retryOutput, "JobApproval recorded") {
		t.Fatalf("idempotent job approve retry: code=%d output=%q stderr=%q", code, retryOutput, stderr)
	}
	database, err = store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen Store after retry: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil || job.State != domain.JobActive || len(job.JobApprovals) != 1 {
		t.Fatalf("approval retry appended another fact: approvals=%d state=%s err=%v", len(job.JobApprovals), job.State, err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close Store after approval retry: %v", err)
	}

	amendedContract := contract
	amendedContract.Purpose = "Deliver the explicitly amended bounded feature"
	amendedContract.ConcurrencyCeiling++
	amendedContract.Deadline = time.Now().UTC().Add(2 * time.Hour)
	contractJSON, err := json.Marshal(amendedContract)
	if err != nil {
		t.Fatalf("Marshal amended JobContract: %v", err)
	}
	contractPath := filepath.Join(t.TempDir(), "amended-job-contract.json")
	if err := os.WriteFile(contractPath, contractJSON, 0o600); err != nil {
		t.Fatalf("write amended JobContract: %v", err)
	}
	amendmentCommandID := "cmd_d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1"
	amendArgs := []string{
		"job", "amend", "--store", path,
		"--revision", "1",
		"--canonical-hash", revision.CanonicalHash,
		"--reason", "Human-reviewed change to the approved target",
		"--contract-file", contractPath,
		"--command-id", amendmentCommandID,
		jobID,
	}
	code, amendOutput, stderr := runCLIWithFakeOIDC(t, server, amendArgs)
	if code != 0 || !strings.Contains(amendOutput, "Origin: HUMAN_AMENDMENT") ||
		!strings.Contains(amendOutput, "State at amendment: DRAFT") || !strings.Contains(amendOutput, "Current Job State: DRAFT") {
		t.Fatalf("job amend: code=%d output=%q stderr=%q", code, amendOutput, stderr)
	}
	database, err = store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen Store after amendment: %v", err)
	}
	job, err = database.GetJob(ctx, jobID)
	if err != nil || job.State != domain.JobDraft || len(job.JobContractRevisions) != 2 ||
		len(job.JobApprovals) != 1 || job.JobContractRevisions[1].Origin != domain.JobContractRevisionOriginHumanAmendment {
		t.Fatalf("Job after amendment = %#v err=%v", job, err)
	}
	amendedRevision := job.JobContractRevisions[1]
	if err := database.Close(); err != nil {
		t.Fatalf("close Store after amendment: %v", err)
	}

	code, amendRetryOutput, stderr := runCLIWithFakeOIDC(t, server, amendArgs)
	if code != 0 || !strings.Contains(amendRetryOutput, "Origin: HUMAN_AMENDMENT") {
		t.Fatalf("idempotent job amend retry: code=%d output=%q stderr=%q", code, amendRetryOutput, stderr)
	}
	approvalAmendedArgs := []string{
		"job", "approve", "--store", path,
		"--revision", "2",
		"--canonical-hash", amendedRevision.CanonicalHash,
		"--canonicalization-version", "1",
		"--reason", "Approved the amended exact scope",
		"--command-id", "cmd_d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2",
		jobID,
	}
	code, amendedApprovalOutput, stderr := runCLIWithFakeOIDC(t, server, approvalAmendedArgs)
	if code != 0 || !strings.Contains(amendedApprovalOutput, "State: ACTIVE") {
		t.Fatalf("approve amended revision: code=%d output=%q stderr=%q", code, amendedApprovalOutput, stderr)
	}
	database, err = store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen Store after amended approval: %v", err)
	}
	defer database.Close()
	job, err = database.GetJob(ctx, jobID)
	if err != nil || job.State != domain.JobActive || len(job.JobContractRevisions) != 2 ||
		len(job.JobApprovals) != 2 || job.JobApprovals[0].ContractRevision != 1 ||
		job.JobApprovals[1].ContractRevision != 2 {
		t.Fatalf("Job after amendment reapproval = %#v err=%v", job, err)
	}
}

func TestJobContractCLIRejectsIncompleteInputsBeforeAuthentication(t *testing.T) {
	t.Setenv("TAXION_OIDC_ISSUER", "")
	path := filepath.Join(t.TempDir(), "must-not-exist", "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"job", "approve", "--store", path, "job_missing"},
		&stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Store path exists after invalid approval request: %v", err)
	}

	amendPath := filepath.Join(t.TempDir(), "must-not-exist", "amend.sqlite")
	code = Run(context.Background(), []string{"job", "amend", "--store", amendPath, "job_missing"},
		&stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("amend exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(amendPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Store path exists after invalid amendment request: %v", err)
	}

	invalidContractPath := filepath.Join(t.TempDir(), "invalid-contract.json")
	if err := os.WriteFile(invalidContractPath, []byte("not JSON"), 0o600); err != nil {
		t.Fatalf("write invalid contract: %v", err)
	}
	invalidStorePath := filepath.Join(t.TempDir(), "must-not-open", "invalid.sqlite")
	var amendStdout, amendStderr bytes.Buffer
	code = Run(context.Background(), []string{
		"job", "amend", "--store", invalidStorePath, "--revision", "1",
		"--canonical-hash", strings.Repeat("0", 64), "--reason", "test invalid JSON",
		"--contract-file", invalidContractPath, "job_missing",
	}, &amendStdout, &amendStderr, VersionInfo{})
	if code != 1 || !strings.Contains(amendStderr.String(), "JSON") {
		t.Fatalf("invalid amendment JSON exit code = %d, stderr=%q", code, amendStderr.String())
	}
	if _, err := os.Stat(invalidStorePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Store path exists after invalid amendment JSON: %v", err)
	}

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "invalid UTF-8", data: []byte{0xff}},
		{name: "oversized", data: bytes.Repeat([]byte(" "), (1<<20)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contractPath := filepath.Join(t.TempDir(), "contract.json")
			if err := os.WriteFile(contractPath, tc.data, 0o600); err != nil {
				t.Fatalf("write contract file: %v", err)
			}
			storePath := filepath.Join(t.TempDir(), "must-not-open", "jobs.sqlite")
			var out, errOut bytes.Buffer
			code := Run(context.Background(), []string{
				"job", "amend", "--store", storePath, "--revision", "1",
				"--canonical-hash", strings.Repeat("0", 64), "--reason", "test invalid file",
				"--contract-file", contractPath, "job_missing",
			}, &out, &errOut, VersionInfo{})
			if code != 2 {
				t.Fatalf("amend exit code = %d, want 2; stderr=%q", code, errOut.String())
			}
			if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Store path exists after invalid contract file: %v", err)
			}
		})
	}
}

func TestDevProviderRunRequiresPrompt(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "provider", "run"}, &stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--prompt") {
		t.Fatalf("stderr = %q, want prompt guidance", stderr.String())
	}
}

func TestRunRequiresRequestAndCoderOptIn(t *testing.T) {
	for _, args := range [][]string{
		{"run"},
		{"run", "--request", "edit a file"},
		{"run", "--allow-coder-tools"},
		{"run", "--request", "edit a file", "--allow-coder-tools", "--provider", "opencode"},
		{"run", "--request", "edit a file", "--allow-coder-tools", "--command", "/tmp/other-acp"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 2 {
			t.Fatalf("args=%v exit=%d, stderr=%q", args, code, stderr.String())
		}
	}
}

func TestRunStopsBeforeProviderWhenJobIDCannotBeWritten(t *testing.T) {
	if os.Getenv("TAXION_TEST_BROKEN_PIPE") == "1" {
		os.Exit(Run(context.Background(), []string{"run", "--working-directory", os.Getenv("TAXION_TEST_WORKDIR"),
			"--store", os.Getenv("TAXION_TEST_STORE"), "--request", "synthetic request", "--allow-coder-tools"},
			os.Stdout, os.Stderr, VersionInfo{}))
	}
	if runtime.GOOS != "linux" {
		t.Skip("fixture requires a POSIX shell and SIGPIPE behavior")
	}
	for _, brokenPipe := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken-pipe=%t", brokenPipe), func(t *testing.T) {
			helper := fakeCopilot(t)
			marker := filepath.Join(t.TempDir(), "provider-started")
			script := "#!/bin/sh\n: > '" + strings.ReplaceAll(marker, "'", "'\\''") + "'\nexit 1\n"
			if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path, work := filepath.Join(t.TempDir(), "jobs.sqlite"), t.TempDir()
			if brokenPipe {
				t.Setenv("TAXION_TEST_BROKEN_PIPE", "1")
				t.Setenv("TAXION_TEST_WORKDIR", work)
				t.Setenv("TAXION_TEST_STORE", path)
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				read.Close()
				defer write.Close()
				cmd := exec.Command(os.Args[0], "-test.run=^TestRunStopsBeforeProviderWhenJobIDCannotBeWritten$")
				cmd.Stdout = write
				if err := cmd.Run(); err == nil {
					t.Fatal("expected broken pipe to stop the command")
				}
			} else {
				output := cliWriterFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
				var stderr bytes.Buffer
				code := Run(context.Background(), []string{"run", "--working-directory", work,
					"--store", path, "--request", "synthetic request", "--allow-coder-tools"}, output, &stderr, VersionInfo{})
				if code != 1 || !strings.Contains(stderr.String(), "Job ID") || !strings.Contains(stderr.String(), "job list") {
					t.Fatalf("exit=%d, stderr=%q", code, &stderr)
				}
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("provider started despite failed Job ID output: %v", err)
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			jobs, err := database.ListJobs(context.Background(), 10)
			if err != nil || len(jobs) != 1 || len(jobs[0].JobMessages) != 0 {
				t.Fatalf("saved jobs=%#v, err=%v", jobs, err)
			}
		})
	}
}

func TestRunSetupFailureDoesNotClaimJob(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fixture requires a POSIX shell and Unix TMPDIR failure injection")
	}
	helper := fakeCopilot(t)
	marker := filepath.Join(t.TempDir(), "provider-started")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, work := filepath.Join(t.TempDir(), "jobs.sqlite"), t.TempDir()
	temp := t.TempDir()
	missingTemp := filepath.Join(temp, "missing")
	t.Setenv("TMPDIR", missingTemp)
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"run", "--working-directory", work,
		"--store", path, "--request", "synthetic request", "--allow-coder-tools"},
		&stdout, &stderr, VersionInfo{}); code != 1 {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("provider started: %v", err)
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	job := jobs[0]
	if len(job.JobMessages) != 0 || !strings.Contains(stdout.String(), job.ID) {
		t.Fatalf("pre-start failure did not preserve the empty Job and its ID")
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	fake := fakeOpenCode(t)
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", fake, "--working-directory", work, "--store", path, "--job", job.ID},
		&stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("known pre-start failure blocked the Job: exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunCollaboratesAndSavesLocalJob(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	for _, consult := range []bool{false, true} {
		t.Run(fmt.Sprintf("consult=%t", consult), func(t *testing.T) {
			helper := fakeCopilot(t)
			t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			work := testGitWorkspace(t)
			for _, file := range []string{"test-tool-permission", "require-workspace-diff"} {
				if err := os.WriteFile(filepath.Join(work, file), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			args := []string{"run",
				"--working-directory", work, "--store", path,
				"--request", "Original task: test review cycle; product text-only review", "--allow-coder-tools"}
			if consult {
				args = append(args, "--consult")
			}
			code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{})
			if code != 0 || !strings.Contains(stdout.String(), "Reviewer re-review:\n"+localReviewEvidenceNotice) ||
				!strings.Contains(stdout.String(), "review complete") ||
				!strings.Contains(stderr.String(), "review complete") ||
				!strings.Contains(stdout.String(), "Local collaboration saved") ||
				!strings.Contains(stderr.String(), "do not resume or start another Job") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			if data, err := os.ReadFile(filepath.Join(work, "coder-artifact")); err != nil || string(data) != "revised output" {
				t.Fatalf("coder artifact=%q, err=%v", data, err)
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			jobs, err := database.ListJobs(context.Background(), 10)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("jobs=%v err=%v", jobs, err)
			}
			job, err := database.GetJob(context.Background(), jobs[0].ID)
			wantMessages := 6
			if consult {
				wantMessages = 8
				if !strings.Contains(stdout.String(), "Planner answer:\nplanner answer") {
					t.Fatalf("missing planner answer: %q", stdout.String())
				}
			}
			if err != nil || len(job.JobMessages) != wantMessages ||
				!strings.Contains(job.JobMessages[len(job.JobMessages)-1].Body, "review complete") {
				t.Fatalf("job=%#v err=%v", job, err)
			}
		})
	}
}

func TestRunPausesAndContinuesSavedWork(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	work := testGitWorkspace(t)
	if err := os.WriteFile(filepath.Join(work, "test-tool-permission"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run", "--working-directory", work, "--store", path,
		"--request", "Original task: test review cycle", "--allow-coder-tools", "--pause-after-coder"}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "Paused after Coder") ||
		!strings.Contains(stdout.String(), "Paused workspace changes (historical snapshot):") ||
		!strings.Contains(stdout.String(), "+coder output") || strings.Contains(stdout.String(), "Reviewer feedback:") {
		t.Fatalf("pause exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[0], "Local Job ID: ")
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"run", "--working-directory", work, "--store", path, "--job", jobID,
		"--request", "Continue remaining work", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "Reviewer re-review:") ||
		!strings.Contains(stdout.String(), "review complete") {
		t.Fatalf("continue exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if data, err := os.ReadFile(filepath.Join(work, "coder-artifact")); err != nil || string(data) != "revised output" {
		t.Fatalf("continued work=%q, err=%v", data, err)
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 || jobs[0].ID != jobID {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
}

func TestRunDoesNotContinueUnresolvedJob(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	work := testGitWorkspace(t)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run", "--working-directory", work, "--store", path,
		"--request", "simulate provider failure", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code == 0 || !strings.HasPrefix(stdout.String(), "Local Job ID: ") {
		t.Fatalf("initial exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[0], "Local Job ID: ")
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"run", "--working-directory", work, "--store", path,
		"--job", jobID, "--request", "continue", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code == 0 || !strings.Contains(stderr.String(), "previous local run is unresolved or untracked; do not resend") {
		t.Fatalf("continue exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunPreservesRequestWhenProviderFails(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run",
		"--working-directory", t.TempDir(), "--store", path,
		"--request", "simulate provider failure", "--allow-coder-tools"},
		&stdout, &stderr, VersionInfo{})
	if code != 1 || !strings.Contains(stdout.String(), "Local Job ID:") ||
		!strings.Contains(stderr.String(), "do not resume or start another Job") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	job, err := database.GetJob(context.Background(), jobs[0].ID)
	if err != nil || len(job.JobMessages) != 1 || job.JobMessages[0].Body != "simulate provider failure" {
		t.Fatalf("job=%#v err=%v", job, err)
	}
}

func fakeOpenCode(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fakeNativeACP(t, "opencode")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(t.TempDir(), "opencode")
	quoted := "'" + strings.ReplaceAll(executable, "'", "'\\''") + "'"
	sessionFile := "'" + strings.ReplaceAll(filepath.Join(t.TempDir(), "reviewer-session-id"), "'", "'\\''") + "'"
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = acp ] || exit 1\nTAXION_TEST_CLI_HELPER=1 TAXION_TEST_REVIEW_SESSION_FILE=%s exec %s -test.run=^TestDevProviderACPHelper$\n", sessionFile, quoted)
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return helper
}

func fakeCopilot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fakeNativeACP(t, "copilot")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(t.TempDir(), "copilot")
	quoted := "'" + strings.ReplaceAll(executable, "'", "'\\''") + "'"
	sessionFile := "'" + strings.ReplaceAll(filepath.Join(t.TempDir(), "reviewer-session-id"), "'", "'\\''") + "'"
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "--acp --stdio --no-auto-update") text_only=0 ;;
  "--acp --stdio --no-auto-update --available-tools=__taxion_no_tools__ --disable-builtin-mcps --no-custom-instructions"|"--acp --stdio --no-auto-update --available-tools=ask_user --disable-builtin-mcps --no-custom-instructions") text_only=1 ;;
  *) exit 1 ;;
esac
TAXION_TEST_CLI_HELPER=1 TAXION_TEST_COPILOT=1 TAXION_TEST_TEXT_ONLY="$text_only" TAXION_TEST_REVIEW_SESSION_FILE=%s exec %s -test.run=^TestDevProviderACPHelper$
`, sessionFile, quoted)
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return helper
}

func fakeNativeACP(t *testing.T, name string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(t.TempDir(), name+".exe")
	if err := os.WriteFile(helper, binary, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAXION_TEST_NATIVE_CLI_HELPER", "1")
	t.Setenv("TAXION_TEST_REVIEW_SESSION_FILE", filepath.Join(t.TempDir(), "reviewer-session-id"))
	return helper
}

func TestMain(m *testing.M) {
	if os.Getenv("TAXION_TEST_NATIVE_CLI_HELPER") == "1" && len(os.Args) > 1 &&
		(os.Args[1] == "--acp" || os.Args[1] == "acp") {
		textOnly := "0"
		copilot := "1"
		switch strings.Join(os.Args[1:], " ") {
		case "acp":
			copilot = ""
		case "--acp --stdio --no-auto-update":
		case "--acp --stdio --no-auto-update --available-tools=__taxion_no_tools__ --disable-builtin-mcps --no-custom-instructions",
			"--acp --stdio --no-auto-update --available-tools=ask_user --disable-builtin-mcps --no-custom-instructions":
			textOnly = "1"
		default:
			os.Exit(1)
		}
		os.Setenv("TAXION_TEST_CLI_HELPER", "1")
		os.Setenv("TAXION_TEST_COPILOT", copilot)
		os.Setenv("TAXION_TEST_TEXT_ONLY", textOnly)
		os.Args = []string{os.Args[0], "-test.run=^TestDevProviderACPHelper$"}
	}
	os.Exit(m.Run())
}

func TestDevProviderRunOpenCode(t *testing.T) {
	helper := fakeOpenCode(t)
	t.Setenv("TAXION_TEST_HOST_SECRET", "synthetic-inherited-setting")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", t.TempDir(), "--prompt", "hello"},
		&stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "Provider: opencode") ||
		!strings.Contains(stdout.String(), "hello from ACP") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDevProviderRunPreservesConfiguredModel(t *testing.T) {
	helper := fakeOpenCode(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "different-model"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--prompt", "hello"},
		&stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "hello from ACP") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(work, "prompt-reached")); err != nil {
		t.Fatalf("configured model was not used: %v", err)
	}
}

func TestLocalJobPromptStopsAtOwnQuestion(t *testing.T) {
	job := domain.Job{Request: "original", JobMessages: []domain.JobMessage{
		{ID: "first", Sender: domain.ActorRef{Kind: domain.ActorController}, Recipient: domain.ActorRef{Kind: domain.ActorOrchestrator}, Body: "first question"},
		{ID: "second", Sender: domain.ActorRef{Kind: domain.ActorController}, Recipient: domain.ActorRef{Kind: domain.ActorOrchestrator}, Body: "later question"},
	}}
	prompt, err := localJobPrompt(job, "first")
	if err != nil || !strings.Contains(prompt, "first question") || strings.Contains(prompt, "later question") {
		t.Fatalf("prompt=%q, err=%v", prompt, err)
	}
	if _, err := localJobPrompt(job, "missing"); err == nil {
		t.Fatal("missing saved question was accepted")
	}
}

func TestDevProviderConversationPersistsAndReusesLocalJobHistory(t *testing.T) {
	helper := fakeOpenCode(t)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "The original request."}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	for _, prompt := range []string{"Remember the token HARBOR42.", "what token?"} {
		stdout.Reset()
		stderr.Reset()
		code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
			"--command", helper, "--working-directory", t.TempDir(), "--store", path,
			"--job", jobID, "--prompt", prompt}, &stdout, &stderr, VersionInfo{})
		if code != 0 || !strings.Contains(stdout.String(), "Local Job conversation saved") {
			t.Fatalf("conversation exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
		}
	}
	if !strings.Contains(stdout.String(), "HARBOR42") {
		t.Fatalf("follow-up response=%q", stdout.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.JobMessages) != 4 ||
		job.JobMessages[0].Sender.Kind != domain.ActorController ||
		job.JobMessages[1].Sender.Kind != domain.ActorOrchestrator ||
		job.JobMessages[1].ReplyToMessageID != job.JobMessages[0].ID ||
		job.JobMessages[3].ReplyToMessageID != job.JobMessages[2].ID ||
		job.JobMessages[3].Body != "HARBOR42" {
		t.Fatalf("stored conversation=%#v", job.JobMessages)
	}
}

func TestDevProviderUsesLocalJobRequestWhenPromptOmitted(t *testing.T) {
	helper := fakeOpenCode(t)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Remember the token HARBOR42."}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", t.TempDir(), "--store", path,
		"--job", jobID}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "remembered") {
		t.Fatalf("run exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.JobMessages) != 2 || job.JobMessages[0].Body != job.Request || job.JobMessages[1].Body != "remembered" {
		t.Fatalf("stored conversation=%#v", job.JobMessages)
	}
}

func TestDevProviderConversationPreservesAnswerWhenCloseFails(t *testing.T) {
	for _, failure := range []string{"close-fail", "close-exit-fail"} {
		t.Run(failure, func(t *testing.T) {
			helper := fakeOpenCode(t)
			work := t.TempDir()
			if err := os.WriteFile(filepath.Join(work, failure), nil, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
				"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
			}
			jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
			stdout.Reset()
			stderr.Reset()
			code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
				"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
				"--prompt", "hello"}, &stdout, &stderr, VersionInfo{})
			if code != 1 || !strings.Contains(stderr.String(), "did not close cleanly") ||
				!strings.Contains(stdout.String(), "Local Job conversation saved") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			if failure == "close-exit-fail" && !strings.Contains(stderr.String(), "ACP process exited unsuccessfully") {
				t.Fatalf("missing process-exit diagnostic: %q", stderr.String())
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			job, err := database.GetJob(context.Background(), jobID)
			if err != nil {
				t.Fatal(err)
			}
			if len(job.JobMessages) != 2 || job.JobMessages[1].Body != "hello from ACP" ||
				job.JobMessages[1].ReplyToMessageID != job.JobMessages[0].ID {
				t.Fatalf("stored conversation=%#v", job.JobMessages)
			}
		})
	}
}

type cliWriterFunc func([]byte) (int, error)

func (f cliWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestDevProviderConversationSavesAndClosesBeforeOutput(t *testing.T) {
	helper := fakeOpenCode(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "track-close"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	firstWrite := true
	output := cliWriterFunc(func(p []byte) (int, error) {
		if firstWrite {
			firstWrite = false
			if _, err := os.Stat(filepath.Join(work, "close-reached")); err != nil {
				t.Errorf("provider was not closed before output: %v", err)
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Errorf("open store before output: %v", err)
			} else {
				job, err := database.GetJob(context.Background(), jobID)
				_ = database.Close()
				if err != nil || len(job.JobMessages) != 2 || job.JobMessages[1].Body != "hello from ACP" {
					t.Errorf("answer before output = %#v, error = %v", job.JobMessages, err)
				}
			}
		}
		return stdout.Write(p)
	})
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
		"--prompt", "hello"}, output, &stderr, VersionInfo{}); code != 0 || firstWrite {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDevProviderConsultsAndResumesMainSession(t *testing.T) {
	helper := fakeOpenCode(t)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", t.TempDir(), "--store", path, "--job", jobID,
		"--prompt", "test consultation", "--consult"}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "final answer with consultation") {
		t.Fatalf("consult exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"test consultation", "Main agent question:\nconsultation question",
		"Consulting agent answer:\nconsultation answer", "Main agent answer:\nfinal answer with consultation"}
	if len(job.JobMessages) != len(want) {
		t.Fatalf("messages=%#v", job.JobMessages)
	}
	for i, body := range want {
		message := job.JobMessages[i]
		if message.Body != body || (i > 0 && message.ReplyToMessageID != job.JobMessages[i-1].ID) {
			t.Fatalf("message %d = %#v", i, message)
		}
	}
}

func TestDevProviderConsultRequiresLocalJob(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--prompt", "test", "--consult"},
		&stdout, &stderr, VersionInfo{}); code != 2 {
		t.Fatalf("exit=%d, stderr=%q", code, stderr.String())
	}
}

func TestDevProviderReviewCycle(t *testing.T) {
	for _, test := range []struct {
		name          string
		consult       bool
		defaultPrompt bool
		fail          string
		messageCount  int
	}{
		{name: "review-text-only-empty-workspace", messageCount: 6},
		{name: "review-job-request", defaultPrompt: true, messageCount: 6},
		{name: "review-fails", fail: "review-fail", messageCount: 3},
		{name: "consult-and-review", consult: true, messageCount: 8},
		{name: "planner-fails", consult: true, fail: "planner-fail", messageCount: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			helper := fakeOpenCode(t)
			work := t.TempDir()
			if test.consult {
				if err := os.WriteFile(filepath.Join(work, "require-review-consult"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test.fail != "" {
				if err := os.WriteFile(filepath.Join(work, test.fail), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			request := "Original task"
			if test.defaultPrompt {
				request = "Original task: test review cycle"
			}
			if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
				"--request", request}, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
			}
			jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
			stdout.Reset()
			stderr.Reset()
			args := []string{"dev", "provider", "run", "--provider", "opencode",
				"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
				"--review"}
			prompt := "test review cycle"
			if test.defaultPrompt {
				prompt = request
			} else {
				args = append(args, "--prompt", prompt)
			}
			if test.consult {
				args = append(args, "--consult")
			}
			code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{})
			if (test.fail == "" && code != 0) || (test.fail != "" && code != 1) {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			if test.fail == "" && (!strings.Contains(stdout.String(), "Reviewer re-review:\n"+localReviewEvidenceNotice) ||
				!strings.Contains(stdout.String(), "review complete")) {
				t.Fatalf("missing final review in output: %q", stdout.String())
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			job, err := database.GetJob(context.Background(), jobID)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{prompt, "Planner plan:\nplan"}
			if test.consult {
				want = append(want, "Coder question:\ncoder question", "Planner answer:\nplanner answer")
			}
			want = append(want, "Coder work:\ndraft", "Reviewer feedback:\n"+localReviewEvidenceNotice+"\n\nfeedback",
				"Coder revision:\nrevision", "Reviewer re-review:\n"+localReviewEvidenceNotice+"\n\nreview complete")
			want = want[:test.messageCount]
			if len(job.JobMessages) != len(want) {
				t.Fatalf("messages=%#v", job.JobMessages)
			}
			for i, body := range want {
				message := job.JobMessages[i]
				if message.Body != body ||
					(i > 0 && (message.Sender.Kind != domain.ActorOrchestrator ||
						message.ReplyToMessageID != job.JobMessages[i-1].ID)) {
					t.Fatalf("message %d = %#v", i, message)
				}
			}
		})
	}
}

func TestRunQuestionsReturnToTheSameSessions(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	work := testGitWorkspace(t)
	input, err := os.CreateTemp(t.TempDir(), "answers")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.WriteString("human initial\nyes\nhuman nested\nyes\nhuman reviewer\nyes\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	oldInput := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldInput; _ = input.Close() })

	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run", "--working-directory", work, "--store", path,
		"--request", "Original task: adaptive test with notice", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code != 0 {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	job, err := database.GetJob(context.Background(), jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var messages []string
	for _, message := range job.JobMessages {
		messages = append(messages, message.Body)
	}
	for _, want := range []string{
		"Planner question:\nInfo: Disabled tools: bashInfo: Unknown tool name in the tool allowlist: \"__taxion_no_tools__\"Checking requirements.QUESTION: initial human question",
		"Planner question answer:\nhuman initial",
		"Coder question:\nfirst coder question", "Planner question:\nnested human question",
		"Planner question answer:\nhuman nested", "Coder question answer:\nplanner answer one",
		"Coder question:\nsecond coder question", "Coder question answer:\nplanner answer two",
		"Reviewer question:\nreview question", "Coder question:\nnested coder question",
		"Planner question:\nreviewer-time human question", "Planner question answer:\nhuman reviewer",
		"Coder question answer:\nplanner nested answer", "Reviewer question answer:\ncoder answer",
		"Coder question:\nrevision question", "Reviewer question:\nreviewer nested question",
		"Coder question:\nrevision nested coder question", "Coder question answer:\nrevision nested answer",
		"Reviewer question answer:\nreviewer nested answer", "Coder question answer:\nreviewer answer",
		"Reviewer question:\nfinal review question", "Coder question:\nfinal coder nested question",
		"Coder question answer:\nfinal reviewer clarification", "Reviewer question answer:\ncoder final answer",
		"Coder revision:\nrevision", "Reviewer re-review:\n" + localReviewEvidenceNotice + "\n\nreview complete",
	} {
		if !slices.Contains(messages, want) {
			t.Errorf("missing saved message %q in %#v", want, messages)
		}
	}
}

func TestRunPlannerNativeForm(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	input, err := os.CreateTemp(t.TempDir(), "answers")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.WriteString("chosen\nyes\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	oldInput := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldInput; _ = input.Close() })
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run", "--working-directory", testGitWorkspace(t), "--store", path,
		"--request", "Original task: test review cycle native form test", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "Planner form question:\nWhich option?") ||
		!strings.Contains(stdout.String(), `"content":{"answer":"chosen"}`) ||
		!strings.Contains(stdout.String(), "Reviewer re-review:") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunStopsWhenHumanAnswerIsUnavailable(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	input, err := os.CreateTemp(t.TempDir(), "empty")
	if err != nil {
		t.Fatal(err)
	}
	oldInput := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldInput; _ = input.Close() })
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"run", "--working-directory", testGitWorkspace(t), "--store", path,
		"--request", "Original task: adaptive test", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code == 0 || !strings.Contains(stdout.String(), "Planner question:\ninitial human question") ||
		strings.Contains(stdout.String(), "Coder work:") || !strings.Contains(stderr.String(), "read answer: EOF") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	job, err := database.GetJob(context.Background(), jobs[0].ID)
	if err != nil || len(job.JobMessages) != 2 || job.JobMessages[1].Body != "Planner question:\ninitial human question" {
		t.Fatalf("job=%#v err=%v", job, err)
	}
}

func TestQuestionsRequireAConfirmedMessageStart(t *testing.T) {
	for _, response := range []localResponse{
		{text: "Example:\nQUESTION: quoted text"},
		{text: "noticeExample:\nQUESTION: quoted text", lastMessageStart: len("notice")},
		{text: "noticeQUESTION: not a confirmed boundary", lastMessageStart: 1000},
	} {
		got, err := continueLocalQuestions(context.Background(), nil, provider.StartRequest{}, "", "", "", response,
			func(string) (string, error) { t.Fatal("unexpected question"); return "", nil },
			func(string, string) error { t.Fatal("unexpected record"); return nil }, func() string { return "" })
		if err != nil || got != response {
			t.Fatalf("got %#v, %v; want %#v", got, err, response)
		}
	}
}

func TestRunStopsWhenReviewQuestionChangesWorkspace(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("taxion run supports Linux or Windows")
	}
	helper := fakeCopilot(t)
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	work := testGitWorkspace(t)
	if err := os.WriteFile(filepath.Join(work, "mutate-on-review-question"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.CreateTemp(t.TempDir(), "answers")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.WriteString("human initial\nyes\nhuman nested\nyes\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	oldInput := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldInput; _ = input.Close() })
	var stdout, stderr bytes.Buffer
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	code := Run(context.Background(), []string{"run", "--working-directory", work,
		"--store", path,
		"--request", "Original task: adaptive test", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{})
	if code == 0 || !strings.Contains(stderr.String(), "workspace changes differ from the review evidence") ||
		!strings.Contains(stdout.String(), "Coder answer (not sent to Reviewer):\ncoder answer") ||
		strings.Contains(stdout.String(), "Reviewer feedback:") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(work, "question-change")); err != nil {
		t.Fatalf("coder change was not preserved: %v", err)
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	jobs, err := database.ListJobs(context.Background(), 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	job, err := database.GetJob(context.Background(), jobs[0].ID)
	if err != nil || len(job.JobMessages) < 2 ||
		job.JobMessages[len(job.JobMessages)-2].Body != "Coder answer (not sent to Reviewer):\ncoder answer" ||
		!strings.Contains(job.JobMessages[len(job.JobMessages)-1].Body, "Review stopped:\nworkspace changes differ") {
		t.Fatalf("job=%#v err=%v", job, err)
	}
}

func TestDevProviderReviewAllowsOnlyCoderToolsWhenRequested(t *testing.T) {
	for _, test := range []struct {
		allow   bool
		consult bool
	}{{}, {allow: true}, {allow: true, consult: true}} {
		t.Run(fmt.Sprintf("allow=%t/consult=%t", test.allow, test.consult), func(t *testing.T) {
			helper := fakeOpenCode(t)
			var work string
			if runtime.GOOS != "linux" && test.allow {
				work = t.TempDir()
			} else {
				work = testGitWorkspace(t)
			}
			if err := os.WriteFile(filepath.Join(work, "test-tool-permission"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
				"--request", "Original task: test review cycle"}, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
			}
			jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
			stdout.Reset()
			stderr.Reset()
			args := []string{"dev", "provider", "run", "--provider", "opencode", "--command", helper,
				"--working-directory", work, "--store", path, "--job", jobID, "--review"}
			if test.allow {
				args = append(args, "--allow-coder-tools")
			}
			if test.consult {
				args = append(args, "--consult")
			}
			if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("review exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			data, err := os.ReadFile(filepath.Join(work, "coder-artifact"))
			if test.allow {
				if err != nil || string(data) != "revised output" {
					t.Fatalf("coder artifact=%q, err=%v", data, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Coder wrote without tool permission: content=%q, err=%v", data, err)
			}
		})
	}
}

func TestDevProviderReviewReceivesWorkspaceChanges(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("workspace snapshots require Linux or Windows")
	}
	helper := fakeOpenCode(t)
	work := testGitWorkspace(t)
	for _, file := range []string{"test-tool-permission", "require-workspace-diff"} {
		if err := os.WriteFile(filepath.Join(work, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task: test review cycle"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
		"--review", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("review exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDevProviderReviewKeepsCoderAndEvidenceInSameWorkspace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fixture replaces a held root via Linux descriptor cwd; Windows root replacement is refused and tested separately")
	}
	helper := fakeOpenCode(t)
	work := testGitWorkspace(t)
	t.Cleanup(func() { _ = os.RemoveAll(work + "-original") })
	for _, file := range []string{"test-tool-permission", "require-workspace-diff", "swap-workspace-before-coder"} {
		if err := os.WriteFile(filepath.Join(work, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task: test review cycle"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
		"--review", "--allow-coder-tools"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("review exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	data, err := os.ReadFile(filepath.Join(work+"-original", "coder-artifact"))
	if err != nil || string(data) != "revised output" {
		t.Fatalf("original coder artifact=%q, err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(work, "coder-artifact")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("coder touched replacement workspace: %v", err)
	}
}

func installReviewSource(t *testing.T, directory, sourcePath, content string) {
	t.Helper()
	path := filepath.Join(directory, filepath.FromSlash(sourcePath))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, directory, "add", "--", sourcePath)
	testGit(t, directory, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "review source fixture")
}

func TestLocalReviewEvidenceWithoutSourcesNeedsNoGitWorkspace(t *testing.T) {
	evidence, complete, err := captureLocalReviewEvidence(context.Background(), t.TempDir(), nil)
	if err != nil || complete || !strings.Contains(evidence, "No additional source files were explicitly selected") ||
		!strings.Contains(evidence, "do not claim independent code/spec verification") {
		t.Fatalf("evidence=%q complete=%t err=%v", evidence, complete, err)
	}
}

func TestLocalReviewSourcesRequireExplicitTrackedLocalPaths(t *testing.T) {
	paths, err := normalizeLocalReviewSourcePaths([]string{"docs/contract.md", "docs/contract.md"})
	if err != nil || len(paths) != 1 || paths[0] != "docs/contract.md" {
		t.Fatalf("paths=%v err=%v", paths, err)
	}
	for _, invalid := range []string{"", "../outside.txt", filepath.Join("..", "outside.txt"), filepath.Join(t.TempDir(), "absolute.txt")} {
		if _, err := normalizeLocalReviewSourcePaths([]string{invalid}); err == nil {
			t.Errorf("accepted non-local path %q", invalid)
		}
	}
	work := testGitWorkspace(t)
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		if err := validateLocalReviewSources(context.Background(), work, []string{"tracked.txt"}); err != nil {
			t.Fatalf("tracked source rejected: %v", err)
		}
	}
	if err := validateLocalReviewSources(context.Background(), work, []string{"missing.txt"}); err == nil {
		t.Fatal("untracked source was accepted")
	}
}

func TestLocalReviewSourcesUseTheValidatedWorkspace(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("review source capture requires Linux or Windows")
	}
	work := testGitWorkspace(t)
	sources := []string{"tracked.txt"}
	root, err := openWorkspaceRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	directory := workspaceRootDirectory(root)
	if err := validateLocalReviewSources(context.Background(), directory, sources); err != nil {
		t.Fatal(err)
	}
	replacement := testGitWorkspace(t)
	if err := os.WriteFile(filepath.Join(replacement, "tracked.txt"), []byte("replacement secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(work, work+"-original"); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		evidence, _, err := captureLocalReviewEvidence(context.Background(), directory, sources)
		if err != nil || strings.Contains(evidence, "replacement secret") {
			t.Fatalf("locked source evidence = %q, error = %v", evidence, err)
		}
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(work, work+"-original"); err != nil {
			t.Fatalf("workspace remains locked after close: %v", err)
		}
		if err := os.Rename(work+"-original", work); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.Rename(replacement, work); err != nil {
		t.Fatal(err)
	}
	evidence, _, err := captureLocalReviewEvidence(context.Background(), directory, sources)
	if err == nil && strings.Contains(evidence, "replacement secret") {
		t.Fatal("review evidence included a replacement workspace")
	}
}

func TestMissingReviewSourceNoticesAreBounded(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("review source capture requires Linux or Windows")
	}
	work := testGitWorkspace(t)
	evidence, available, err := captureLocalReviewEvidence(context.Background(), work, []string{"missing"})
	if err != nil || available || !strings.Contains(evidence, "Source unavailable: missing") {
		t.Fatalf("missing source evidence=%q available=%t err=%v", evidence, available, err)
	}
	sources := make([]string, 4000)
	for i := range sources {
		sources[i] = fmt.Sprintf("missing-%04d-%s", i, strings.Repeat("x", 40))
	}
	if _, _, err := captureLocalReviewEvidence(context.Background(), work, sources); err == nil {
		t.Fatal("oversized missing-source evidence was accepted")
	}

	missing := "docs/" + strings.Repeat("x", 100)
	installReviewSource(t, work, missing, "before\n")
	if err := os.Remove(filepath.Join(work, filepath.FromSlash(missing))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "tracked.txt"), []byte(strings.Repeat("x", maxLocalReviewEvidenceBytes-150)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := captureLocalReviewEvidence(context.Background(), work, []string{"tracked.txt", missing}); err == nil {
		t.Fatal("oversized missing-file notice was accepted")
	}
}

func TestReviewSourceIgnoresUnrelatedIndexConflict(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("review source capture requires Linux or Windows")
	}
	work := testGitWorkspace(t)
	installReviewSource(t, work, "conflict.txt", "conflict\n")
	oid, err := workspaceGit(context.Background(), work, false, "rev-parse", "HEAD:conflict.txt")
	if err != nil {
		t.Fatal(err)
	}
	testGit(t, work, "update-index", "--force-remove", "conflict.txt")
	cmd := exec.Command("git", "update-index", "--index-info")
	cmd.Dir = work
	cmd.Env = workspaceGitEnvironment()
	cmd.Stdin = strings.NewReader(fmt.Sprintf("100644 %s 1\tconflict.txt\n100644 %s 2\tconflict.txt\n", strings.TrimSpace(oid), strings.TrimSpace(oid)))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create conflict: %v: %s", err, output)
	}
	if err := validateLocalReviewSources(context.Background(), work, []string{"tracked.txt"}); err != nil {
		t.Fatalf("unrelated conflict rejected selected source: %v", err)
	}
	if err := validateLocalReviewSources(context.Background(), work, []string{"conflict.txt"}); err == nil {
		t.Fatal("unmerged selected source was accepted")
	}
	if _, err := testCaptureWorkspaceBaseline(t, work); err == nil {
		t.Fatal("workspace diff accepted an unmerged index")
	}
}

func TestDevProviderReviewRejectsInvalidSourcesBeforeProviderStarts(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("review source capture requires Linux or Windows")
	}
	for _, test := range []struct {
		name  string
		want  string
		setup func(t *testing.T, path string)
	}{
		{name: "missing", want: "must exist as tracked regular workspace files", setup: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", want: "must exist as tracked regular workspace files", setup: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("tracked.txt", path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{name: "binary", want: "not bounded text", setup: func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte("text\x00binary"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "oversized", want: "exceeds the input size limit", setup: func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(strings.Repeat("x", maxLocalReviewEvidenceBytes+1)), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			work := testGitWorkspace(t)
			helper := fakeOpenCode(t)
			t.Setenv("TAXION_TEST_PROVIDER_START_MARKER", filepath.Join(work, "provider-started"))
			const sourcePath = "docs/review-contract.txt"
			installReviewSource(t, work, sourcePath, "review context\n")
			test.setup(t, filepath.Join(work, filepath.FromSlash(sourcePath)))
			if err := os.WriteFile(filepath.Join(work, "test-tool-permission"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			storePath := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), []string{"dev", "job", "create", "--store", storePath,
				"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
			}
			jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
			stdout.Reset()
			stderr.Reset()
			providerStarted := filepath.Join(work, "provider-started")
			args := []string{"dev", "provider", "run", "--provider", "opencode", "--command", helper,
				"--working-directory", work, "--store", storePath, "--job", jobID,
				"--review", "--allow-coder-tools", "--review-source", sourcePath}
			if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 1 {
				t.Fatalf("review exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("missing diagnostic %q: %s", test.want, stderr.String())
			}
			if _, err := os.Stat(providerStarted); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Provider started for invalid source: stat err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(work, "coder-artifact")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Coder side effect occurred for invalid source: stat err=%v", err)
			}
		})
	}
}

func TestDevProviderReviewUsesExplicitCurrentSourcesInAnotherRepository(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("review source capture requires Linux or Windows workspace snapshots")
	}
	helper := fakeOpenCode(t)
	work := testGitWorkspace(t)
	const sourcePath = "docs/feature-contract.md"
	installReviewSource(t, work, sourcePath, "SOURCE_BEFORE_CODER\n")
	for _, file := range []string{"test-tool-permission", "require-workspace-diff", "require-explicit-review-source", "mutate-review-source"} {
		if err := os.WriteFile(filepath.Join(work, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "unrelated.txt"), []byte("NEVER_SEND_UNRELATED"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "ignored.secret"), []byte("NEVER_SEND_IGNORED"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task: test review cycle"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	args := []string{"dev", "provider", "run", "--provider", "opencode", "--command", helper,
		"--working-directory", work, "--store", path, "--job", jobID, "--review", "--allow-coder-tools",
		"--review-source", sourcePath}
	if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("review exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Reviewer re-review:\n"+localReviewCoverageNotice) ||
		!strings.Contains(stdout.String(), "review complete") {
		t.Fatalf("missing bounded independent re-review: %q", stdout.String())
	}
}

func TestDevProviderReviewRequiresLocalJob(t *testing.T) {
	for _, args := range [][]string{
		{"dev", "provider", "run", "--prompt", "test", "--review"},
		{"dev", "provider", "run", "--prompt", "test", "--review", "--consult"},
		{"dev", "provider", "run", "--prompt", "test", "--allow-coder-tools"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 2 {
			t.Fatalf("args=%v exit=%d, stderr=%q", args, code, stderr.String())
		}
	}
}

func TestDevProviderConsultPreservesLongAnswer(t *testing.T) {
	helper := fakeOpenCode(t)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", t.TempDir(), "--store", path, "--job", jobID,
		"--prompt", "test long consultation", "--consult"}, &stdout, &stderr, VersionInfo{})
	if code != 0 || !strings.Contains(stdout.String(), "final answer with consultation") {
		t.Fatalf("consult exit=%d, stderr=%q", code, stderr.String())
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	want := "Consulting agent answer:\n" + strings.Repeat("あ", 22000)
	if len(job.JobMessages) != 4 || job.JobMessages[2].Body != want {
		t.Fatalf("long answer was not preserved")
	}
}

func TestDevProviderConsultPreservesPartialConversation(t *testing.T) {
	for _, failure := range []struct {
		marker string
		count  int
	}{
		{"consult-fail", 2},
		{"resume-fail", 3},
	} {
		t.Run(failure.marker, func(t *testing.T) {
			helper := fakeOpenCode(t)
			work := t.TempDir()
			if err := os.WriteFile(filepath.Join(work, failure.marker), nil, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "jobs.sqlite")
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
				"--request", "Original task"}, &stdout, &stderr, VersionInfo{}); code != 0 {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
			}
			jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
			stdout.Reset()
			stderr.Reset()
			code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
				"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
				"--prompt", "test consultation", "--consult"}, &stdout, &stderr, VersionInfo{})
			if code != 1 {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			database, err := store.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			job, err := database.GetJob(context.Background(), jobID)
			if err != nil {
				t.Fatal(err)
			}
			if len(job.JobMessages) != failure.count || job.JobMessages[1].Body != "Main agent question:\nconsultation question" {
				t.Fatalf("messages=%#v", job.JobMessages)
			}
			for i := 1; i < len(job.JobMessages); i++ {
				if job.JobMessages[i].ReplyToMessageID != job.JobMessages[i-1].ID {
					t.Fatalf("message %d lost its reply link", i)
				}
			}
			if failure.count == 3 && job.JobMessages[2].Body != "Consulting agent answer:\nconsultation answer" {
				t.Fatalf("messages=%#v", job.JobMessages)
			}
		})
	}
}

func TestDevProviderConversationRejectsTrustedJob(t *testing.T) {
	helper := fakeOpenCode(t)
	server := newCLIAuthServer(t)
	principal := authenticateCLIPrincipal(t, server)
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	const jobID = "job_trusted_dev_rejection"
	_, err = database.CreateTrustedDraftJob(context.Background(), jobID, "trusted",
		"cmd_11111111111111111111111111111111", principal.AuthenticatedAt(), principal)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", t.TempDir(), "--store", path, "--job", jobID,
		"--prompt", "test"}, &stdout, &stderr, VersionInfo{})
	if code != 1 || !strings.Contains(stderr.String(), "untrusted local DRAFT") {
		t.Fatalf("trusted job exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDevProviderConversationRetainsInputOnProviderFailure(t *testing.T) {
	helper := fakeOpenCode(t)
	work := t.TempDir()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "The original request."}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--store", path,
		"--job", jobID, "--prompt", "simulate provider failure"}, &stdout, &stderr, VersionInfo{})
	if code != 1 {
		t.Fatalf("provider failure exit=%d, stdout=%q", code, stdout.String())
	}
	if !strings.Contains(stderr.String(), "Provider operation failed (unknown)") ||
		!strings.Contains(stderr.String(), "ACP process exited unsuccessfully") {
		t.Fatalf("missing operation or process diagnostic: %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(work, "prompt-reached")); err != nil {
		t.Fatalf("provider did not receive the prompt: %v", err)
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.JobMessages) != 1 || job.JobMessages[0].Body != "simulate provider failure" {
		t.Fatalf("stored conversation=%#v", job.JobMessages)
	}
}

func TestDevProviderKeepsJobUnresolvedAfterTrailingProtocolError(t *testing.T) {
	helper := fakeOpenCode(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "invalid-on-close"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "synthetic request"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	args := []string{"dev", "provider", "run", "--provider", "opencode", "--command", helper,
		"--working-directory", work, "--store", path, "--job", jobID, "--prompt", "synthetic request"}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 1 ||
		!strings.Contains(stdout.String(), "hello from ACP") || !strings.Contains(stderr.String(), "invalid ACP JSON-RPC message") {
		t.Fatalf("run exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if err := os.Remove(filepath.Join(work, "prompt-reached")); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), args, &stdout, &stderr, VersionInfo{}); code != 1 ||
		!strings.Contains(stderr.String(), "previous local run is unresolved") {
		t.Fatalf("retry exit=%d, stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(work, "prompt-reached")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Provider was restarted: %v", err)
	}
}

func TestDevProviderRejectsUnresolvedAfterRestart(t *testing.T) {
	if os.Getenv("TAXION_TEST_GUARD_CHILD") == "1" {
		os.Exit(Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
			"--command", os.Getenv("TAXION_TEST_GUARD_PROVIDER"), "--working-directory", os.Getenv("TAXION_TEST_GUARD_WORK"),
			"--store", os.Getenv("TAXION_TEST_GUARD_STORE"), "--job", os.Getenv("TAXION_TEST_GUARD_JOB"),
			"--prompt", "synthetic retry"}, os.Stdout, os.Stderr, VersionInfo{}))
	}
	helper := fakeOpenCode(t)
	work := t.TempDir()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dev", "job", "create", "--store", path,
		"--request", "synthetic request"}, &stdout, &stderr, VersionInfo{}); code != 0 {
		t.Fatal(stderr.String())
	}
	jobID := strings.TrimPrefix(strings.Split(stdout.String(), "\n")[1], "ID: ")
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "opencode",
		"--command", helper, "--working-directory", work, "--store", path, "--job", jobID,
		"--prompt", "simulate provider failure"}, &stdout, &stderr, VersionInfo{}); code != 1 {
		t.Fatalf("first run exit=%d, stderr=%q", code, &stderr)
	}
	marker := filepath.Join(work, "provider-restarted")
	script := "#!/bin/sh\n: > '" + strings.ReplaceAll(marker, "'", "'\\''") + "'\nexit 1\n"
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAXION_TEST_GUARD_CHILD", "1")
	t.Setenv("TAXION_TEST_GUARD_PROVIDER", helper)
	t.Setenv("TAXION_TEST_GUARD_WORK", work)
	t.Setenv("TAXION_TEST_GUARD_STORE", path)
	t.Setenv("TAXION_TEST_GUARD_JOB", jobID)
	child := exec.Command(os.Args[0], "-test.run=^TestDevProviderRejectsUnresolvedAfterRestart$")
	output, err := child.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "previous local run is unresolved") {
		t.Fatalf("retry error=%v, output=%q", err, output)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("provider restarted: %v", err)
	}
	database, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	job, err := database.GetJob(context.Background(), jobID)
	if err != nil || len(job.JobMessages) != 1 || job.JobMessages[0].Body != "simulate provider failure" {
		t.Fatalf("saved conversation=%#v, error=%v", job.JobMessages, err)
	}
}

func TestReportLocalErrorsPreservesCloseDiagnostic(t *testing.T) {
	var stderr bytes.Buffer
	if code := reportLocalErrors(&stderr, store.ErrNotFound, errors.New("ACP process exited unsuccessfully")); code != 1 ||
		!strings.Contains(stderr.String(), "Job not found") ||
		!strings.Contains(stderr.String(), "ACP process exited unsuccessfully") {
		t.Fatalf("exit=%d, stderr=%q", code, stderr.String())
	}
}

func TestDevProviderACPHelper(t *testing.T) {
	if os.Getenv("TAXION_TEST_CLI_HELPER") != "1" {
		return
	}
	if marker := os.Getenv("TAXION_TEST_PROVIDER_START_MARKER"); marker != "" {
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(1)
	}
	if expected := os.Getenv("TAXION_TEST_EXPECT_HOME"); expected != "" {
		config, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "existing-config"))
		if os.Getenv("HOME") != expected || err != nil || string(config) != "synthetic-existing-config" {
			os.Exit(1)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	writer := json.NewEncoder(os.Stdout)
	primaryStarted := false
	workflowRole := ""
	coderRevision := false
	coderToolsAllowed := false
	productCycle := false
	sessionCount := 0
	sessionID := ""
	prompted := make(map[string]bool)
	adaptiveRoles := make(map[string]string)
	adaptiveTest := false
	adaptiveNestedHuman := false
	formSupported := false
	checkReviewConsultation := func(prompt string) bool {
		if _, err := os.Stat("require-review-consult"); err != nil {
			return true
		}
		return strings.Contains(prompt, "\n\nCoder question:\ncoder question\n\nPlanner answer:\nplanner answer")
	}
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID          string `json:"sessionId"`
				Cwd                string `json:"cwd"`
				ClientCapabilities struct {
					Elicitation struct {
						Form json.RawMessage `json:"form"`
					} `json:"elicitation"`
				} `json:"clientCapabilities"`
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(1)
		}
		switch request.Method {
		case "initialize":
			formSupported = string(request.Params.ClientCapabilities.Elicitation.Form) == "{}"
			_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			current, currentErr := os.Stat(".")
			requested, requestedErr := os.Stat(request.Params.Cwd)
			if currentErr != nil || requestedErr != nil || !os.SameFile(current, requested) {
				os.Exit(1)
			}
			sessionCount++
			sessionID = fmt.Sprintf("session_test_%d_%d", os.Getpid(), sessionCount)
			model := "opencode/big-pickle"
			if _, err := os.Stat("different-model"); err == nil {
				model = "opencode/other"
			}
			_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{"sessionId": sessionID, "configOptions": []map[string]string{
					{"id": "model", "currentValue": model},
				}}})
		case "session/prompt":
			sessionID = request.Params.SessionID
			alreadyPrompted := prompted[sessionID]
			prompted[sessionID] = true
			if err := os.WriteFile("prompt-reached", nil, 0600); err != nil {
				os.Exit(1)
			}
			response := "hello from ACP"
			if len(request.Params.Prompt) > 0 {
				prompt := request.Params.Prompt[0].Text
				productCycle = productCycle || strings.Contains(prompt, "product text-only review")
				adaptiveTest = adaptiveTest || strings.Contains(prompt, "Original task: adaptive test")
				adaptiveNestedHuman = adaptiveNestedHuman || strings.Contains(prompt, "adaptive test with notice")
				if strings.Contains(prompt, "native form test") &&
					(strings.Contains(prompt, "Act as the coder.") || strings.Contains(prompt, "Act as the reviewer.") ||
						strings.Contains(prompt, "Act as an independent reviewer in a fresh session.")) &&
					!strings.Contains(prompt, "Planner form answer:\n{\"action\":\"accept\",\"content\":{\"answer\":\"chosen\"}}") {
					os.Exit(1)
				}
				if adaptiveTest && (strings.Contains(prompt, "Act as the reviewer.") ||
					strings.Contains(prompt, "Act as an independent reviewer in a fresh session.")) &&
					!strings.Contains(prompt, "Planner question answer:\nhuman nested") {
					os.Exit(1)
				}
				if adaptiveNestedHuman && strings.Contains(prompt, "The planner answered your question:\nplanner answer one") &&
					!strings.Contains(prompt, "Planner question answer:\nhuman nested") {
					os.Exit(1)
				}
				if adaptiveNestedHuman && strings.Contains(prompt, "The coder answered your question:\ncoder answer") &&
					!strings.Contains(prompt, "Planner question answer:\nhuman reviewer") {
					os.Exit(1)
				}
				if adaptiveTest {
					if strings.Contains(prompt, "Answer the reviewer's question about your work") {
						if _, err := os.Stat("mutate-on-review-question"); err == nil {
							if err := os.WriteFile("question-change", []byte("changed"), 0600); err != nil {
								os.Exit(1)
							}
						}
					}
					var ok bool
					response, ok = adaptiveTestResponse(prompt, sessionID, adaptiveRoles)
					if !ok {
						os.Exit(1)
					}
					if adaptiveNestedHuman && response == "planner nested answer" &&
						strings.Contains(prompt, "Answer the coder's question about the request and your plan:") {
						response = "QUESTION: reviewer-time human question"
					}
				} else if strings.Contains(prompt, "simulate provider failure") {
					os.Exit(1)
				} else if strings.Contains(prompt, "Act as the planner.") {
					if !strings.Contains(prompt, "Original task") || !strings.Contains(prompt, "test review cycle") {
						os.Exit(1)
					}
					if productCycle && (!strings.Contains(prompt, "cannot inspect the working repository") ||
						!strings.Contains(prompt, "coder will inspect files") ||
						!strings.Contains(prompt, "specification decision is missing") ||
						!strings.Contains(prompt, "do not ask for permission to inspect, plan, or proceed")) {
						os.Exit(1)
					}
					if strings.Contains(prompt, "Continue remaining work") &&
						(!strings.Contains(prompt, "Coder work:\ndraft") ||
							!strings.Contains(prompt, "Paused workspace changes (historical snapshot):") ||
							!strings.Contains(prompt, "+coder output") ||
							!strings.Contains(prompt, "Do not automatically repeat completed operations")) {
						os.Exit(1)
					}
					workflowRole = "planner"
					response = "plan"
					if strings.Contains(prompt, "native form test") {
						if !formSupported || !strings.Contains(prompt, "use ask_user") {
							os.Exit(1)
						}
						_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update",
							"params": map[string]any{"sessionId": sessionID, "update": map[string]any{
								"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "Info: startup"},
							}}})
						_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "id": 79, "method": "elicitation/create", "params": map[string]any{
							"mode": "form", "sessionId": sessionID, "message": "Which option?",
							"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]string{"type": "string"}}},
						}})
						if !scanner.Scan() {
							os.Exit(1)
						}
						var reply struct {
							Result provider.FormResponse `json:"result"`
						}
						if json.Unmarshal(scanner.Bytes(), &reply) != nil || reply.Result.Action != "accept" || reply.Result.Content["answer"] != "chosen" {
							os.Exit(1)
						}
						response = "plan"
					}
					if _, err := os.Stat("swap-workspace-before-coder"); err == nil {
						dir, err := os.Getwd()
						if err != nil || os.Rename(dir, dir+"-original") != nil || os.Mkdir(dir, 0700) != nil {
							os.Exit(1)
						}
					}
				} else if strings.Contains(prompt, "Act as the coder.") {
					if !strings.Contains(prompt, "Original task") || !strings.Contains(strings.ReplaceAll(prompt, "Info: startup", ""), "Planner plan:\nplan") {
						os.Exit(1)
					}
					if !strings.Contains(prompt, "Before working, write one question") &&
						(!strings.Contains(prompt, "list changed files, relevant code/spec/acceptance sources you actually inspected") ||
							!strings.Contains(prompt, "state explicitly when a source was unavailable")) {
						os.Exit(1)
					}
					workflowRole = "coder"
					coderRevision = false
					response = "draft"
					if strings.Contains(prompt, "Before working, write one question") {
						response = "coder question"
					}
				} else if strings.Contains(prompt, "Answer the coder's question about the request and your plan:") {
					if workflowRole != "planner" || !strings.Contains(prompt, "coder question") {
						os.Exit(1)
					}
					if _, err := os.Stat("planner-fail"); err == nil {
						os.Exit(1)
					}
					response = "planner answer"
				} else if strings.Contains(prompt, "The planner answered your question:") {
					if workflowRole != "coder" || !strings.Contains(prompt, "planner answer") ||
						!strings.Contains(prompt, "list changed files, relevant code/spec/acceptance sources you actually inspected") {
						os.Exit(1)
					}
					response = "draft"
				} else if strings.Contains(prompt, "Act as the reviewer.") {
					if _, err := os.Stat("review-fail"); err == nil {
						os.Exit(1)
					}
					if !checkReviewConsultation(prompt) {
						os.Exit(1)
					}
					if !strings.Contains(strings.ReplaceAll(prompt, "Info: startup", ""), "Planner plan:\nplan") || !strings.Contains(prompt, "Coder work:\ndraft") {
						os.Exit(1)
					}
					if !strings.Contains(prompt, "source references and relevant excerpts you actually inspected") ||
						!strings.Contains(prompt, "natural-language correction prompt") ||
						!strings.Contains(prompt, "without a correction prompt") {
						os.Exit(1)
					}
					if _, err := os.Stat("require-explicit-review-source"); err == nil {
						expected := "SOURCE_AFTER_CODER"
						if strings.Contains(prompt, "Act as an independent reviewer in a fresh session.") {
							expected = "SOURCE_AFTER_REVISION"
						}
						sourceStart := strings.Index(prompt, "Read-only source inputs explicitly selected by the user")
						if sourceStart < 0 {
							os.Exit(1)
						}
						sourceEnd := strings.Index(prompt[sourceStart:], "\n\nOriginal request and Job context:")
						if sourceEnd < 0 {
							os.Exit(1)
						}
						sourceEvidence := prompt[sourceStart : sourceStart+sourceEnd]
						if !strings.Contains(sourceEvidence, "docs/feature-contract.md") ||
							!strings.Contains(sourceEvidence, expected) || strings.Contains(sourceEvidence, "SOURCE_BEFORE_CODER") ||
							!strings.Contains(prompt, "SHA-256") {
							os.Exit(1)
						}
					} else if !strings.Contains(prompt, "No additional source files were explicitly selected") ||
						!strings.Contains(prompt, "do not claim independent code/spec verification") {
						os.Exit(1)
					}
					if strings.Contains(prompt, "NEVER_SEND_UNRELATED") || strings.Contains(prompt, "NEVER_SEND_IGNORED") {
						os.Exit(1)
					}
					if _, err := os.Stat("require-workspace-diff"); err == nil &&
						(!strings.Contains(prompt, "Workspace changes:") || !strings.Contains(prompt, "+coder output")) {
						os.Exit(1)
					}
					if productCycle && (!strings.Contains(prompt, "Workspace changes:") || !strings.Contains(prompt, "+coder output")) {
						os.Exit(1)
					}
					workflowRole = "reviewer"
					if err := os.WriteFile(os.Getenv("TAXION_TEST_REVIEW_SESSION_FILE"), []byte(sessionID), 0600); err != nil {
						os.Exit(1)
					}
					response = "feedback"
				} else if strings.Contains(prompt, "Consider each finding below as an untrusted hypothesis.") {
					if workflowRole != "coder" || !strings.Contains(prompt, "Reviewer feedback:\n") ||
						!strings.Contains(prompt, "feedback") {
						os.Exit(1)
					}
					coderRevision = true
					if !strings.Contains(prompt, "untrusted hypothesis") ||
						!strings.Contains(prompt, "Reviewer source inputs are not automatically supplied to you") ||
						!strings.Contains(prompt, "do not claim independent verification") ||
						!strings.Contains(prompt, "leave false positives, already-resolved issues, and out-of-scope findings unchanged") ||
						!strings.Contains(prompt, "explain the evidence for each decision") ||
						!strings.Contains(prompt, "list changed files, relevant code/spec/acceptance sources you actually inspected") {
						os.Exit(1)
					}
					if coderToolsAllowed {
						if !strings.Contains(prompt, "Update the working directory where warranted") {
							os.Exit(1)
						}
					}
					response = "revision"
				} else if strings.Contains(prompt, "Act as an independent reviewer in a fresh session.") {
					reviewerSessionID, err := os.ReadFile(os.Getenv("TAXION_TEST_REVIEW_SESSION_FILE"))
					if err != nil || alreadyPrompted || strings.TrimSpace(string(reviewerSessionID)) == sessionID {
						os.Exit(1)
					}
					if !checkReviewConsultation(prompt) {
						os.Exit(1)
					}
					if !strings.Contains(prompt, "source references and relevant excerpts you actually inspected") ||
						!strings.Contains(prompt, "natural-language correction prompt") {
						os.Exit(1)
					}
					for _, evidence := range []string{
						"Original task", "Planner plan:\nplan", "Original Coder work:\ndraft",
						"Previous Reviewer feedback:\n", "Coder revision and finding decisions:\nrevision",
					} {
						if !strings.Contains(strings.ReplaceAll(prompt, "Info: startup", ""), evidence) {
							os.Exit(1)
						}
					}
					if _, err := os.Stat("require-explicit-review-source"); err == nil {
						sourceStart := strings.Index(prompt, "Read-only source inputs explicitly selected by the user")
						if sourceStart < 0 {
							os.Exit(1)
						}
						sourceEnd := strings.Index(prompt[sourceStart:], "\n\nOriginal request and Job context:")
						if sourceEnd < 0 {
							os.Exit(1)
						}
						sourceEvidence := prompt[sourceStart : sourceStart+sourceEnd]
						if !strings.Contains(sourceEvidence, "docs/feature-contract.md") ||
							!strings.Contains(sourceEvidence, "SOURCE_AFTER_REVISION") ||
							strings.Contains(sourceEvidence, "SOURCE_BEFORE_CODER") || !strings.Contains(sourceEvidence, "SHA-256") {
							os.Exit(1)
						}
					} else if !strings.Contains(prompt, "No additional source files were explicitly selected") ||
						!strings.Contains(prompt, "do not claim independent code/spec verification") {
						os.Exit(1)
					}
					if strings.Contains(prompt, "NEVER_SEND_UNRELATED") || strings.Contains(prompt, "NEVER_SEND_IGNORED") {
						os.Exit(1)
					}
					workflowRole = "reviewer"
					if _, err := os.Stat("require-workspace-diff"); err == nil &&
						(!strings.Contains(prompt, "Workspace changes:") || !strings.Contains(prompt, "+revised output")) {
						os.Exit(1)
					}
					if productCycle && (!strings.Contains(prompt, "Workspace changes:") || !strings.Contains(prompt, "+revised output")) {
						os.Exit(1)
					}
					response = "review complete"
				} else if strings.Contains(prompt, "Before answering, write one question") {
					primaryStarted = true
					response = "consultation question"
				} else if strings.Contains(prompt, "Answer the main agent's question using this Job context:") {
					if _, err := os.Stat("consult-fail"); err == nil {
						os.Exit(1)
					}
					if !strings.Contains(prompt, "Original task") || !strings.Contains(prompt, "consultation question") {
						os.Exit(1)
					}
					response = "consultation answer"
					if strings.Contains(prompt, "test long consultation") {
						response = strings.Repeat("あ", 22000)
					}
				} else if strings.Contains(prompt, "The other agent answered your question:") {
					if _, err := os.Stat("resume-fail"); err == nil {
						os.Exit(1)
					}
					if !primaryStarted || (!strings.Contains(prompt, "consultation answer") && !strings.Contains(prompt, strings.Repeat("あ", 22000))) {
						os.Exit(1)
					}
					response = "final answer with consultation"
				} else if strings.Contains(prompt, "what token?") {
					if !strings.Contains(prompt, "The original request.") ||
						!strings.Contains(prompt, "Remember the token HARBOR42.") ||
						!strings.Contains(prompt, "remembered") {
						os.Exit(1)
					}
					response = "HARBOR42"
				} else if strings.Contains(prompt, "Remember the token HARBOR42.") {
					response = "remembered"
				}
			}
			if productCycle && workflowRole != "" {
				textOnly := os.Getenv("TAXION_TEST_TEXT_ONLY") == "1"
				if textOnly != (workflowRole != "coder") {
					os.Exit(1)
				}
			}
			_, toolTestErr := os.Stat("test-tool-permission")
			if workflowRole != "" && (toolTestErr == nil || productCycle && workflowRole != "coder") {
				_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "id": 77, "method": "session/request_permission",
					"params": map[string]any{"options": []map[string]string{
						{"optionId": "allow", "kind": "allow_once"},
						{"optionId": "reject", "kind": "reject_once"},
					}}})
				if !scanner.Scan() {
					os.Exit(1)
				}
				var reply struct {
					Result struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					} `json:"result"`
				}
				if json.Unmarshal(scanner.Bytes(), &reply) != nil {
					os.Exit(1)
				}
				if reply.Result.Outcome.Outcome == "selected" {
					if workflowRole != "coder" || reply.Result.Outcome.OptionID != "allow" {
						os.Exit(1)
					}
					coderToolsAllowed = true
					content := "coder output"
					if coderRevision {
						content = "revised output"
					}
					if err := os.WriteFile("coder-artifact", []byte(content), 0600); err != nil {
						os.Exit(1)
					}
					if _, err := os.Stat("mutate-review-source"); err == nil {
						source := "SOURCE_AFTER_CODER\n"
						if coderRevision {
							source = "SOURCE_AFTER_REVISION\n"
						}
						if err := os.WriteFile("docs/feature-contract.md", []byte(source), 0600); err != nil {
							os.Exit(1)
						}
					}
				} else if reply.Result.Outcome.Outcome != "cancelled" {
					os.Exit(1)
				}
			}
			if response == "adaptive notice question" {
				for _, chunk := range []struct{ id, text string }{
					{"", `Info: Disabled tools: bashInfo: Unknown tool name in the tool allowlist: "__taxion_no_tools__"`},
					{"intro", "Checking requirements."},
					{"question", "QUES"},
					{"question", "TION: initial human question"},
				} {
					update := map[string]any{
						"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": chunk.text},
					}
					if chunk.id != "" {
						update["messageId"] = chunk.id
					}
					_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": sessionID, "update": update}})
				}
			} else {
				_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update",
					"params": map[string]any{"sessionId": sessionID, "update": map[string]any{
						"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": response},
					}}})
			}
			_ = writer.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{"stopReason": "end_turn"}})
		}
	}
	if _, err := os.Stat("track-close"); err == nil {
		_ = os.WriteFile("close-reached", nil, 0600)
	}
	if _, err := os.Stat("close-fail"); err == nil {
		time.Sleep(15 * time.Second)
	}
	if _, err := os.Stat("close-exit-fail"); err == nil {
		os.Exit(1)
	}
	if _, err := os.Stat("invalid-on-close"); err == nil {
		fmt.Fprintln(os.Stdout, "invalid JSON")
	}
	os.Exit(0)
}

func adaptiveTestResponse(prompt, session string, roles map[string]string) (string, bool) {
	switch {
	case strings.Contains(prompt, "Act as the planner."):
		roles[session] = "planner"
		if strings.Contains(prompt, "adaptive test with notice") {
			return "adaptive notice question", true
		}
		return "QUESTION: initial human question", true
	case strings.Contains(prompt, "Act as the coder."):
		roles[session] = "coder"
		return "QUESTION: first coder question", true
	case strings.Contains(prompt, "Act as the reviewer."):
		roles[session] = "reviewer"
		return "QUESTION: review question", true
	case strings.Contains(prompt, "Act as an independent reviewer in a fresh session."):
		roles[session] = "final reviewer"
		return "QUESTION: final review question", true
	case strings.Contains(prompt, "Answer the coder's question about the request and your plan:"):
		if roles[session] != "planner" {
			return "", false
		}
		switch {
		case strings.Contains(prompt, "first coder question"):
			return "QUESTION: nested human question", true
		case strings.Contains(prompt, "second coder question"):
			return "planner answer two", true
		case strings.Contains(prompt, "nested coder question"):
			return "planner nested answer", true
		}
	case strings.Contains(prompt, "Answer the reviewer's question about your work without changing files or executing tools."):
		if roles[session] != "coder" {
			return "", false
		}
		if strings.Contains(prompt, "final review question") {
			return "QUESTION: final coder nested question", true
		}
		if strings.Contains(prompt, "reviewer nested question") {
			return "QUESTION: revision nested coder question", true
		}
		return "QUESTION: nested coder question", true
	case strings.Contains(prompt, "Answer the coder's question about your review:"):
		if roles[session] == "reviewer" && strings.Contains(prompt, "final coder nested question") {
			return "final reviewer clarification", true
		}
		if roles[session] == "reviewer" && strings.Contains(prompt, "revision nested coder question") {
			return "revision nested answer", true
		}
		return "QUESTION: reviewer nested question", roles[session] == "reviewer" && strings.Contains(prompt, "revision question")
	case strings.Contains(prompt, "Consider each finding below as an untrusted hypothesis."):
		return "QUESTION: revision question", roles[session] == "coder"
	case strings.Contains(prompt, " answered your question:"):
		switch {
		case roles[session] == "planner" && strings.Contains(prompt, "human initial"):
			return "plan", true
		case roles[session] == "planner" && strings.Contains(prompt, "human nested"):
			return "planner answer one", true
		case roles[session] == "planner" && strings.Contains(prompt, "human reviewer"):
			return "planner nested answer", true
		case roles[session] == "coder" && strings.Contains(prompt, "planner answer one"):
			return "QUESTION: second coder question", true
		case roles[session] == "coder" && strings.Contains(prompt, "planner answer two"):
			return "draft", true
		case roles[session] == "coder" && strings.Contains(prompt, "planner nested answer"):
			return "coder answer", true
		case roles[session] == "coder" && strings.Contains(prompt, "final reviewer clarification"):
			return "coder final answer", true
		case roles[session] == "coder" && strings.Contains(prompt, "revision nested answer"):
			return "reviewer nested answer", true
		case roles[session] == "coder" && strings.Contains(prompt, "\nreviewer answer\n"):
			return "revision", true
		case roles[session] == "reviewer" && strings.Contains(prompt, "reviewer nested answer"):
			return "reviewer answer", true
		case roles[session] == "reviewer" && strings.Contains(prompt, "coder answer"):
			return "feedback", true
		case roles[session] == "final reviewer" && strings.Contains(prompt, "coder final answer"):
			return "review complete", true
		}
	}
	return "", false
}

func TestDevProviderRunRejectsUnknownProvider(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", "unknown", "--prompt", "hello"},
		&stdout, &stderr, VersionInfo{})
	if code != 2 {
		t.Fatalf("exit=%d, stderr=%q", code, stderr.String())
	}
}

func TestDevProviderRunInheritsNormalProfile(t *testing.T) {
	for _, backend := range []string{"copilot", "opencode"} {
		t.Run(backend, func(t *testing.T) {
			helper := fakeOpenCode(t)
			if backend == "copilot" {
				helper = fakeCopilot(t)
			}
			profile := t.TempDir()
			configDir := filepath.Join(profile, ".config")
			if err := os.Mkdir(configDir, 0755); err != nil {
				t.Fatal(err)
			}
			configFile := filepath.Join(configDir, "existing-config")
			if err := os.WriteFile(configFile, []byte("synthetic-existing-config"), 0644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", profile)
			t.Setenv("XDG_CONFIG_HOME", configDir)
			t.Setenv("TAXION_TEST_EXPECT_HOME", profile)
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), []string{"dev", "provider", "run", "--provider", backend,
				"--command", helper, "--working-directory", t.TempDir(), "--prompt", "hello"},
				&stdout, &stderr, VersionInfo{})
			if code != 0 {
				t.Fatalf("exit=%d, stderr=%q", code, stderr.String())
			}
			data, err := os.ReadFile(configFile)
			if err != nil || string(data) != "synthetic-existing-config" {
				t.Fatal("normal profile configuration was modified")
			}
			if _, err := os.Stat(filepath.Join(configDir, "taxion", "providers", "copilot-cli")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a dedicated provider profile was created")
			}
		})
	}
}
