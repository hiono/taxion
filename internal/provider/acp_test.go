package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func acpHelperSetting(name string) string {
	for _, part := range strings.Split(os.Getenv("TAXION_ACP_HELPER"), ";") {
		key, value, found := strings.Cut(part, "=")
		if found && key == name {
			return value
		}
	}
	return ""
}

func TestACPHelperProcess(t *testing.T) {
	if os.Getenv("TAXION_ACP_HELPER") == "" {
		return
	}
	if os.Getenv("TAXION_ACP_HOLD_STDOUT") == "1" {
		time.Sleep(2 * time.Second)
		os.Exit(0)
	}
	if acpHelperSetting("windows-home") == "1" {
		home := os.Getenv("HOME")
		if home == "" || os.Getenv("USERPROFILE") != home ||
			os.Getenv("APPDATA") != filepath.Join(home, ".config") ||
			os.Getenv("LOCALAPPDATA") != filepath.Join(home, ".local", "share") ||
			os.Getenv("TEMP") != acpHelperSetting("expected-temp") ||
			os.Getenv("TMP") != acpHelperSetting("expected-tmp") {
			os.Exit(21)
		}
	}
	if acpHelperSetting("normal-profile") == "1" {
		for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
			if os.Getenv(name) != os.Getenv("TAXION_TEST_EXPECT_"+name) {
				os.Exit(22)
			}
		}
		if os.Getenv("GITHUB_TOKEN") != "synthetic-inherited-token" {
			os.Exit(23)
		}
	}
	if acpHelperSetting("isolated") == "1" &&
		(os.Getenv("COPILOT_GITHUB_TOKEN") != "" || os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "") {
		os.Exit(17)
	}
	scanner := bufio.NewScanner(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	write := func(value any) {
		encoded, _ := json.Marshal(value)
		_, _ = writer.Write(append(encoded, '\n'))
		_ = writer.Flush()
	}
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		if request.Method == "initialize" {
			if signalPath := acpHelperSetting("signal"); signalPath != "" {
				file, openErr := os.OpenFile(signalPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if openErr == nil {
					_, _ = io.WriteString(file, "initialize\n")
					_ = file.Close()
				}
			}
		}
		if acpHelperSetting("error-method") == request.Method && len(request.ID) > 0 {
			write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "synthetic error"}})
			continue
		}
		switch request.Method {
		case "initialize":
			if acpHelperSetting("no-form") == "1" {
				var init struct {
					ClientCapabilities map[string]json.RawMessage `json:"clientCapabilities"`
				}
				if json.Unmarshal(request.Params, &init) != nil || len(init.ClientCapabilities["elicitation"]) != 0 {
					os.Exit(19)
				}
			}
			if acpHelperSetting("form") != "" {
				var init struct {
					ClientCapabilities struct {
						Elicitation struct {
							Form json.RawMessage `json:"form"`
						} `json:"elicitation"`
					} `json:"clientCapabilities"`
				}
				if json.Unmarshal(request.Params, &init) != nil || string(init.ClientCapabilities.Elicitation.Form) != "{}" {
					os.Exit(19)
				}
			}
			if acpHelperSetting("flood-before-exit") == "1" {
				for i := 0; i < 257; i++ {
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"update": map[string]string{"sessionUpdate": "agent_message_chunk"}}})
				}
				os.Exit(0)
			}
			if delay := acpHelperSetting("delay-initialize"); delay != "" {
				milliseconds, _ := strconv.Atoi(delay)
				time.Sleep(time.Duration(milliseconds) * time.Millisecond)
			}
			version := 1
			if configured := acpHelperSetting("protocol"); configured != "" {
				version, _ = strconv.Atoi(configured)
			}
			write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"protocolVersion": version}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"sessionId": "fake-session"}})
		case "session/prompt":
			var promptRequest struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(request.Params, &promptRequest)
			promptText := ""
			if len(promptRequest.Prompt) > 0 {
				promptText = promptRequest.Prompt[0].Text
			}
			write(map[string]any{
				"jsonrpc": "2.0", "id": 77, "method": "session/request_permission",
				"params": map[string]any{
					"sessionId": "fake-session",
					"toolCall":  map[string]any{"title": "run", "kind": "execute", "rawInput": map[string]string{"command": "git status", "cwd": "/tmp/worktree"}},
					"options": []map[string]string{
						{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
						{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
					},
				},
			})
			if !scanner.Scan() {
				os.Exit(0)
			}
			var permissionReply struct {
				Result struct {
					Outcome struct {
						Outcome  string
						OptionID string
					}
				}
			}
			if json.Unmarshal(scanner.Bytes(), &permissionReply) != nil {
				_, _ = writer.WriteString("permission response was invalid\n")
				_ = writer.Flush()
				return
			}
			selected := permissionReply.Result.Outcome.Outcome == "selected" && permissionReply.Result.Outcome.OptionID == "allow-once"
			if permissionReply.Result.Outcome.Outcome != "cancelled" && !selected {
				_, _ = writer.WriteString("permission response was not a one-time allow or denial\n")
				_ = writer.Flush()
				return
			}
			if acpHelperSetting("require-allow") == "1" && !selected {
				_, _ = writer.WriteString("expected one-time permission approval\n")
				_ = writer.Flush()
				return
			}
			if acpHelperSetting("require-deny") == "1" && permissionReply.Result.Outcome.Outcome != "cancelled" {
				_, _ = writer.WriteString("expected default permission denial\n")
				_ = writer.Flush()
				return
			}
			if mode := acpHelperSetting("form"); mode != "" && (acpHelperSetting("form-on") == "" || acpHelperSetting("form-on") == promptText) {
				sessionID := "fake-session"
				if mode == "foreign" {
					sessionID = "another-session"
				}
				formMode := "form"
				if mode == "unsupported" {
					formMode = "url"
				}
				write(map[string]any{"jsonrpc": "2.0", "id": 78, "method": "elicitation/create", "params": map[string]any{
					"mode": formMode, "sessionId": sessionID, "message": "Which option?",
					"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"option": map[string]string{"type": "string"}}},
				}})
				if !scanner.Scan() {
					os.Exit(0)
				}
				var reply struct {
					ID     int          `json:"id"`
					Result FormResponse `json:"result"`
					Error  struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				if json.Unmarshal(scanner.Bytes(), &reply) != nil || reply.ID != 78 ||
					((mode == "unsupported" || mode == "invalid-schema") && reply.Error.Code != -32602) ||
					(mode != "unsupported" && mode != "invalid-schema" && reply.Result.Action != mode) ||
					(mode == "accept" && reply.Result.Content["option"] != "chosen") {
					os.Exit(20)
				}
			}
			if block := acpHelperSetting("block"); block != "" && promptText == block {
				if signalPath := acpHelperSetting("signal"); signalPath != "" {
					file, openErr := os.OpenFile(signalPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
					if openErr == nil {
						_, _ = io.WriteString(file, "prompt\n")
						_ = file.Close()
					}
				}
				if acpHelperSetting("quiet-block") != "1" {
					write(map[string]any{
						"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": "fake-session", "update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]string{"type": "text", "text": "partial"},
						}},
					})
				}
				if !scanner.Scan() {
					os.Exit(0)
				}
				var cancellation struct {
					Method string `json:"method"`
				}
				_ = json.Unmarshal(scanner.Bytes(), &cancellation)
				if cancellation.Method == "session/cancel" {
					write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"stopReason": "cancelled"}})
				}
				continue
			}
			updates := 1
			if configured := acpHelperSetting("updates"); configured != "" {
				updates, _ = strconv.Atoi(configured)
			}
			if mode := acpHelperSetting("message-ids"); mode != "" {
				for _, chunk := range []struct {
					id   any
					text string
				}{{nil, "notice"}, {"first", "status"}, {"second", "QUES"}, {"second", "TION: ok"}} {
					update := map[string]any{"sessionUpdate": "agent_message_chunk",
						"content": map[string]string{"type": "text", "text": chunk.text}}
					if chunk.id != nil {
						update["messageId"] = chunk.id
					}
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": "fake-session", "update": update}})
				}
				if mode == "missing" || mode == "malformed" || mode == "gap" {
					update := map[string]any{"sessionUpdate": "agent_message_chunk",
						"content": map[string]string{"type": "text", "text": "tail"}}
					if mode == "malformed" {
						update["messageId"] = 123
					}
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": "fake-session", "update": update}})
					if mode == "gap" {
						write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
							"params": map[string]any{"sessionId": "fake-session", "update": map[string]any{
								"sessionUpdate": "agent_message_chunk", "messageId": "second",
								"content": map[string]string{"type": "text", "text": "QUESTION: quoted"},
							}}})
					}
				}
			}
			for index := 0; index < updates; index++ {
				update := map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]string{"type": "text", "text": "fixed ACP response"},
				}
				if acpHelperSetting("child") == "tool" && promptText == "continue" {
					write(map[string]any{
						"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": "fake-session", "update": map[string]any{
							"sessionUpdate": "tool_call",
							"_meta":         map[string]any{"opencode/child-session": map[string]any{"id": "child-session"}},
						}},
					})
				}
				if acpHelperSetting("child") == "text" && promptText == "continue" {
					update["_meta"] = map[string]any{"opencode/child-session": map[string]any{"id": "child-session"}}
				}
				write(map[string]any{
					"jsonrpc": "2.0", "method": "session/update",
					"params": map[string]any{"sessionId": "fake-session", "update": update},
				})
			}
			stopReason := "end_turn"
			if configured := acpHelperSetting("stop"); configured != "" {
				parts := strings.SplitN(configured, ":", 2)
				if len(parts) == 2 && promptText == parts[0] {
					stopReason = parts[1]
				}
			}
			if exit := acpHelperSetting("exit"); exit != "" && promptText == exit {
				if acpHelperSetting("exit-code") == "1" {
					write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"stopReason": stopReason}})
					os.Exit(1)
				}
				child := exec.Command(os.Args[0], "-test.run=TestACPHelperProcess")
				// This deliberately surviving child must not lock the test workspace.
				child.Dir = acpHelperSetting("hold-cwd")
				child.Env = append(os.Environ(), "TAXION_ACP_HOLD_STDOUT=1")
				child.Stdout = os.Stdout
				if err := child.Start(); err != nil {
					os.Exit(18)
				}
				promptResult := map[string]any{"stopReason": stopReason}
				if acpHelperSetting("usage") != "missing" || promptText != "continue" {
					promptResult["usage"] = map[string]uint64{"inputTokens": 10, "outputTokens": 5, "totalTokens": 15}
				}
				write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": promptResult})
				os.Exit(0)
			}
			promptResult := map[string]any{"stopReason": stopReason}
			if acpHelperSetting("usage") != "missing" || promptText != "continue" {
				promptResult["usage"] = map[string]uint64{"inputTokens": 10, "outputTokens": 5, "totalTokens": 15}
			}
			write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": promptResult})
		case "session/cancel":
			// Cancellation is a notification and has no response.
		}
	}
	if delay := acpHelperSetting("delay-close"); delay != "" {
		milliseconds, _ := strconv.Atoi(delay)
		time.Sleep(time.Duration(milliseconds) * time.Millisecond)
	}
	if acpHelperSetting("exit-code") == "1" {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestACPHelperEOFDoesNotWriteTestRunnerOutput(t *testing.T) {
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	prompt := `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"prompt":[{"text":"blocked"}]}}` + "\n"
	reply := `{"jsonrpc":"2.0","id":77,"result":{"outcome":{"outcome":"cancelled"}}}` + "\n"
	for _, input := range []string{prompt, prompt + reply} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestACPHelperProcess$")
		cmd.Env = append(os.Environ(), "TAXION_ACP_HELPER=1;block=blocked")
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("helper exit: %v", err)
		}
		for _, line := range bytes.Split(bytes.TrimSpace(output), []byte("\n")) {
			if !json.Valid(line) {
				t.Fatalf("helper wrote non-JSON output on EOF: %q", line)
			}
		}
	}
}

func TestACPCloseConfirmsTerminatedProcess(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;delay-close=15000")
	adapter := newACPTestAdapter(t)
	start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_close_timeout"), nil)
	if err != nil {
		t.Fatal(err)
	}
	adapter.mu.Lock()
	session := adapter.byID[start.SessionID]
	adapter.mu.Unlock()
	if session == nil {
		t.Fatal("started session not found")
	}
	err = adapter.Close()
	if !errors.Is(err, errACPProcessTerminated) || !strings.Contains(err.Error(), "shutdown timed out") ||
		strings.Contains(err.Error(), "exit unconfirmed") {
		t.Fatalf("Close = %v, want confirmed interruption", err)
	}
	select {
	case <-session.process.done:
	default:
		t.Fatal("process exit was not confirmed")
	}
}

func TestACPCloseWaitsForSlowCleanExit(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;delay-close=3000")
	adapter := newACPTestAdapter(t)
	if _, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_slow_close"), nil); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close after slow clean exit: %v", err)
	}
}

func TestACPResultPreservesConfirmedMessageBoundary(t *testing.T) {
	for _, mode := range []string{"valid", "missing", "malformed", "gap"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TAXION_ACP_HELPER", "1;updates=0;message-ids="+mode)
			adapter := newACPTestAdapter(t)
			defer adapter.Close()
			start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_boundary"), nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := adapter.Result(context.Background(), ResultRequest{
				OperationID: start.OperationID, SessionID: start.SessionID,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := "noticestatusQUESTION: ok"
			offset := len("noticestatus")
			if mode != "valid" {
				want += "tail"
				offset = 0
			}
			if mode == "gap" {
				want += "QUESTION: quoted"
			}
			if result.Content != want || result.LastMessageStart != offset {
				t.Fatalf("result content=%q boundary=%d; want %q / %d", result.Content, result.LastMessageStart, want, offset)
			}
		})
	}
}

func TestACPFormRequest(t *testing.T) {
	for _, mode := range []string{"accept", "decline", "cancel", "foreign", "unsupported", "invalid-schema"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TAXION_ACP_HELPER", "1;form="+mode)
			called := 0
			adapter, err := NewACPAdapter(ACPConfig{
				Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
				WorkingDirectory: t.TempDir(), Identity: testIdentity(),
				Environment: []string{"TAXION_ACP_HELPER"}, FormRoleExecutionID: "planner",
				FormHandler: func(_ context.Context, request FormRequest) (FormResponse, error) {
					called++
					if request.Message != "Which option?" || !json.Valid(request.RequestedSchema) {
						t.Fatalf("form = %#v", request)
					}
					if mode == "invalid-schema" {
						return FormResponse{}, ErrACPInvalidForm
					}
					if mode == "accept" {
						return FormResponse{Action: mode, Content: map[string]any{"option": "chosen"}}, nil
					}
					return FormResponse{Action: mode}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, startErr := adapter.Start(context.Background(), newACPTestStartRequest("start", "planner"), nil)
			_ = adapter.Close()
			if mode == "foreign" {
				if startErr == nil || called != 0 {
					t.Fatalf("foreign form: start=%v called=%d", startErr, called)
				}
			} else if mode == "unsupported" {
				if startErr != nil || called != 0 {
					t.Fatalf("unsupported form: start=%v called=%d", startErr, called)
				}
			} else if mode == "invalid-schema" {
				if startErr != nil || called != 1 {
					t.Fatalf("invalid schema: start=%v called=%d", startErr, called)
				}
			} else if startErr != nil || called != 1 {
				t.Fatalf("start=%v called=%d", startErr, called)
			}
		})
	}
}

func TestACPFormCapabilityIsLimitedToSelectedRole(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;no-form=1")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"}, FormRoleExecutionID: "planner",
		FormHandler: func(context.Context, FormRequest) (FormResponse, error) {
			t.Error("form handler called for another role")
			return FormResponse{Action: "cancel"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if _, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "reviewer"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestACPFormHonorsTurnDeadline(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;form=accept")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"}, FormRoleExecutionID: "planner",
		FormHandler: func(ctx context.Context, _ FormRequest) (FormResponse, error) {
			<-ctx.Done()
			return FormResponse{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := newACPTestStartRequest("start", "planner")
	request.Deadline = time.Now().Add(250 * time.Millisecond)
	started := time.Now()
	_, err = adapter.Start(context.Background(), request, nil)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
		t.Fatalf("Start = %v after %v", err, time.Since(started))
	}
	_ = adapter.Close()
}

func TestACPCloseCancelsPendingForm(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;form=accept;form-on=continue")
	asked := make(chan struct{})
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"}, FormRoleExecutionID: "planner",
		FormHandler: func(ctx context.Context, _ FormRequest) (FormResponse, error) {
			close(asked)
			<-ctx.Done()
			return FormResponse{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "planner"), nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := adapter.Send(context.Background(), TurnRequest{
			OperationID: "next", TurnID: "next_turn", SessionID: start.SessionID,
			Prompt: "continue", PromptSHA256: sha256Hex("continue"), Deadline: time.Now().Add(time.Minute),
		}, nil)
		done <- err
	}()
	select {
	case <-asked:
	case <-time.After(3 * time.Second):
		t.Fatal("form was not requested")
	}
	_ = adapter.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("interrupted form was reported successful")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("turn remained blocked after Close")
	}
}

func TestACPProcessExitUnblocksFullUpdateQueue(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;flood-before-exit=1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	process, err := adapter.startProcess(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		process.terminate()
		<-process.done
	}()
	process.beginUpdateConsumer()
	if err := process.notify(context.Background(), "initialize", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.done:
		if !errors.Is(process.exitErr, errACPOutputUnconfirmed) ||
			errors.Is(process.exitErr, errACPProcessFailed) || errors.Is(process.exitErr, errACPProcessTerminated) {
			t.Fatalf("exit diagnostic = %v, want unconfirmed output without process failure", process.exitErr)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("exited peer remained blocked behind full update queue")
	}
}

func TestACPAdapterReportsUnsuccessfulProcessExit(t *testing.T) {
	for _, test := range []struct {
		name     string
		settings string
		waitExit bool
	}{
		{"exit-after-response", "1;exit=exit;exit-code=1", true},
		{"exit-on-close", "1;exit-code=1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TAXION_ACP_HELPER", test.settings)
			adapter := newACPTestAdapter(t)
			t.Cleanup(func() { _ = adapter.Close() })
			start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_exit_failure"), nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if test.waitExit {
				adapter.mu.Lock()
				session := adapter.byID[start.SessionID]
				if session == nil {
					session = adapter.detached[start.SessionID]
				}
				adapter.mu.Unlock()
				if session == nil {
					t.Fatal("completed response was not retained")
				}
				prompt := "exit"
				turn, err := adapter.Send(context.Background(), TurnRequest{
					OperationID: "operation_exit", TurnID: "turn_exit", SessionID: start.SessionID,
					Prompt: prompt, PromptSHA256: sha256Hex(prompt), Deadline: time.Now().Add(8 * time.Second),
				}, nil)
				if err != nil || turn.Status != "COMPLETED" {
					t.Fatalf("Send = %#v, %v; want completed turn", turn, err)
				}
				select {
				case <-session.process.done:
				case <-time.After(4 * time.Second):
					t.Fatal("peer did not exit")
				}
			}
			for i := 0; i < 2; i++ {
				if err := adapter.Close(); !errors.Is(err, errACPProcessFailed) {
					t.Fatalf("Close #%d = %v, want unsuccessful exit", i+1, err)
				}
			}
		})
	}
}

func TestACPAdapterCloseRetainsReaderFailureAfterCleanExit(t *testing.T) {
	adapter := newACPTestAdapter(t)
	process := newACPProcess(nil, nil)
	process.readerStarted.Store(true)
	process.read(strings.NewReader("invalid JSON\n"))

	command := exec.Command(os.Args[0], "-test.run=^TestACPHelperProcess$")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	process.cmd = command
	if err := adapter.trackProcess(process); err != nil {
		t.Fatal(err)
	}
	process.wait(io.NopCloser(strings.NewReader("")))
	deadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		remaining := len(adapter.processes)
		adapter.mu.Unlock()
		if remaining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("process tracker did not drain")
		}
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 2; i++ {
		if err := adapter.Close(); err == nil || !strings.Contains(err.Error(), "invalid ACP JSON-RPC message") {
			t.Fatalf("Close #%d = %v; want reader failure", i+1, err)
		}
	}
}

func TestACPWaitWithoutProcessStateIsUnconfirmed(t *testing.T) {
	command := exec.Command(os.Args[0], "-test.run=^TestACPHelperProcess$")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := command.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	process := newACPProcess(command, nil)
	adapter := &ACPAdapter{}
	if err := adapter.trackProcess(process); err != nil {
		t.Fatal(err)
	}
	process.wait(io.NopCloser(strings.NewReader("")))
	if command.ProcessState != nil {
		t.Fatalf("unconfirmed process state=%v", command.ProcessState)
	}
	select {
	case <-process.done:
		t.Fatal("unconfirmed process was marked done")
	default:
	}
	if err := adapter.Close(); err == nil || !strings.Contains(err.Error(), "exit unconfirmed") {
		t.Fatalf("Close=%v; want unconfirmed exit", err)
	}
	if err := adapter.Close(); err == nil || !strings.Contains(err.Error(), "exit unconfirmed") {
		t.Fatalf("repeated Close=%v; want unconfirmed exit", err)
	}
}

func TestACPStartFailureCannotBeReplayed(t *testing.T) {
	for _, method := range []string{"initialize", "session/new", "session/prompt"} {
		t.Run(method, func(t *testing.T) {
			signal := filepath.Join(t.TempDir(), "initialize")
			t.Setenv("TAXION_ACP_HELPER", "1;error-method="+method+";signal="+signal)
			adapter := newACPTestAdapter(t)
			defer adapter.Close()
			request := newACPTestStartRequest("start", "role_failure")
			_, err := adapter.Start(context.Background(), request, nil)
			var operationErr *OperationError
			if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous ||
				operationErr.Code != OperationCodeUnknown {
				t.Fatalf("Start error = %v; want ambiguous UNKNOWN", err)
			}
			deadline := time.After(4 * time.Second)
			for {
				adapter.mu.Lock()
				_, pending := adapter.startingOp[request.OperationID]
				adapter.mu.Unlock()
				if !pending {
					break
				}
				select {
				case <-deadline:
					t.Fatal("failed Start reservation did not drain")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if _, err := adapter.Start(context.Background(), request, nil); err == nil {
				t.Fatalf("unconfirmed Start was replayed: %v", err)
			}
			data, err := os.ReadFile(signal)
			if err != nil || string(data) != "initialize\n" {
				t.Fatalf("unconfirmed Start launched another peer: %q, %v", data, err)
			}
		})
	}
}

func TestACPAdapterUsesOneProcessPerRoleAndDeniesToolRequests(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;require-deny=1")
	t.Setenv("GH_TOKEN", "host-gh-token")
	t.Setenv("GITHUB_TOKEN", "host-github-token")
	identity := testIdentity()
	adapter, err := NewACPAdapter(ACPConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(),
		Identity:         identity,
		Environment:      []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	startPrompt := "start the assigned task"
	start := StartRequest{
		OperationID:     "operation_start_1",
		JobID:           "job_1",
		RoleExecutionID: "role_execution_1",
		RequestSHA256:   strings.Repeat("a", 64),
		PromptSHA256:    sha256Hex(startPrompt),
		Prompt:          startPrompt,

		Deadline: time.Now().Add(8 * time.Second),
	}
	result, err := adapter.Start(ctx, start, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.SessionID == "fake-session" || result.SessionID != acpReceiptID("acp-session-", start.RoleExecutionID+":"+start.OperationID) || result.OperationID != start.OperationID || !validSHA256(result.EvidenceSHA256) {
		t.Fatalf("unexpected Start result: %#v", result)
	}

	prompt := "continue"
	turn, err := adapter.Send(ctx, TurnRequest{
		OperationID:  "operation_turn_1",
		TurnID:       "turn_1",
		SessionID:    result.SessionID,
		PromptSHA256: sha256Hex(prompt),
		Prompt:       prompt,

		Deadline: time.Now().Add(8 * time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if turn.Output != "fixed ACP response" || turn.SessionID != result.SessionID {
		t.Fatalf("unexpected Turn result: %#v", turn)
	}

	capabilities, err := adapter.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if capabilities.Has(CapabilityStartIdempotency) || capabilities.Has(CapabilitySendIdempotency) ||
		capabilities.Has(CapabilityStartLookup) || capabilities.Has(CapabilitySendLookup) {
		t.Fatal("ACP transport was allowed to claim unverified recovery capabilities")
	}
	if capabilities.Has(CapabilityReadOnlyContextEnforcement) {
		t.Fatal("denying ACP tool requests does not enforce a read-only environment")
	}

	if _, err := adapter.Start(ctx, start, nil); err != nil {
		t.Fatalf("same in-process Start operation was not reused: %v", err)
	}
}

func TestACPAdapterAllowsExplicitToolRequestsWithoutReadOnlyCapability(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;require-allow=1")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"}, AllowToolRequests: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	capabilities, err := adapter.Capabilities(context.Background())
	if err != nil || capabilities.Has(CapabilityReadOnlyContextEnforcement) {
		t.Fatalf("capabilities = %#v, error = %v", capabilities, err)
	}
	_, err = adapter.Start(context.Background(), newACPTestStartRequest("start", "role_coder_tools"), nil)
	if err != nil {
		t.Fatalf("Start with allowed tool request: %v", err)
	}
}

func TestACPAdapterKeepsCompletedOutputWhenUsageIsMissing(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;usage=missing")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	started, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_usage"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	prompt := "continue"
	turn, err := adapter.Send(context.Background(), TurnRequest{
		OperationID: "operation_turn_usage", TurnID: "turn_usage", SessionID: started.SessionID,
		PromptSHA256: sha256Hex(prompt), Prompt: prompt, Deadline: time.Now().Add(8 * time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if turn.Status != "COMPLETED" || turn.Output != "fixed ACP response" {
		t.Fatalf("Turn = %#v, want completed output without usage", turn)
	}
}

func TestACPAdapterFailsClosedWhenChildSessionOutputIsDetected(t *testing.T) {
	for _, update := range []string{"text", "tool"} {
		t.Run(update, func(t *testing.T) {
			testACPChildSession(t, update)
		})
	}
}

func testACPChildSession(t *testing.T, update string) {
	t.Setenv("TAXION_ACP_HELPER", "1;child="+update)
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	started, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_child"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var streamed strings.Builder
	adapter.config.TextHandler = func(text string) { streamed.WriteString(text) }
	prompt := "continue"
	_, err = adapter.Send(context.Background(), TurnRequest{
		OperationID: "operation_turn_child", TurnID: "turn_child", SessionID: started.SessionID,
		PromptSHA256: sha256Hex(prompt), Prompt: prompt, Deadline: time.Now().Add(8 * time.Second),
	}, nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous || operationErr.Code != OperationCodeUnknown {
		t.Fatalf("Send error = %v, want ambiguous unknown for child-session output", err)
	}
	if update == "text" && streamed.Len() != 0 {
		t.Fatalf("child-session text was streamed as root output: %q", streamed.String())
	}
}

func TestACPAdapterAssignsUniqueIDsWhenPeerReusesSessionID(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	requests := []StartRequest{
		newACPTestStartRequest("initial prompt one", "role_execution_unique_1"),
		newACPTestStartRequest("initial prompt two", "role_execution_unique_2"),
	}
	requests[0].OperationID = "operation_start_unique_1"
	requests[1].OperationID = "operation_start_unique_2"
	results := make(chan StartResult, len(requests))
	errorsFound := make(chan error, len(requests))
	for _, request := range requests {
		request := request
		go func() {
			result, err := adapter.Start(context.Background(), request, nil)
			results <- result
			errorsFound <- err
		}()
	}
	first := <-results
	firstErr := <-errorsFound
	second := <-results
	secondErr := <-errorsFound
	if firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent Start errors = %v, %v", firstErr, secondErr)
	}
	if first.SessionID == "" || second.SessionID == "" || first.SessionID == second.SessionID {
		t.Fatalf("adapter-owned Session IDs are not unique: %q, %q", first.SessionID, second.SessionID)
	}
}

func TestACPAdapterRejectsMissingConfiguration(t *testing.T) {
	identity := testIdentity()
	if _, err := NewACPAdapter(ACPConfig{
		Command: "copilot", WorkingDirectory: t.TempDir(), Identity: identity,
		Environment: []string{"GH_TOKEN"},
	}); err == nil {
		t.Fatal("secret-bearing environment variable was allowed")
	}
	if _, err := NewACPAdapter(ACPConfig{}); err == nil {
		t.Fatal("empty ACP configuration was accepted")
	}
	if _, err := NewACPAdapter(ACPConfig{
		Command:          "copilot",
		WorkingDirectory: t.TempDir(),
		Identity:         Identity{ProviderID: "provider", AccountID: "account"},
	}); err == nil {
		t.Fatal("invalid Provider identity was accepted")
	}
}

func TestACPStartPromptIncludesValidatedContextDocuments(t *testing.T) {
	content := "source context"
	document := ContextDocument{ID: "docs/README.md", SHA256: sha256Hex(content), Content: content}
	prompt := acpStartPrompt(StartRequest{Prompt: "complete the task", Context: []ContextDocument{document}})
	for _, expected := range []string{"complete the task", "docs/README.md", document.SHA256, content} {
		if !strings.Contains(prompt, expected) {
			t.Fatalf("ACP start prompt omitted context component %q", expected)
		}
	}
}

type syntheticACPTestAdapter struct {
	*ACPAdapter
}

func (a *syntheticACPTestAdapter) Capabilities(ctx context.Context) (Capabilities, error) {
	identity := a.Identity()
	evidence := func(capability Capability) CapabilityEvidence {
		return CapabilityEvidence{
			Capability:     capability,
			Identity:       identity,
			TestID:         "runtime-test",
			EvidenceSHA256: sha256Hex("synthetic ACP fake-peer evidence"),
			EvidenceLevel:  EvidenceSynthetic,
			VerifiedAt:     time.Now().UTC(),
		}
	}
	return Capabilities{
		Identity:                   identity,
		StartIdempotency:           true,
		SendIdempotency:            true,
		ReadOnlyContextEnforcement: true,
		Evidence: []CapabilityEvidence{
			evidence(CapabilityStartIdempotency),
			evidence(CapabilitySendIdempotency),
			evidence(CapabilityReadOnlyContextEnforcement),
		},
	}, nil
}

func TestACPFakePeerThroughProviderRuntime(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	t.Setenv("GH_TOKEN", "host-gh-token")
	t.Setenv("GITHUB_TOKEN", "host-github-token")
	identity := testIdentity()
	adapter, err := NewACPAdapter(ACPConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(),
		Identity:         identity,
		Environment:      []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	defer adapter.Close()

	runtime, err := newTestRuntime(&syntheticACPTestAdapter{ACPAdapter: adapter},
		&testBroker{secret: []byte("runtime-test-secret")})
	if err != nil {
		t.Fatalf("newTestRuntime: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	startPrompt := "start the approved task"
	startRequest := StartRequest{
		OperationID:     "runtime_start_1",
		JobID:           "job_1",
		RoleExecutionID: "role_execution_1",
		RequestSHA256:   sha256Hex("immutable request"),
		PromptSHA256:    sha256Hex(startPrompt),
		Prompt:          startPrompt,

		Deadline: time.Now().Add(8 * time.Second),
	}
	startResult, err := runtime.Start(ctx, startRequest)
	if err != nil {
		t.Fatalf("Runtime.Start with fake ACP peer: %v", err)
	}
	prompt := "continue the same task"
	turnResult, err := runtime.Send(ctx, TurnRequest{
		OperationID:  "runtime_turn_1",
		TurnID:       "turn_1",
		SessionID:    startResult.SessionID,
		PromptSHA256: sha256Hex(prompt),
		Prompt:       prompt,

		Deadline: time.Now().Add(8 * time.Second),
	})
	if err != nil {
		t.Fatalf("Runtime.Send with fake ACP peer: %v", err)
	}
	if turnResult.Output != "fixed ACP response" {
		t.Fatalf("unexpected Runtime.Send output: %q", turnResult.Output)
	}
}

type acpTestWriter struct {
	strings.Builder
	onWrite func([]byte)
}

func (w *acpTestWriter) Write(data []byte) (int, error) {
	n, err := w.Builder.Write(data)
	if err == nil && w.onWrite != nil {
		w.onWrite(append([]byte(nil), data...))
	}
	return n, err
}

func (*acpTestWriter) Close() error { return nil }

func TestACPProcessRespondsToUnknownServerRequest(t *testing.T) {
	writer := &acpTestWriter{}
	process := newACPProcess(nil, writer)
	request := `{"jsonrpc":"2.0","id":1,"method":"unknown/request"}` + "\n"
	process.read(strings.NewReader(request))
	var response struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(writer.String())), &response); err != nil {
		t.Fatalf("decode unknown-request response: %v", err)
	}
	if response.Error.Code != -32601 {
		t.Fatalf("unknown request returned error code %d, want -32601", response.Error.Code)
	}
}

func TestACPProcessRejectsMalformedJSONRPCAndTreatsEOFAsTerminal(t *testing.T) {
	t.Run("malformed JSON", func(t *testing.T) {
		process := newACPProcess(nil, &acpTestWriter{})
		process.read(strings.NewReader("{invalid}\n"))
		if process.failure() == nil {
			t.Fatal("malformed ACP message did not fail the process")
		}
	})
	t.Run("missing JSON-RPC version", func(t *testing.T) {
		process := newACPProcess(nil, &acpTestWriter{})
		process.read(strings.NewReader(`{"id":1,"result":{}}` + "\n"))
		if process.failure() == nil {
			t.Fatal("response without jsonrpc version did not fail the process")
		}
	})
	t.Run("unexpected EOF", func(t *testing.T) {
		process := newACPProcess(nil, &acpTestWriter{})
		process.read(strings.NewReader(""))
		if process.failure() == nil {
			t.Fatal("unexpected stdout EOF did not mark the process terminal")
		}
	})
}

func TestACPProcessRetiresOnAgentOutputWithoutActiveTurnConsumer(t *testing.T) {
	process := newACPProcess(nil, &acpTestWriter{})
	process.closing.Store(true)
	notification := `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk"}}}` + "\n"
	go process.read(strings.NewReader(strings.Repeat(notification, 300)))
	select {
	case <-process.readerDone:
	case <-time.After(time.Second):
		t.Fatal("ACP reader did not retire after idle agent output")
	}
	if process.failure() == nil {
		t.Fatal("idle agent output did not fail the transport")
	}
	if len(process.updates) != 0 {
		t.Fatalf("idle agent output was queued without a consumer: %d", len(process.updates))
	}
}

func TestACPProcessCallDrainsNotificationsWhileWaitingForResponse(t *testing.T) {
	stdoutReader, stdoutWriter := io.Pipe()
	defer stdoutReader.Close()
	writer := &acpTestWriter{}
	process := newACPProcess(nil, writer)
	process.closing.Store(true)
	writer.onWrite = func(frame []byte) {
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(frame), &request); err != nil {
			return
		}
		go func() {
			encoder := json.NewEncoder(stdoutWriter)
			for index := 0; index < 300; index++ {
				_ = encoder.Encode(map[string]any{
					"jsonrpc": "2.0", "method": "session/update",
					"params": map[string]any{"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]string{"type": "text", "text": "x"},
					}},
				})
			}
			_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"status": "ok"}})
			_ = stdoutWriter.Close()
		}()
	}
	readerDone := make(chan struct{})
	go func() {
		process.read(stdoutReader)
		close(readerDone)
	}()
	updates := 0
	callCtx, cancelCall := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCall()
	result, err := process.call(callCtx, "session/prompt", map[string]string{"sessionId": "fake"}, func(json.RawMessage) error {
		updates++
		return nil
	})
	if err != nil {
		t.Fatalf("call with more than queue capacity of updates: %v", err)
	}
	if updates != 300 {
		t.Fatalf("consumed %d updates, want 300", updates)
	}
	if !strings.Contains(string(result), "ok") {
		t.Fatalf("unexpected response: %s", result)
	}
	select {
	case <-readerDone:
	case <-time.After(time.Second):
		t.Fatal("ACP reader did not finish")
	}
}

func TestACPProcessSetupCallDrainsSessionUpdatesWithoutCallback(t *testing.T) {
	for _, formRequest := range []bool{false, true} {
		name := "notification"
		if formRequest {
			name = "unsolicited form request"
		}
		t.Run(name, func(t *testing.T) {
			stdoutReader, stdoutWriter := io.Pipe()
			defer stdoutReader.Close()
			writer := &acpTestWriter{}
			process := newACPProcess(nil, writer)
			process.closing.Store(true)
			process.formHandler = func(context.Context, FormRequest) (FormResponse, error) {
				t.Error("session setup invoked a form handler before a prompt")
				return FormResponse{}, nil
			}
			writer.onWrite = func(frame []byte) {
				var request struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.Unmarshal(bytes.TrimSpace(frame), &request); err != nil {
					return
				}
				go func() {
					defer stdoutWriter.Close()
					encoder := json.NewEncoder(stdoutWriter)
					if formRequest {
						_ = encoder.Encode(map[string]any{
							"jsonrpc": "2.0", "id": 41, "method": "elicitation/create",
							"params": map[string]any{"mode": "form", "sessionId": "new-session"},
						})
					} else {
						_ = encoder.Encode(map[string]any{
							"jsonrpc": "2.0", "method": "session/update",
							"params": map[string]any{"sessionId": "new-session", "update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]string{"type": "text", "text": "Info: startup"},
							}},
						})
					}
					_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"sessionId": "new-session"}})
				}()
			}
			go process.read(stdoutReader)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := process.call(ctx, "session/new", map[string]any{}, nil)
			if formRequest {
				if err == nil {
					t.Fatal("setup silently discarded an unsolicited form request")
				}
				return
			}
			if err != nil {
				t.Fatalf("setup call with session update: %v", err)
			}
			if !strings.Contains(string(result), "new-session") {
				t.Fatalf("unexpected setup response: %s", result)
			}
			<-process.readerDone
			if process.failure() != nil || len(process.updates) != 0 || process.updateBytes != 0 {
				t.Fatalf("setup did not drain notifications: failure=%v, queued=%d, bytes=%d", process.failure(), len(process.updates), process.updateBytes)
			}
		})
	}
}

func TestACPProcessWriteHonorsContextDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	process := newACPProcess(nil, writer)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := process.write(ctx, map[string]any{"jsonrpc": "2.0", "method": "blocked"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("write error = %v, want context deadline exceeded", err)
	}
	if process.failure() == nil {
		t.Fatal("interrupted partial write did not retire the ACP process")
	}
}

type acpFailingWriter struct{ err error }

func (w acpFailingWriter) Write([]byte) (int, error) { return 0, w.err }
func (acpFailingWriter) Close() error                { return nil }

func TestACPProcessWriteDuringClose(t *testing.T) {
	broken := errors.New("broken pipe")
	for _, test := range []struct {
		name        string
		closing     bool
		writeErr    error
		wantFailure bool
	}{
		{"closed during shutdown", true, os.ErrClosed, false},
		{"closed unexpectedly", false, os.ErrClosed, true},
		{"other error during shutdown", true, broken, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			process := newACPProcess(nil, acpFailingWriter{err: test.writeErr})
			process.closing.Store(test.closing)
			if err := process.write(context.Background(), map[string]string{"method": "session/cancel"}); !errors.Is(err, test.writeErr) {
				t.Fatalf("write error = %v, want %v", err, test.writeErr)
			}
			if failed := process.failure() != nil; failed != test.wantFailure {
				t.Fatalf("transport failed = %v, want %v", failed, test.wantFailure)
			}
		})
	}
}

func TestACPProcessCloseHonorsContextDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	process := newACPProcess(nil, writer)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := process.close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("close exceeded context deadline: %s", elapsed)
	}
}

func newACPTestStartRequest(prompt, roleExecutionID string) StartRequest {
	return StartRequest{
		OperationID: "operation_start_1", JobID: "job_1", RoleExecutionID: roleExecutionID,
		RequestSHA256: strings.Repeat("a", 64), PromptSHA256: sha256Hex(prompt),
		Prompt: prompt, Deadline: time.Now().Add(8 * time.Second),
	}
}

func newACPTestAdapter(t *testing.T) *ACPAdapter {
	t.Helper()
	if settings := os.Getenv("TAXION_ACP_HELPER"); settings != "" {
		t.Setenv("TAXION_ACP_HELPER", settings+";hold-cwd="+os.TempDir()+
			";expected-temp="+os.Getenv("TEMP")+";expected-tmp="+os.Getenv("TMP"))
	}
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), HomeDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	return adapter
}

func TestACPAdapterCopiesConfigurationSlices(t *testing.T) {
	args := []string{"--model", "test-model"}
	environment := []string{"LANG"}
	adapter, err := NewACPAdapter(ACPConfig{
		Command: "copilot", Args: args, Environment: environment,
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	args[0] = "--no-sandbox"
	environment[0] = "GH_TOKEN"
	if adapter.config.Args[0] != "--model" || adapter.config.Environment[0] != "LANG" {
		t.Fatalf("adapter retained caller-owned slices: %#v", adapter.config)
	}
}

func TestACPAdapterRejectsUnsupportedProtocolVersion(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;protocol=2")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	_, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_1"), nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Code != OperationCodeUnsupported {
		t.Fatalf("Start error = %v, want unsupported protocol version", err)
	}
	if len(adapter.byID) != 0 || len(adapter.byOp) != 0 {
		t.Fatal("unsupported protocol version published a session or operation cache")
	}
}

func TestACPAdapterInitialTurnIDIsBounded(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	request := newACPTestStartRequest("start", strings.Repeat("r", 251))
	if _, err := adapter.Start(context.Background(), request, nil); err != nil {
		t.Fatalf("Start with maximum RoleExecutionID: %v", err)
	}
}

func TestACPAdapterReportsProviderLimitAsFailed(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;stop=limit:max_tokens")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_1"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	prompt := "limit"
	result, err := adapter.Send(context.Background(), TurnRequest{
		OperationID: "operation_turn_limit", TurnID: "turn_limit", SessionID: start.SessionID,
		PromptSHA256: sha256Hex(prompt), Prompt: prompt, Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if err != nil || result.Status != "FAILED" || result.Output != "" {
		t.Fatalf("Send = %#v, %v; want failed without final output", result, err)
	}
	session := adapter.byID[start.SessionID]
	session.mu.RLock()
	_, cached := session.turns["operation_turn_limit"]
	session.mu.RUnlock()
	if !cached {
		t.Fatal("terminal failure was not cached")
	}
}

func TestACPAdapterRejectsInitialProviderLimit(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;stop=start:max_turn_requests")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	_, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_1"), nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
		t.Fatalf("Start error = %v, want ambiguous failure", err)
	}
}

func TestACPAdapterPreservesSessionWhenSendIsCancelledBeforeDispatch(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;require-deny=1")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prompt := "initial prompt"
	start, err := adapter.Start(ctx, StartRequest{
		OperationID: "operation_pre_cancel_start", JobID: "job_1",
		RoleExecutionID: "role_execution_pre_cancel",
		RequestSHA256:   strings.Repeat("a", 64), PromptSHA256: sha256Hex(prompt),
		Prompt: prompt, Deadline: time.Now().Add(4 * time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	turnPrompt := "retry after pre-dispatch cancellation"
	request := TurnRequest{
		OperationID: "operation_pre_cancel_turn", TurnID: "turn_pre_cancel",
		SessionID: start.SessionID, PromptSHA256: sha256Hex(turnPrompt),
		Prompt: turnPrompt, Deadline: time.Now().Add(4 * time.Second),
	}
	cancelledCtx, cancelSend := context.WithCancel(ctx)
	cancelSend()
	if _, err := adapter.Send(cancelledCtx, request, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send with pre-cancelled context = %v; want context.Canceled", err)
	}
	result, err := adapter.Send(ctx, request, nil)
	if err != nil {
		t.Fatalf("Send after pre-dispatch cancellation: %v", err)
	}
	if result.Status != "COMPLETED" || result.SessionID != start.SessionID {
		t.Fatalf("session was not preserved after pre-dispatch cancellation: %#v", result)
	}
}

func TestACPAdapterInvalidatesSessionAfterCancelledPrompt(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;block=block")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_1"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	updates := make(chan string, 1)
	adapter.config.TextHandler = func(text string) { updates <- text }
	prompt := "block"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := adapter.Send(ctx, TurnRequest{
			OperationID: "operation_turn_cancel", TurnID: "turn_cancel", SessionID: start.SessionID,
			PromptSHA256: sha256Hex(prompt), Prompt: prompt, Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		done <- err
	}()
	select {
	case text := <-updates:
		if text != "partial" {
			t.Fatalf("streamed text = %q, want partial", text)
		}
	case err := <-done:
		t.Fatalf("Send ended before streaming partial output: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("partial output was not streamed while the prompt was pending")
	}
	select {
	case err := <-done:
		t.Fatalf("partial output incorrectly completed Send: %v", err)
	default:
	}
	cancel()
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not return after cancellation")
	}
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
		t.Fatalf("cancelled Send error = %v, want ambiguous outcome", err)
	}
	retireDeadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		_, stillRegistered := adapter.byID[start.SessionID]
		adapter.mu.Unlock()
		if !stillRegistered {
			break
		}
		if time.Now().After(retireDeadline) {
			t.Fatal("cancelled ACP session was not retired after process exit")
		}
		time.Sleep(time.Millisecond)
	}
	_, err = adapter.Send(context.Background(), TurnRequest{
		OperationID: "operation_turn_after_cancel", TurnID: "turn_after_cancel", SessionID: start.SessionID,
		PromptSHA256: sha256Hex("again"), Prompt: "again", Deadline: time.Now().Add(time.Second),
	}, nil)
	if !errors.As(err, &operationErr) || operationErr.Code != OperationCodeNotFound {
		t.Fatalf("Send after cancellation error = %v, want session not found", err)
	}
}

func TestACPAdapterCancelsWithBlockedTextHandler(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;block=block")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	start, err := adapter.Start(context.Background(), newACPTestStartRequest("start", "role_execution_1"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	adapter.mu.Lock()
	session := adapter.byID[start.SessionID]
	adapter.mu.Unlock()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	adapter.config.TextHandler = func(string) {
		close(entered)
		<-release
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := adapter.Send(ctx, TurnRequest{
			OperationID: "operation_blocked_text", TurnID: "turn_blocked_text", SessionID: start.SessionID,
			PromptSHA256: sha256Hex("block"), Prompt: "block", Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("text handler did not receive the partial output")
	}
	cancel()
	select {
	case err := <-done:
		var operationErr *OperationError
		if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
			t.Fatalf("cancelled Send error = %v, want ambiguous outcome", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked text handler prevented cancellation")
	}
	select {
	case <-session.turnGate:
		session.turnGate <- struct{}{}
	default:
		t.Fatal("blocked text handler retained the turn gate")
	}
	select {
	case <-session.process.done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked text handler prevented provider termination")
	}
}

func TestACPAdapterKeepsRoleReservedUntilProcessExit(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()

	process := &acpProcess{done: make(chan struct{}), stop: make(chan struct{})}
	session := &acpSession{
		roleExecutionID: "role_execution_stopping", sessionID: "session_stopping",
		startOperationID: "operation_start_stopping", process: process,
		turnGate: make(chan struct{}, 1), turns: make(map[string]TurnResult),
	}
	session.turnGate <- struct{}{}
	adapter.mu.Lock()
	adapter.byRole[session.roleExecutionID] = session
	adapter.byID[session.sessionID] = session
	adapter.mu.Unlock()
	if err := adapter.trackProcess(process); err != nil {
		t.Fatalf("trackProcess: %v", err)
	}

	replacement := newACPTestStartRequest("replacement", session.roleExecutionID)
	replacement.OperationID = "operation_start_replacement"
	if _, err := adapter.Start(context.Background(), replacement, nil); err == nil {
		t.Fatal("Start launched a replacement CLI before the prior process exited")
	} else {
		var operationErr *OperationError
		if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
			t.Fatalf("Start while prior process is stopping = %v, want ambiguous reservation error", err)
		}
	}
	adapter.mu.Lock()
	reserved := adapter.byRole[session.roleExecutionID] == session
	processCount := len(adapter.processes)
	adapter.mu.Unlock()
	if !reserved || processCount != 1 {
		t.Fatalf("stopping RoleExecution reservation was lost: reserved=%v processes=%d", reserved, processCount)
	}

	close(process.done)
	retireDeadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		_, stillReserved := adapter.byRole[session.roleExecutionID]
		adapter.mu.Unlock()
		if !stillReserved {
			break
		}
		if time.Now().After(retireDeadline) {
			t.Fatal("RoleExecution reservation was not released after process.done")
		}
		time.Sleep(time.Millisecond)
	}
	replacement.OperationID = "operation_start_replacement_after_exit"
	if _, err := adapter.Start(context.Background(), replacement, nil); err != nil {
		t.Fatalf("Start after prior process exit: %v", err)
	}
}

func TestACPAdapterCloseDuringStartDoesNotPublishOperationCache(t *testing.T) {
	signalPath := filepath.Join(t.TempDir(), "signal")
	t.Setenv("TAXION_ACP_HELPER", "1;block=block;quiet-block=1;signal="+signalPath)
	adapter := newACPTestAdapter(t)
	startResult := make(chan error, 1)
	go func() {
		_, err := adapter.Start(context.Background(), newACPTestStartRequest("block", "role_execution_1"), nil)
		startResult <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(signalPath)
		if err == nil && strings.Contains(string(data), "prompt\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Start did not reach the blocked initial prompt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := adapter.Close(); err != nil && !errors.Is(err, errACPProcessTerminated) {
		t.Fatalf("Close during Start: %v", err)
	}
	if err := <-startResult; err == nil {
		t.Fatal("Start reported success after concurrent Close")
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if len(adapter.byOp) != 0 || len(adapter.byID) != 0 || len(adapter.byRole) != 0 {
		t.Fatal("Close left Start operation or session caches published")
	}
}

func TestACPAdapterCloseInvalidatesStartCacheAndRejectsNewStarts(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	request := newACPTestStartRequest("start", "role_execution_1")
	if _, err := adapter.Start(context.Background(), request, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(adapter.byOp) != 0 {
		t.Fatal("Close retained cached Start results")
	}
	_, err := adapter.Start(context.Background(), request, nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Code != OperationCodeUnavailable {
		t.Fatalf("Start after Close error = %v, want unavailable", err)
	}
}

func TestACPAdapterCloseCanConfirmAfterUnconfirmedExit(t *testing.T) {
	adapter := newACPTestAdapter(t)
	process := &acpProcess{done: make(chan struct{}), stop: make(chan struct{})}
	if err := adapter.trackProcess(process); err != nil {
		t.Fatalf("trackProcess: %v", err)
	}
	firstErr := adapter.Close()
	if firstErr == nil || !strings.Contains(firstErr.Error(), "exit unconfirmed") {
		t.Fatalf("first Close error = %v, want unconfirmed exit", firstErr)
	}

	close(process.done)
	cleanupDeadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		remaining := len(adapter.processes)
		adapter.mu.Unlock()
		if remaining == 0 {
			break
		}
		if time.Now().After(cleanupDeadline) {
			t.Fatal("process registry did not drain after process.done")
		}
		time.Sleep(time.Millisecond)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close retry after confirmed process exit: %v", err)
	}
}

func TestACPAdapterCloseRetainsInterruptionAfterExitIsConfirmed(t *testing.T) {
	adapter := newACPTestAdapter(t)
	process := &acpProcess{done: make(chan struct{}), stop: make(chan struct{})}
	if err := adapter.trackProcess(process); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err == nil || !strings.Contains(err.Error(), "exit unconfirmed") {
		t.Fatalf("first Close = %v, want unconfirmed exit", err)
	}
	process.exitErr = errACPProcessTerminated
	close(process.done)
	deadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		remaining := len(adapter.processes)
		adapter.mu.Unlock()
		if remaining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("process registry did not drain")
		}
		time.Sleep(time.Millisecond)
	}
	err := adapter.Close()
	if !errors.Is(err, errACPProcessTerminated) || strings.Contains(err.Error(), "exit unconfirmed") {
		t.Fatalf("second Close = %v, want confirmed interruption", err)
	}
}

func TestACPAdapterStopInvalidatesStartCache(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	request := newACPTestStartRequest("start", "role_execution_1")
	start, err := adapter.Start(context.Background(), request, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	adapter.mu.Lock()
	session := adapter.byID[start.SessionID]
	adapter.mu.Unlock()
	_, err = adapter.Stop(context.Background(), StopRequest{OperationID: "operation_stop_1", SessionID: start.SessionID}, nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
		t.Fatalf("Stop error = %v, want ambiguous outcome", err)
	}
	select {
	case <-session.process.done:
	case <-time.After(2 * time.Second):
		t.Fatal("stopped ACP process did not exit")
	}
	deadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		retired := adapter.detached[start.SessionID] == session
		adapter.mu.Unlock()
		if retired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stopped Session ownership was not retired after process exit")
		}
		time.Sleep(time.Millisecond)
	}
	adapter.mu.Lock()
	_, cachedStart := adapter.byOp[request.OperationID]
	_, attached := adapter.byID[start.SessionID]
	_, roleAttached := adapter.byRole[request.RoleExecutionID]
	_, retained := adapter.detached[start.SessionID]
	adapter.mu.Unlock()
	if cachedStart || attached || roleAttached || !retained {
		t.Fatalf("Stop completion state: cachedStart=%v attached=%v roleAttached=%v retained=%v",
			cachedStart, attached, roleAttached, retained)
	}
}

func TestACPAdapterAcceptsFinalResponseBeforePeerEOF(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;exit=exit")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	release := make(chan struct{})
	defer close(release)
	adapter.config.TextHandler = func(string) { <-release }
	request := newACPTestStartRequest("exit", "role_execution_1")
	started, err := adapter.Start(context.Background(), request, nil)
	if err != nil {
		t.Fatalf("Start lost final response sent before peer EOF: %v", err)
	}
	adapter.mu.Lock()
	session := adapter.byID[started.SessionID]
	if session == nil {
		session = adapter.detached[started.SessionID]
	}
	adapter.mu.Unlock()
	if session == nil {
		t.Fatal("final-response Session was not retained for result retrieval")
	}
	select {
	case <-session.process.done:
	case <-time.After(2 * time.Second):
		t.Fatal("ACP process did not reach EOF after final response")
	}
	deadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		retired := adapter.detached[started.SessionID] == session
		adapter.mu.Unlock()
		if retired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dead ACP process was not retired from the live session indexes")
		}
		time.Sleep(time.Millisecond)
	}
	adapter.mu.Lock()
	_, attached := adapter.byID[started.SessionID]
	_, roleAttached := adapter.byRole[request.RoleExecutionID]
	_, cachedStart := adapter.byOp[request.OperationID]
	_, retained := adapter.detached[started.SessionID]
	adapter.mu.Unlock()
	if attached || roleAttached || cachedStart || !retained {
		t.Fatalf("dead peer attachment state: attached=%v roleAttached=%v cachedStart=%v retainedResult=%v",
			attached, roleAttached, cachedStart, retained)
	}
	result, err := adapter.Result(context.Background(), ResultRequest{
		OperationID: request.OperationID, SessionID: started.SessionID,
	}, nil)
	if err != nil {
		t.Fatalf("Result after peer EOF: %v", err)
	}
	if !result.Final || result.Content != "fixed ACP response" || result.TurnID == "" {
		t.Fatalf("final output was not retained after peer EOF: %#v", result)
	}
	if _, err := adapter.Start(context.Background(), request, nil); err == nil {
		t.Fatal("Start replayed a retired OperationID after peer EOF")
	} else {
		var operationErr *OperationError
		if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
			t.Fatalf("retired Start replay error = %v; want ambiguous", err)
		}
	}
}

func TestACPAdapterResultReturnsInitialStartPromptOutput(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	request := newACPTestStartRequest("start", "role_execution_1")
	start, err := adapter.Start(context.Background(), request, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result, err := adapter.Result(context.Background(), ResultRequest{
		OperationID: request.OperationID, SessionID: start.SessionID,
	}, nil)
	if err != nil {
		t.Fatalf("Result for initial Start prompt: %v", err)
	}
	if !result.Final || result.Content != "fixed ACP response" {
		t.Fatalf("initial Start result = %#v", result)
	}
}

func TestACPAdapterStopDoesNotWaitForBlockedWrite(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	process := newACPProcess(nil, writer)
	<-process.writeGate // Simulate a concurrent write holding the transport gate.
	session := &acpSession{
		roleExecutionID: "role_execution_1",
		sessionID:       "session_1",
		process:         process,
	}
	adapter := &ACPAdapter{
		byRole: map[string]*acpSession{session.roleExecutionID: session},
		byID:   map[string]*acpSession{session.sessionID: session},
		byOp:   make(map[string]StartResult),
	}
	started := time.Now()
	_, err := adapter.Stop(context.Background(), StopRequest{
		OperationID: "operation_stop_1", SessionID: session.sessionID,
	}, nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
		t.Fatalf("Stop error = %v, want ambiguous outcome", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("Stop waited for blocked transport write: %s", elapsed)
	}
	if !session.stopping.Load() || adapter.byID[session.sessionID] != session ||
		adapter.byRole[session.roleExecutionID] != session {
		t.Fatal("Stop released RoleExecution ownership before process exit was confirmed")
	}
}

func TestACPAdapterCloseReapsCLIWhenDescendantKeepsStdoutOpen(t *testing.T) {
	for _, waitForTracker := range []bool{false, true} {
		t.Run(strconv.FormatBool(waitForTracker), func(t *testing.T) {
			t.Setenv("TAXION_ACP_HELPER", "1;exit=exit")
			adapter := newACPTestAdapter(t)
			request := newACPTestStartRequest("exit", "role_execution_pipe")
			if _, err := adapter.Start(context.Background(), request, nil); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if waitForTracker {
				deadline := time.Now().Add(4 * time.Second)
				for {
					adapter.mu.Lock()
					tracked := len(adapter.processes)
					adapter.mu.Unlock()
					if tracked == 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("process tracker did not finish")
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			started := time.Now()
			for i := 0; i < 2; i++ {
				if err := adapter.Close(); !errors.Is(err, errACPOutputUnconfirmed) {
					t.Fatalf("Close #%d accepted stdout that remained open: %v", i+1, err)
				}
			}
			if elapsed := time.Since(started); elapsed > 1750*time.Millisecond {
				t.Fatalf("Close waited for descendant-held stdout: %s", elapsed)
			}
		})
	}
}

func TestACPAdapterStopDoesNotWaitForAnotherRoleStartNegotiation(t *testing.T) {
	signalFile, err := os.CreateTemp(t.TempDir(), "acp-init-signal-")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	signalPath := signalFile.Name()
	if err := signalFile.Close(); err != nil {
		t.Fatalf("Close signal file: %v", err)
	}
	t.Setenv("TAXION_ACP_HELPER", "1;delay-initialize=700;signal="+signalPath)
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	defer adapter.Close()
	first := newACPTestStartRequest("first", "role_execution_first")
	started, err := adapter.Start(context.Background(), first, nil)
	if err != nil {
		t.Fatalf("Start first role: %v", err)
	}
	second := newACPTestStartRequest("second", "role_execution_second")
	second.OperationID = "operation_start_2"
	secondDone := make(chan struct {
		result StartResult
		err    error
	}, 1)
	go func() {
		result, startErr := adapter.Start(context.Background(), second, nil)
		secondDone <- struct {
			result StartResult
			err    error
		}{result: result, err: startErr}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, readErr := os.ReadFile(signalPath)
		if readErr == nil && strings.Count(string(data), "initialize\n") >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second ACP peer did not enter initialize negotiation")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stopStarted := time.Now()
	_, stopErr := adapter.Stop(context.Background(), StopRequest{
		OperationID: "operation_stop_first", SessionID: started.SessionID,
	}, nil)
	if stopErr == nil {
		t.Fatal("Stop unexpectedly claimed quiescence")
	}
	if elapsed := time.Since(stopStarted); elapsed > 500*time.Millisecond {
		t.Fatalf("Stop blocked behind another role's Start negotiation: %s", elapsed)
	}
	select {
	case outcome := <-secondDone:
		if outcome.err != nil {
			t.Fatalf("second Start failed after negotiation: %v", outcome.err)
		}
		if outcome.result.OperationID != second.OperationID {
			t.Fatalf("second Start result operation = %q, want %q", outcome.result.OperationID, second.OperationID)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("second Start did not finish")
	}
}

func TestACPAdapterKeepsOperationIDReservedUntilInitialPromptCompletes(t *testing.T) {
	signalFile, err := os.CreateTemp(t.TempDir(), "acp-prompt-signal-")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	signalPath := signalFile.Name()
	if err := signalFile.Close(); err != nil {
		t.Fatalf("Close signal file: %v", err)
	}
	t.Setenv("TAXION_ACP_HELPER", "1;block=blocked-start;quiet-block=1;signal="+signalPath)
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}
	first := newACPTestStartRequest("blocked-start", "role_execution_first")
	firstDone := make(chan error, 1)
	go func() {
		_, startErr := adapter.Start(context.Background(), first, nil)
		firstDone <- startErr
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, readErr := os.ReadFile(signalPath)
		if readErr == nil && strings.Contains(string(data), "prompt\n") {
			break
		}
		if time.Now().After(deadline) {
			_ = adapter.Close()
			t.Fatal("initial prompt did not reach the blocked fake peer")
		}
		time.Sleep(5 * time.Millisecond)
	}
	second := newACPTestStartRequest("second", "role_execution_second")
	_, err = adapter.Start(context.Background(), second, nil)
	var operationErr *OperationError
	if !errors.As(err, &operationErr) || operationErr.Class != FailureAmbiguous {
		_ = adapter.Close()
		t.Fatalf("duplicate in-flight OperationID error = %v, want ambiguous", err)
	}
	negotiationDeadline := time.Now().Add(250 * time.Millisecond)
	for {
		data, readErr := os.ReadFile(signalPath)
		if readErr != nil {
			_ = adapter.Close()
			t.Fatalf("ReadFile signal: %v", readErr)
		}
		if strings.Count(string(data), "initialize\n") != 1 {
			_ = adapter.Close()
			t.Fatalf("duplicate in-flight OperationID started another ACP peer: %q", string(data))
		}
		if time.Now().After(negotiationDeadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := adapter.Close(); err != nil && !errors.Is(err, errACPProcessTerminated) {
		t.Fatalf("Close: %v", err)
	}
	select {
	case startErr := <-firstDone:
		if startErr == nil {
			t.Fatal("blocked Start unexpectedly succeeded after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Start did not finish after Close")
	}
}

func TestACPAdapterInitialSendRejectsDetachedSessionInstance(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	first := newACPTestStartRequest("first", "role_execution_first")
	started, err := adapter.Start(context.Background(), first, nil)
	if err != nil {
		t.Fatalf("Start first session: %v", err)
	}
	adapter.mu.Lock()
	firstSession := adapter.byID[started.SessionID]
	adapter.mu.Unlock()
	if firstSession == nil {
		t.Fatal("first Session was not registered")
	}
	_, _ = adapter.Stop(context.Background(), StopRequest{
		OperationID: "operation_stop_first", SessionID: started.SessionID,
	}, nil)
	retireDeadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		_, stillRegistered := adapter.byID[started.SessionID]
		adapter.mu.Unlock()
		if !stillRegistered {
			break
		}
		if time.Now().After(retireDeadline) {
			t.Fatal("first ACP session was not retired after Stop")
		}
		time.Sleep(time.Millisecond)
	}
	second := newACPTestStartRequest("second", "role_execution_second")
	second.OperationID = "operation_start_2"
	if _, err := adapter.Start(context.Background(), second, nil); err != nil {
		t.Fatalf("Start replacement session: %v", err)
	}
	staleTurn := TurnRequest{
		OperationID: "operation_stale_turn", TurnID: "turn_stale",
		SessionID: firstSession.sessionID, Prompt: "must not be sent",
		PromptSHA256: sha256Hex("must not be sent"),
		Deadline:     time.Now().Add(time.Second),
	}
	if _, err := adapter.send(context.Background(), firstSession, staleTurn, nil); err == nil {
		t.Fatal("stale session instance was allowed to send through its replacement")
	}
}

func TestACPAdapterRejectsTaskExecutionBeforeStartingProcess(t *testing.T) {
	adapter := newACPTestAdapter(t)
	defer adapter.Close()
	request := newACPTestStartRequest("task", "role_execution_task")
	request.TaskID = "task_1"
	request.ExecutionPermissionID = "permission_1"
	request.WorktreeAssignmentID = "worktree_1"
	request.WorktreePath = t.TempDir()
	if _, err := adapter.Start(context.Background(), request, nil); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("Task Start error = %v, want unsupported capability", err)
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if len(adapter.processes) != 0 {
		t.Fatal("Task Start launched a process")
	}
}

func TestACPProcessWakesReaderWhenTurnConsumerExitsWithFullQueue(t *testing.T) {
	process := newACPProcess(nil, &acpTestWriter{})
	process.closing.Store(true)
	process.beginUpdateConsumer()
	notification := `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk"}}}` + "\n"
	go process.read(strings.NewReader(strings.Repeat(notification, cap(process.updates)+1)))
	deadline := time.Now().Add(time.Second)
	for len(process.updates) < cap(process.updates) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(process.updates) != cap(process.updates) {
		t.Fatalf("reader queued %d updates, want %d", len(process.updates), cap(process.updates))
	}
	if err := process.endUpdateConsumer(); err == nil {
		t.Fatal("consumer exit with unprocessed agent output was not rejected")
	}
	select {
	case <-process.readerDone:
	case <-time.After(time.Second):
		t.Fatal("reader remained blocked after its active consumer exited")
	}
}

func TestACPProcessBoundsQueuedUpdateBytes(t *testing.T) {
	process := newACPProcess(nil, &acpTestWriter{})
	process.closing.Store(true)
	process.beginUpdateConsumer()
	chunk := strings.Repeat("x", 2*1024*1024)
	notification := `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + chunk + `"}}}}` + "\n"
	frameBytes := int64(len(strings.TrimSuffix(notification, "\n")))
	frameCount := int(maxACPQueuedUpdateBytes/frameBytes) + 1
	go process.read(strings.NewReader(strings.Repeat(notification, frameCount)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if len(process.updates) == frameCount-1 {
			break
		}
		select {
		case <-process.readerDone:
			t.Fatal("reader completed instead of blocking at the queued-byte limit")
		case <-ctx.Done():
			process.updateMu.Lock()
			queuedBytes := process.updateBytes
			process.updateMu.Unlock()
			t.Fatalf("reader did not fill queue to byte limit: queued=%d bytes=%d", len(process.updates), queuedBytes)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	process.updateMu.Lock()
	queuedBytes := process.updateBytes
	process.updateMu.Unlock()
	if queuedBytes < maxACPQueuedUpdateBytes-frameBytes {
		t.Fatalf("queued bytes = %d, want queue near %d-byte limit", queuedBytes, maxACPQueuedUpdateBytes)
	}
	select {
	case <-process.readerDone:
		t.Fatal("reader did not block while queued bytes were at the limit")
	default:
	}
	updates := 0
	if err := process.drainUpdates(ctx, func(json.RawMessage) error {
		updates++
		return nil
	}); err != nil {
		t.Fatalf("release queued updates: %v", err)
	}
	select {
	case <-process.readerDone:
	case <-ctx.Done():
		t.Fatal("reader did not resume after queued bytes were released")
	}
	if err := process.drainUpdates(ctx, func(json.RawMessage) error {
		updates++
		return nil
	}); err != nil {
		t.Fatalf("final drainUpdates: %v", err)
	}
	if updates != frameCount {
		t.Fatalf("drained %d updates, want %d", updates, frameCount)
	}
	if process.updateBytes != 0 {
		t.Fatalf("queued bytes after drain = %d, want 0", process.updateBytes)
	}
	if err := process.endUpdateConsumer(); err != nil {
		t.Fatalf("endUpdateConsumer: %v", err)
	}
}

func TestACPProcessNotificationDrainHonorsDeadline(t *testing.T) {
	process := newACPProcess(nil, &acpTestWriter{})
	update := json.RawMessage(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk"}}}`)
	for i := 0; i < 32; i++ {
		process.updates <- update
		process.updateBytes += int64(len(update))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	err := process.drainUpdates(ctx, func(json.RawMessage) error {
		time.Sleep(10 * time.Millisecond)
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drainUpdates error = %v, want deadline exceeded", err)
	}
}

type acpTestProcessCloser struct {
	done chan struct{}
}

func (w *acpTestProcessCloser) Write(data []byte) (int, error) {
	return len(data), nil
}

func (w *acpTestProcessCloser) Close() error {
	close(w.done)
	return nil
}

func TestACPAdapterConcurrentCloseReapsLateTrackedProcess(t *testing.T) {
	adapter := newACPTestAdapter(t)
	reservation := &acpStartReservation{cancel: func() {}, done: make(chan struct{})}
	adapter.mu.Lock()
	adapter.startingRole["role_execution_late"] = reservation
	adapter.startingOp["operation_late"] = reservation
	adapter.mu.Unlock()

	closeResults := make(chan error, 2)
	go func() { closeResults <- adapter.Close() }()
	deadline := time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		closeStarted := adapter.closeDone != nil
		adapter.mu.Unlock()
		if closeStarted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first Close did not begin")
		}
		time.Sleep(time.Millisecond)
	}

	process := newACPProcess(nil, &acpTestWriter{})
	process.stdin = &acpTestProcessCloser{done: process.done}
	if err := adapter.trackProcess(process); err == nil {
		t.Fatal("late process was accepted after adapter Close")
	}
	go func() { closeResults <- adapter.Close() }()
	adapter.releaseStartReservation("role_execution_late", "operation_late", reservation)
	close(reservation.done)

	for i := 0; i < 2; i++ {
		if closeErr := <-closeResults; closeErr != nil {
			t.Fatalf("concurrent Close %d: %v", i+1, closeErr)
		}
	}
	select {
	case <-process.done:
	default:
		t.Fatal("Close returned before the late-tracked process exited")
	}
	deadline = time.Now().Add(time.Second)
	for {
		adapter.mu.Lock()
		remaining := len(adapter.processes)
		reservations := len(adapter.startingRole) + len(adapter.startingOp)
		adapter.mu.Unlock()
		if remaining == 0 && reservations == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Close left processes=%d reservations=%d", remaining, reservations)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestACPAdapterCloseTracksDetachedProcesses(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1")
	adapter := newACPTestAdapter(t)
	started, err := adapter.Start(context.Background(), newACPTestStartRequest("detach", "role_execution_detached"), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	adapter.mu.Lock()
	session := adapter.byID[started.SessionID]
	adapter.mu.Unlock()
	if session == nil {
		t.Fatal("Session was not registered")
	}
	process := session.process
	adapter.detachSession(session)
	adapter.mu.Lock()
	_, tracked := adapter.processes[process]
	adapter.mu.Unlock()
	if !tracked {
		t.Fatal("detached ACP process was removed from the adapter process registry")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close detached process: %v", err)
	}
	select {
	case <-process.done:
	case <-time.After(time.Second):
		t.Fatal("Close returned before the detached CLI process exited")
	}
}

func TestACPAdapterBoundsResultRetentionAndPreservesOperationTombstones(t *testing.T) {
	adapter := &ACPAdapter{
		byID:                  make(map[string]*acpSession),
		detached:              make(map[string]*acpSession),
		retiredOps:            map[string]struct{}{"start_retired": {}},
		resultCache:           make(map[string]acpResultCacheEntry),
		resultCacheLimit:      5,
		resultCacheEntryLimit: 2,
		resultRetention:       time.Minute,
	}
	first := &acpSession{
		sessionID: "session_first", turns: make(map[string]TurnResult),
		turnStoredAt: make(map[string]time.Time), retiredTurns: make(map[string]struct{}),
	}
	second := &acpSession{
		sessionID: "session_second", turns: make(map[string]TurnResult),
		turnStoredAt: make(map[string]time.Time), retiredTurns: make(map[string]struct{}),
	}
	adapter.detached[first.sessionID] = first
	adapter.detached[second.sessionID] = second

	adapter.cacheTurnResult(first, TurnResult{
		OperationID: "operation_first", SessionID: first.sessionID, TurnID: "turn_first",
		Status: "COMPLETED", Output: "1234",
	})
	adapter.cacheTurnResult(second, TurnResult{
		OperationID: "operation_second", SessionID: second.sessionID, TurnID: "turn_second",
		Status: "COMPLETED", Output: "5678",
	})
	if adapter.resultCacheBytes > adapter.resultCacheLimit || len(adapter.resultCache) != 1 {
		t.Fatalf("adapter result cache exceeded its budget: bytes=%d entries=%d", adapter.resultCacheBytes, len(adapter.resultCache))
	}
	if _, found := first.turns["operation_first"]; found {
		t.Fatal("oldest output was not evicted")
	}
	if _, found := first.retiredTurns["operation_first"]; !found {
		t.Fatal("evicting output also removed the operation tombstone")
	}
	if _, found := adapter.retiredOps["start_retired"]; !found {
		t.Fatal("result eviction removed a retired Start tombstone")
	}
	if _, err := adapter.Result(context.Background(), ResultRequest{
		OperationID: "operation_first", SessionID: first.sessionID, TurnID: "turn_first",
	}, nil); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("evicted Result error = %v, want ErrUnsupportedCapability", err)
	}
	result, err := adapter.Result(context.Background(), ResultRequest{
		OperationID: "operation_second", SessionID: second.sessionID, TurnID: "turn_second",
	}, nil)
	if err != nil || result.Content != "5678" || !result.Final {
		t.Fatalf("recent Result was not retained: %#v err=%v", result, err)
	}

	key := acpResultCacheKey(second.sessionID, "operation_second")
	adapter.mu.Lock()
	entry := adapter.resultCache[key]
	entry.storedAt = time.Now().Add(-2 * time.Minute)
	adapter.resultCache[key] = entry
	second.mu.Lock()
	second.turnStoredAt["operation_second"] = entry.storedAt
	second.mu.Unlock()
	adapter.mu.Unlock()
	if _, err := adapter.Result(context.Background(), ResultRequest{
		OperationID: "operation_second", SessionID: second.sessionID, TurnID: "turn_second",
	}, nil); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("expired Result error = %v, want ErrUnsupportedCapability", err)
	}
	if _, found := second.retiredTurns["operation_second"]; !found {
		t.Fatal("expiry removed the operation tombstone")
	}
}

func TestACPAdapterDoesNotClaimReadOnlyEnforcement(t *testing.T) {
	identity := Identity{
		ProviderID: "copilot", AccountID: "test-account", SDKVersion: "acp-v1",
		ConfigurationSHA256: strings.Repeat("a", 64),
	}
	adapter := &ACPAdapter{config: ACPConfig{Identity: identity}}
	capabilities, err := adapter.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if err := capabilities.Validate(identity); err != nil {
		t.Fatalf("Validate capabilities: %v", err)
	}
	if capabilities.Has(CapabilityReadOnlyContextEnforcement) {
		t.Fatal("denying ACP tool requests does not enforce a read-only environment")
	}
	for _, capability := range []Capability{
		CapabilityStartIdempotency, CapabilityStartLookup, CapabilitySendIdempotency,
		CapabilitySendLookup, CapabilitySessionReattach, CapabilityEventReplay,
		CapabilityStopProof, CapabilityFinalOutput,
	} {
		if capabilities.Has(capability) {
			t.Fatalf("ACP adapter declared unverified capability %q", capability)
		}
	}
}

func TestACPAdapterPreservesPrivateConfiguredHomeDirectory(t *testing.T) {
	t.Setenv("TAXION_ACP_HELPER", "1;isolated=1")
	t.Setenv("GH_TOKEN", "synthetic-host-token")
	profile := filepath.Join(t.TempDir(), "copilot-profile")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), HomeDirectory: profile, Identity: testIdentity(),
		Environment: []string{"TAXION_ACP_HELPER"},
	})
	if err != nil {
		t.Fatalf("NewACPAdapter: %v", err)
	}

	info, err := os.Stat(profile)
	if err != nil {
		t.Fatalf("stat profile: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatalf("profile permissions = %o, want 700", info.Mode().Perm())
	}
	if err := os.MkdirAll(filepath.Join(profile, ".copilot"), 0700); err != nil {
		t.Fatalf("create profile data: %v", err)
	}
	credentialFile := filepath.Join(profile, ".copilot", "config.json")
	if err := os.WriteFile(credentialFile, []byte("local-test-profile"), 0600); err != nil {
		t.Fatalf("write profile data: %v", err)
	}
	if _, err := adapter.Start(context.Background(), newACPTestStartRequest("home", "role_execution_home"), nil); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(credentialFile); err != nil {
		t.Fatalf("persistent profile data was removed: %v", err)
	}
}

func TestACPAdapterInheritsNormalProfile(t *testing.T) {
	profile := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
		value := filepath.Join(profile, name)
		t.Setenv(name, value)
		t.Setenv("TAXION_TEST_EXPECT_"+name, value)
	}
	t.Setenv("GITHUB_TOKEN", "synthetic-inherited-token")
	t.Setenv("TAXION_ACP_HELPER", "1;normal-profile=1")
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), Identity: testIdentity(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if _, err := adapter.Start(context.Background(), newACPTestStartRequest("normal", "role_execution_normal"), nil); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(profile)
	if err != nil || len(entries) != 0 {
		t.Fatalf("normal profile was modified: %v", err)
	}
}

func TestACPAdapterPreservesConfiguredHomePermissions(t *testing.T) {
	profile := t.TempDir()
	if err := os.Chmod(profile, 0755); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(profile)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: t.TempDir(), HomeDirectory: profile, Identity: testIdentity(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	after, err := os.Stat(profile)
	if err != nil || after.Mode().Perm() != before.Mode().Perm() {
		t.Fatal("explicit profile permissions were changed")
	}
}

func TestACPAdapterSetsWindowsHomeVariables(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows profile environment")
	}
	t.Setenv("TAXION_ACP_HELPER", "1;windows-home=1")
	adapter := newACPTestAdapter(t)
	if _, err := adapter.Start(context.Background(), newACPTestStartRequest("home", "role_execution_home"), nil); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestACPAdapterRejectsSymlinkHomeDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(root, "profile")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := NewACPAdapter(ACPConfig{
		Command: os.Args[0], Args: []string{"-test.run=TestACPHelperProcess"},
		WorkingDirectory: root, HomeDirectory: link, Identity: testIdentity(),
	})
	if err == nil {
		t.Fatal("NewACPAdapter accepted a symlink home directory")
	}
}
