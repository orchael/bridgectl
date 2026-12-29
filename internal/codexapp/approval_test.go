package codexapp

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestApprovalIdentityBindsCompleteRequest(t *testing.T) {
	base := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Command: "python -c 'print(1)'", Cwd: "/repo", AvailableDecisions: []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"cancel"`)}}
	env := envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: mustJSON(base)}
	first := approvalPending(env, base)
	if first == nil || first.ID == "" {
		t.Fatal(first)
	}
	changed := base
	changed.Command = "python -c 'print(2)'"
	env.Params = mustJSON(changed)
	if second := approvalPending(env, changed); second == nil || second.ID == first.ID {
		t.Fatalf("modified command retained approval identity: %+v", second)
	}
	changed = base
	changed.Cwd = "/other"
	env.Params = mustJSON(changed)
	if second := approvalPending(env, changed); second == nil || second.ID == first.ID {
		t.Fatalf("modified cwd retained approval identity: %+v", second)
	}
}

func TestExactApprovalReviewBoundaryAndReasons(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	base := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Cwd: "/synthetic/repo",
		Command: strings.Repeat("printf 'synthetic'\n", 180), AvailableDecisions: []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"cancel"`)}}
	for _, tc := range []struct {
		name, reason string
		change       func(*commandApprovalParams)
		raw          string
	}{
		{name: "complete long review"},
		{name: "command at byte limit", change: func(p *commandApprovalParams) { p.Command = strings.Repeat("x", 8192) }},
		{name: "decline offered", change: func(p *commandApprovalParams) {
			p.AvailableDecisions = []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"decline"`)}
		}},
		{name: "known empty scope", change: func(p *commandApprovalParams) { p.CommandActions = json.RawMessage(`[]`) }},
		{name: "whitespace empty actions", change: func(p *commandApprovalParams) { p.CommandActions = json.RawMessage(`[ ]`) }},
		{name: "newline empty amendment", change: func(p *commandApprovalParams) { p.ProposedAmendment = json.RawMessage("[\n]") }},
		{name: "unknown command action", reason: "invalid_command_actions", change: func(p *commandApprovalParams) {
			p.CommandActions = json.RawMessage(`["synthetic action"]`)
		}},
		{name: "escaped secret in action", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.CommandActions = json.RawMessage(`[{"type":"unknown","command":"\u0054OKEN=example-secret"}]`)
		}},
		{name: "escaped control in action", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.CommandActions = json.RawMessage(`[{"type":"unknown","command":"printf\u001b[31m"}]`)
		}},
		{name: "documented policy proposal", change: func(p *commandApprovalParams) {
			p.ProposedAmendment = json.RawMessage(`["printf", "synthetic"]`)
		}},
		{name: "escaped secret in proposal", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.ProposedAmendment = json.RawMessage(`["\u0054OKEN=example-secret"]`)
		}},
		{name: "escaped nested secret in proposal", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.ProposedAmendment = json.RawMessage(`["{\"password\":\"example-secret\"}"]`)
		}},
		{name: "invalid policy proposal", reason: "invalid_exec_amendment", change: func(p *commandApprovalParams) {
			p.ProposedAmendment = json.RawMessage(`[{"permission":"all"}]`)
		}},
		{name: "documented decisions without extension", change: func(p *commandApprovalParams) { p.AvailableDecisions = nil }},
		{name: "persistent only", reason: "provider_decision_unavailable", change: func(p *commandApprovalParams) {
			p.AvailableDecisions = []json.RawMessage{json.RawMessage(`"acceptForSession"`)}
		}},
		{name: "unknown offered decision", reason: "provider_decision_unavailable", change: func(p *commandApprovalParams) {
			p.AvailableDecisions = []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"cancel"`), json.RawMessage(`"futureGrant"`)}
		}},
		{name: "redacted command", reason: "redacted_detail", change: func(p *commandApprovalParams) { p.Command += "TOKEN=example-secret" }},
		{name: "redacted justification", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.Reason = "TOKEN=example-secret"
		}},
		{name: "redacted working directory", reason: "redacted_detail", change: func(p *commandApprovalParams) {
			p.Cwd = "/tmp/TOKEN=example-secret"
		}},
		{name: "oversized command", reason: "detail_oversized", change: func(p *commandApprovalParams) { p.Command = strings.Repeat("x", 8193) }},
		{name: "invalid command", reason: "invalid_command", change: func(p *commandApprovalParams) { p.Command += "\x00" }},
		{name: "relative working directory", reason: "invalid_working_directory", change: func(p *commandApprovalParams) { p.Cwd = "relative/repo" }},
		{name: "unknown network", reason: "invalid_network_context", change: func(p *commandApprovalParams) {
			p.Network = json.RawMessage(`{"host":"github.com","protocol":"https","extra":true}`)
		}},
		{name: "additional permissions", reason: "additional_permissions", change: func(p *commandApprovalParams) { p.Permissions = json.RawMessage(`{"network":"all"}`) }},
		{name: "unknown field", reason: "unknown_request_field", raw: `{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","cwd":"/repo","futureScope":"all"}`},
		{name: "duplicate field", reason: "malformed_request", raw: `{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","command":"printf y","cwd":"/repo"}`},
		{name: "mixed-case command collision", reason: "unknown_request_field", raw: `{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","Command":"printf y","cwd":"/repo"}`},
		{name: "deeply nested", reason: "malformed_request", raw: `{"commandActions":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			if tc.change != nil {
				tc.change(&p)
			}
			raw := mustJSON(p)
			if tc.raw != "" {
				raw = json.RawMessage(tc.raw)
			}
			env := envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: raw}
			if got := exactApprovalReason(env, p); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
			if tc.reason == "" && approvalSupported(env, p) {
				t.Fatal("long request became legacy-summary actionable")
			}
		})
	}
	short := base
	short.Command = "printf x"
	env := envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: mustJSON(short)}
	if !approvalSupported(env, short) || exactApprovalReason(env, short) != "" {
		t.Fatal("short legacy approval regressed")
	}
	for _, raw := range []string{
		`{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","cwd":"/repo","Command":"printf y"}`,
		`{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","cwd":"/repo","futureScope":"all"}`,
		`{"threadId":"thread","turnId":"turn","itemId":"item","command":"printf x","cwd":"/repo","command":"printf y"}`,
	} {
		env.Params = json.RawMessage(raw)
		if approvalSupported(env, short) {
			t.Fatalf("ambiguous short legacy approval became actionable: %s", raw)
		}
	}
}

// Codex v0.174.0 sends timing and action metadata, and omits the older
// availableDecisions extension. The proposed amendment is only a suggestion
// for a separate persistent decision; approve_once sends plain "accept".
func TestCodex174LongCommandApprovalShape(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	command := "printf '" + strings.Repeat("read-only-marker", 18) + "'"
	raw := mustJSON(map[string]any{
		"threadId": "thread", "turnId": "turn", "itemId": "item", "command": command, "cwd": "/workspace",
		"startedAtMs": int64(1798416000000), "kind": "command", "approvalId": nil, "environmentId": nil,
		"commandActions":              []map[string]string{{"type": "unknown", "command": command}},
		"proposedExecpolicyAmendment": []string{"printf", "read-only-marker"},
		"networkApprovalContext":      nil, "additionalPermissions": nil, "proposedNetworkPolicyAmendments": nil,
	})
	var p commandApprovalParams
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	env := envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: raw}
	if got := exactApprovalReason(env, p); got != "" {
		t.Fatalf("documented command approval rejected: %s", got)
	}
	client := &ResponseClient{sessionID: "session", state: observerState{pending: approvalPending(env, p)}}
	client.exactApproval = true
	client.captureApprovalLocked(env, p)
	detail := client.GetPendingRequest()
	if detail == nil || detail.Command != command || detail.WorkingDirectory != "/workspace" ||
		len(detail.AvailableDecisions) != 2 || !strings.Contains(detail.PermissionScope, "proposedExecpolicyAmendment") ||
		!strings.Contains(detail.PermissionScope, "commandActions") || client.rejectDecision != "decline" {
		t.Fatalf("incomplete documented approval review: %+v", detail)
	}
	for _, tc := range []struct {
		name, key string
		value     any
	}{
		{"stdin callback", "kind", "writeStdin"},
		{"human checkpoint", "kind", "humanCommand"},
		{"distinct callback", "approvalId", "callback"},
		{"other environment", "environmentId", "remote"},
		{"network amendment", "proposedNetworkPolicyAmendments", []map[string]string{{"host": "example.com", "action": "allow"}}},
		{"unknown action", "commandActions", []map[string]string{{"type": "future", "command": command}}},
		{"invalid timestamp", "startedAtMs", "yesterday"},
		{"unknown extension", "futurePermission", "all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var changed map[string]any
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			changed[tc.key] = tc.value
			modified := mustJSON(changed)
			var parsed commandApprovalParams
			if err := json.Unmarshal(modified, &parsed); err != nil {
				t.Fatal(err)
			}
			env.Params = modified
			if got := exactApprovalReason(env, parsed); got == "" {
				t.Fatal("unsupported request became actionable")
			}
		})
	}
}

func TestEmptyNetworkProposalsExactOnly(t *testing.T) {
	p := commandApprovalParams{ThreadID: "t", TurnID: "u", ItemID: "i", Command: "printf ok", Cwd: "/repo",
		NetworkAmendments: json.RawMessage("[]")}
	env := envelope{ID: mustJSON(42), Method: methodItemCommandExecApproval, Params: mustJSON(p)}
	if approvalSupported(env, p) || exactApprovalReason(env, p) != "" {
		t.Fatal("empty network proposals should be accepted only for exact review")
	}
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	p.Command = "printf " + strings.Repeat("x", 269)
	env.Params = mustJSON(p)
	if exactApprovalReason(env, p) != "experimental_disabled" {
		t.Fatal("empty proposals bypassed the long command gate")
	}
}

func TestCodex174ScopeDiagnostics(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	command := "printf " + strings.Repeat("x", 269)
	for _, tc := range []struct{ key, value, want string }{
		{"proposedNetworkPolicyAmendments", "[]", ""},
		{"proposedNetworkPolicyAmendments", "[ ]", ""},
		{"proposedNetworkPolicyAmendments", "null", ""},
		{"proposedNetworkPolicyAmendments", "[null]", "network_amendments_present"},
		{"proposedNetworkPolicyAmendments", `[{"host":"example.org","action":"deny"}]`, "network_amendments_present"},
		{"proposedNetworkPolicyAmendments", "{}", "invalid_network_amendments"},
		{"kind", `"command"`, ""},
		{"kind", `"writeStdin"`, "unsupported_approval_kind"},
		{"kind", `"humanCommand"`, "unsupported_approval_kind"},
		{"kind", `"private-marker"`, "unsupported_approval_kind"},
		{"kind", "null", "invalid_approval_kind"},
		{"approvalId", `"private-marker"`, "approval_id_present"},
		{"approvalId", "42", "invalid_approval_id"},
		{"environmentId", `"local"`, "environment_id_present"},
		{"environmentId", "{}", "invalid_environment_id"},
		{"startedAtMs", "null", "invalid_started_at_ms"},
		{"startedAtMs", `"123"`, "invalid_started_at_ms"},
		{"startedAtMs", "0", "invalid_started_at_ms"},
		{"startedAtMs", "1.5", "invalid_started_at_ms"},
		{"commandActions", `[{"type":"unknown","command":"printf","extra":null}]`, "invalid_command_actions"},
		{"proposedExecpolicyAmendment", `["printf",null]`, "invalid_exec_amendment"},
		{"additionalPermissions", "{}", "additional_permissions"},
		{"networkApprovalContext", "{}", "invalid_network_context"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			fields := map[string]any{
				"command": command, "cwd": "/repo", "threadId": "t", "turnId": "u", "itemId": "i",
				"startedAtMs": int64(1798416000000), "proposedNetworkPolicyAmendments": []any{},
				"commandActions":              []map[string]string{{"type": "unknown", "command": command}},
				"proposedExecpolicyAmendment": []string{"printf", "synthetic"},
			}
			fields[tc.key] = json.RawMessage(tc.value)
			env := envelope{ID: mustJSON(42), Method: methodItemCommandExecApproval, Params: mustJSON(fields)}
			var p commandApprovalParams
			if err := json.Unmarshal(env.Params, &p); err != nil {
				t.Fatal(err)
			}
			if got := exactApprovalReason(env, p); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
			if approvalSupported(env, p) {
				t.Fatal("long command became summary actionable")
			}
		})
	}
}

func TestExactApprovalByteBoundaryAndDefaultGate(t *testing.T) {
	for _, tc := range []struct{ name, command string }{
		{"199 bytes", strings.Repeat("x", 199)},
		{"200 bytes", strings.Repeat("x", 200)},
		{"201 bytes", strings.Repeat("x", 201)},
		{"utf8 beyond 200 bytes", strings.Repeat("界", 68)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Cwd: "/repo", Command: tc.command,
				AvailableDecisions: []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"cancel"`)}}
			env := envelope{ID: json.RawMessage(`7`), Method: methodItemCommandExecApproval, Params: mustJSON(p)}
			if approvalSupported(env, p) {
				t.Fatal("long summary became legacy actionable")
			}
			t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
			if reason := exactApprovalReason(env, p); reason != "experimental_disabled" {
				t.Fatalf("default-off reason = %q", reason)
			}
			pending := approvalPending(env, p)
			client := &ResponseClient{sessionID: "session", activeTaskID: "task", activePromptID: "prompt", turnID: "turn", state: observerState{pending: pending}}
			client.approvalReason = exactApprovalReason(env, p)
			client.exactApproval = client.approvalReason == ""
			client.captureApprovalLocked(env, p)
			if detail := client.GetPendingRequest(); detail == nil || detail.ReasonCode != "experimental_disabled" || len(detail.AvailableDecisions) != 0 {
				t.Fatalf("default-off request offered a decision: %+v", detail)
			}
			t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
			if reason := exactApprovalReason(env, p); reason != "" {
				t.Fatalf("opted-in reason = %q", reason)
			}
			client.approvalReason = ""
			client.exactApproval = true
			client.captureApprovalLocked(env, p)
			detail := client.GetPendingRequest()
			if detail == nil || detail.Command != tc.command || detail.WorkingDirectory != p.Cwd || detail.PermissionScope == "" ||
				len(detail.AvailableDecisions) != 2 || detail.AvailableDecisions[0] != "approve_once" || detail.AvailableDecisions[1] != "reject" ||
				detail.ID != pending.ID || detail.Revision != 1 || detail.Digest != requestDigest(env) {
				t.Fatalf("incomplete exact request: %+v", detail)
			}
		})
	}
}

// MAR-66: decisions are bound to a specific RPC, never PTY input or an item
// that may have more than one approval request during its lifetime.
func TestProxyStructuredApproval(t *testing.T) {
	for _, kind := range []string{"accept", "cancel", "foreign", "resolved", "network", "network-extra", "network-badhost", "permissions", "long", "long-safe", "long-no-decisions", "long-reject-implicit", "long-reject-cancel", "long-reject-decline", "long-reject-both-cancel-last", "long-reject-both-decline-last", "long-redacted", "long-unknown-scope", "long-oversized", "restricted", "local", "racing", "racing-after-resolve", "racing-after-next"} {
		t.Run(kind, func(t *testing.T) {
			exactReject := strings.HasPrefix(kind, "long-reject-")
			if kind == "long-safe" || kind == "long-no-decisions" || exactReject {
				t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server := newFakeAppServer(t)
			endpoint, client, err := Proxy(ctx, server.wsURL())
			if err != nil {
				t.Fatal(err)
			}
			events := make(chan bridge.AgentEvent, 16)
			if kind == "accept" || exactReject {
				client.SetEventSink(func(event bridge.AgentEvent) error { events <- event; return nil })
			}
			tui, _, err := websocket.Dial(ctx, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tui.CloseNow() }()
			upstream := server.acceptConn(t)
			defer func() { _ = upstream.CloseNow() }()
			forward := func(env envelope) { t.Helper(); serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
			serverSend(t, tui, envelope{ID: json.RawMessage(`1`), Method: "thread/start"})
			serverReadEnvelope(t, upstream)
			forward(envelope{ID: json.RawMessage(`1`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]any{"type": "idle"}}})})
			<-client.Updates
			forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}}}))
			<-client.Updates
			p := map[string]any{"threadId": "owner", "turnId": "turn", "itemId": "item", "command": "printf BLUE", "cwd": "/tmp"}
			switch kind {
			case "accept":
				p["command"] = "curl -u alice:password https://example.invalid"
			case "foreign":
				p["threadId"] = "other"
			case "network":
				p["networkApprovalContext"] = map[string]any{"host": "github.com", "protocol": "https"}
			case "network-extra":
				p["networkApprovalContext"] = map[string]any{"host": "github.com", "protocol": "https", "scope": "all"}
			case "network-badhost":
				p["networkApprovalContext"] = map[string]any{"host": "evil.com\nRun once", "protocol": "https"}
			case "permissions":
				p["additionalPermissions"] = map[string]any{"network": map[string]any{"enabled": true}}
			case "long":
				p["command"] = string(make([]byte, 600))
			case "long-safe":
				p["command"] = strings.Repeat("printf 'synthetic'\n", 180)
				p["availableDecisions"] = []string{"accept", "cancel"}
			case "long-no-decisions":
				p["command"] = strings.Repeat("printf 'synthetic'\n", 180)
				p["startedAtMs"] = int64(1798416000000)
				p["kind"] = "command"
				p["commandActions"] = []map[string]string{{"type": "unknown", "command": p["command"].(string)}}
				p["proposedExecpolicyAmendment"] = []string{"printf", "synthetic"}
			case "long-reject-implicit", "long-reject-cancel", "long-reject-decline", "long-reject-both-cancel-last", "long-reject-both-decline-last":
				p["command"] = strings.Repeat("printf 'synthetic'\n", 180)
				switch kind {
				case "long-reject-cancel":
					p["availableDecisions"] = []string{"accept", "cancel"}
				case "long-reject-decline":
					p["availableDecisions"] = []string{"accept", "decline"}
				case "long-reject-both-cancel-last":
					p["availableDecisions"] = []string{"accept", "decline", "cancel"}
				case "long-reject-both-decline-last":
					p["availableDecisions"] = []string{"accept", "cancel", "decline"}
				}
			case "long-redacted":
				p["command"] = strings.Repeat("printf 'synthetic'\n", 180) + "TOKEN=example-secret"
				p["availableDecisions"] = []string{"accept", "cancel"}
			case "long-unknown-scope":
				p["command"] = strings.Repeat("printf 'synthetic'\n", 180)
				p["additionalPermissions"] = map[string]any{"network": "all"}
				p["availableDecisions"] = []string{"accept", "cancel"}
			case "long-oversized":
				p["command"] = strings.Repeat("x", 17000)
				p["availableDecisions"] = []string{"accept", "cancel"}
			case "restricted":
				p["availableDecisions"] = []string{"cancel"}
			}
			if kind == "long-safe" || kind == "long-no-decisions" || exactReject {
				// The fake TCP server cannot supply Linux peer credentials.
				// Install only the synthetic evidence inside this test.
				client.mu.Lock()
				fixtureOwner(client)
				if kind == "long-safe" {
					fixtureAwaitTurn(client)
					p["proposedExecpolicyAmendment"] = []string{"printf", "synthetic"}
					p["availableDecisions"] = []any{"accept", map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": p["proposedExecpolicyAmendment"]}}, "cancel"}
				}
				client.mu.Unlock()
				p["environmentId"] = "local"
				p["startedAtMs"] = int64(1798416000000)
			}
			forward(envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: mustJSON(p)})
			if kind == "foreign" {
				client.mu.Lock()
				pending := client.state.pending
				client.mu.Unlock()
				if pending != nil {
					t.Fatal("foreign approval polluted session")
				}
				return
			}
			update := <-client.Updates
			capable := kind == "accept" || kind == "cancel" || kind == "resolved" || kind == "local" || kind == "racing" || kind == "racing-after-resolve" || kind == "racing-after-next" || kind == "network"
			if update.Pending == nil || update.Evidence.Capability.StructuredApprovalSupported != capable {
				t.Fatalf("bad capability: %+v", update)
			}
			if kind == "long-safe" {
				if early := client.GetPendingRequest(); early == nil || early.ReasonCode != "executor_turn_unverified" || len(early.AvailableDecisions) != 0 {
					t.Fatal("approval available before turn acknowledgement")
				}
				serverSend(t, upstream, fixtureTurnReply())
				forward(notif("test/barrier", map[string]string{}))
			}
			if kind == "long-safe" || kind == "long-no-decisions" || exactReject {
				detail := client.GetPendingRequest()
				if len(update.Pending.Summary) > summaryCap || detail == nil || detail.Command != p["command"] || detail.WorkingDirectory != "/tmp" || detail.PermissionScope == "" || len(detail.AvailableDecisions) != 2 {
					t.Fatalf("incomplete exact review: pending=%+v detail=%+v", update.Pending, detail)
				}
				if err := client.Decide(ctx, update.Pending.ID, "accept"); err == nil {
					t.Fatal("long command accepted through summary-only response")
				}
				if err := client.DecideExact(ctx, detail.ID, detail.Revision, "stale", "approve_once"); err == nil {
					t.Fatal("stale digest accepted")
				}
				if err := client.DecideExact(ctx, detail.ID, detail.Revision+1, detail.Digest, "approve_once"); err == nil {
					t.Fatal("stale revision accepted")
				}
			}
			if kind == "long-redacted" || kind == "long-unknown-scope" || kind == "long-oversized" {
				detail := client.GetPendingRequest()
				if detail == nil || len(detail.AvailableDecisions) != 0 {
					t.Fatalf("rejected exact request offered decisions: %+v", detail)
				}
				if err := client.DecideExact(ctx, detail.ID, detail.Revision, detail.Digest, "approve_once"); err == nil {
					t.Fatal("rejected exact request accepted")
				}
				client.mu.Lock()
				submitted := client.submitted || client.remoteSubmitted || len(client.answered) != 0
				client.mu.Unlock()
				if submitted {
					t.Fatal("rejected exact request wrote a provider response")
				}
				return
			}
			if kind == "accept" {
				found := false
				for len(events) > 0 {
					event := <-events
					if event.Type == "approval.requested" {
						found = true
						if len(event.Payload) != 0 {
							t.Fatalf("pending command persisted in event: %+v", event)
						}
					}
				}
				if !found {
					t.Fatal("missing approval event")
				}
			}
			id := update.Pending.ID
			if err := client.Decide(ctx, "stale", "accept"); err == nil {
				t.Fatal("stale accepted")
			}
			if err := client.Decide(ctx, id, "acceptForSession"); err == nil {
				t.Fatal("persistent grant accepted")
			}
			if kind == "resolved" {
				forward(notif("serverRequest/resolved", map[string]any{"threadId": "owner", "requestId": 42}))
			}
			if kind == "local" {
				serverSend(t, tui, envelope{ID: json.RawMessage(`42`), Result: mustJSON(map[string]string{"decision": "cancel"})})
				serverReadEnvelope(t, upstream)
			}
			decision := "accept"
			if kind == "cancel" {
				decision = "cancel"
			}
			var exactDetail *bridge.AgentPendingRequest
			if exactReject {
				decision = "decline"
				if kind == "long-reject-cancel" {
					decision = "cancel"
				}
				exactDetail = client.GetPendingRequest()
				err = client.DecideExact(ctx, exactDetail.ID, exactDetail.Revision, exactDetail.Digest, "reject")
			} else if kind == "long-safe" || kind == "long-no-decisions" {
				exactDetail = client.GetPendingRequest()
				err = client.DecideExact(ctx, exactDetail.ID, exactDetail.Revision, exactDetail.Digest, "approve_once")
			} else {
				err = client.Decide(ctx, id, decision)
			}
			if (!capable && kind != "long-safe" && kind != "long-no-decisions" && !exactReject) || kind == "resolved" || kind == "local" {
				if err == nil {
					t.Fatal("unsupported/resolved accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := serverReadEnvelope(t, upstream)
			if string(got.ID) != "42" || string(got.Result) != `{"decision":"`+decision+`"}` {
				t.Fatalf("wrong decision: %+v", got)
			}
			if err := client.Decide(ctx, id, decision); err == nil {
				t.Fatal("duplicate accepted")
			}
			if kind == "long-safe" || kind == "long-no-decisions" || exactReject {
				detail := client.GetPendingRequest()
				if detail != nil {
					t.Fatal("answered request still available for exact replay")
				}
				exactDecision := "approve_once"
				if exactReject {
					exactDecision = "reject"
				}
				if err := client.DecideExact(ctx, exactDetail.ID, exactDetail.Revision, exactDetail.Digest, exactDecision); err == nil {
					t.Fatal("exact request replay accepted")
				}
			}
			if exactReject {
				forward(notif("serverRequest/resolved", map[string]any{"threadId": "owner", "requestId": 42}))
				ack, rejected := false, false
				for len(events) > 0 {
					event := <-events
					if event.RequestID == id && event.Type == "response.acknowledged" {
						ack = true
					}
					if event.RequestID == id && event.Type == "approval.rejected" {
						rejected = true
					}
				}
				if !ack || !rejected {
					t.Fatalf("missing provider rejection events: acknowledged=%t rejected=%t", ack, rejected)
				}
				quiet, stop := context.WithTimeout(ctx, 100*time.Millisecond)
				_, duplicate, err := upstream.Read(quiet)
				stop()
				if err == nil {
					t.Fatalf("replayed rejection reached provider: %s", duplicate)
				}
				return
			}
			if kind == "racing-after-resolve" {
				// Codex resolves the request (clearing the current pending one)
				// before the terminal's delayed answer arrives.
				forward(notif("serverRequest/resolved", map[string]any{"threadId": "owner", "requestId": 42}))
			}
			if kind == "racing-after-next" {
				// A new approval replaces the current request before the
				// terminal's delayed answer to the first one arrives.
				next := map[string]any{"threadId": "owner", "turnId": "turn", "itemId": "item2", "command": "printf GREEN", "cwd": "/tmp"}
				forward(envelope{ID: json.RawMessage(`43`), Method: methodItemCommandExecApproval, Params: mustJSON(next)})
			}
			if kind == "racing" || kind == "racing-after-resolve" || kind == "racing-after-next" {
				// The person at the attached terminal answers after the browser
				// already did: the late local answer must not reach Codex.
				serverSend(t, tui, envelope{ID: json.RawMessage(`42`), Result: mustJSON(map[string]string{"decision": "cancel"})})
				quiet, stop := context.WithTimeout(ctx, 300*time.Millisecond)
				_, late, err := upstream.Read(quiet)
				stop()
				if err == nil {
					t.Fatalf("late local answer forwarded after remote decision: %s", late)
				}
				return // the timed-out read closed the fake upstream connection
			}
			client.mu.Lock()
			pending := client.state.pending
			client.mu.Unlock()
			if pending == nil {
				t.Fatal("write cleared pending")
			}
			forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]any{"type": "active", "activeFlags": []string{}}}))
			update = <-client.Updates
			if update.State != bridge.InteractionWorking || update.Pending != nil {
				t.Fatal("provider did not clear pending")
			}
			if exactDetail != nil {
				quiet, stop := context.WithTimeout(ctx, 100*time.Millisecond)
				_, duplicate, err := upstream.Read(quiet)
				stop()
				if err == nil {
					t.Fatalf("replayed approval reached provider: %s", duplicate)
				}
			}
		})
	}
}

// TestPendingKinds covers the provider-assigned, fixed-vocabulary kind for each
// request shape, which replaces free-text summaries in diagnostics.
func TestPendingKinds(t *testing.T) {
	exec := pendingFromExecApproval(envelope{Params: mustJSON(map[string]any{"callId": "c1", "command": []string{"ls"}})})
	patch := pendingFromApplyPatch(envelope{Params: mustJSON(map[string]any{"callId": "c2"})})
	input := pendingFromUserInput(envelope{Params: mustJSON(map[string]any{"itemId": "i1"})})
	v2 := func(method string) *bridge.PendingRequest {
		return approvalPending(envelope{ID: json.RawMessage(`1`), Method: method}, commandApprovalParams{ThreadID: "t", TurnID: "u", ItemID: "i", Cwd: "/x", Command: "ls"})
	}
	for name, tc := range map[string]struct {
		got  *bridge.PendingRequest
		want bridge.PendingRequestKind
	}{
		"exec": {exec, bridge.PendingKindCommand}, "patch": {patch, bridge.PendingKindFileChange},
		"input":          {input, bridge.PendingKindQuestion},
		"v2 command":     {v2(methodItemCommandExecApproval), bridge.PendingKindCommand},
		"v2 file change": {v2(methodItemFileChangeApproval), bridge.PendingKindFileChange},
		"v2 permissions": {v2(methodItemPermissionsApproval), bridge.PendingKindOther},
	} {
		if tc.got == nil || tc.got.Kind != tc.want {
			t.Errorf("%s: %+v, want kind %q", name, tc.got, tc.want)
		}
	}
}

// Usability review: a command approval that Bridge cannot answer remotely
// (network/permission escalation, long command, restricted decisions) must
// still say what is being approved, so the person knows what to attach for.
// It must never use the actionable "Run once in" wording, and it must stay
// within summaryCap without control characters.
func TestApprovalSummaryAlwaysNamesTheCommand(t *testing.T) {
	env := envelope{ID: json.RawMessage(`7`), Method: methodItemCommandExecApproval}
	base := commandApprovalParams{ThreadID: "t", TurnID: "u", ItemID: "i", Cwd: "/Users/mark/src/bilge-pump", Command: "git push origin feat/cache-cleaner-meta-tool"}
	long := strings.Repeat("x", 600)
	for name, tc := range map[string]struct {
		mutate     func(*commandApprovalParams)
		wantPrefix string
		wantText   string
	}{
		"actionable": {func(p *commandApprovalParams) {}, "Run once in /Users/mark/src/bilge-pump: ", "git push origin feat/cache-cleaner-meta-tool"},
		"network": {func(p *commandApprovalParams) {
			p.Network = json.RawMessage(`{"host":"github.com","protocol":"https"}`)
		}, "Run once with https access to github.com in /Users/mark/src/bilge-pump: ", "git push origin feat/cache-cleaner-meta-tool"},
		"network-bad": {func(p *commandApprovalParams) { p.Network = json.RawMessage(`{"host":"github.com"}`) }, "Needs network access: git push origin feat/cache-cleaner-meta-tool", " · in /Users/mark/src/bilge-pump"},
		"permissions": {func(p *commandApprovalParams) { p.Permissions = json.RawMessage(`{"network":{"enabled":true}}`) }, "Needs extra permissions: git push origin", " · in /Users/mark/src/bilge-pump"},
		"restricted":  {func(p *commandApprovalParams) { p.AvailableDecisions = []json.RawMessage{json.RawMessage(`"cancel"`)} }, "Approve in Codex: git push origin", " · in /Users/mark/src/bilge-pump"},
		"long":        {func(p *commandApprovalParams) { p.Command = "echo " + long }, "Approve in Codex: echo xxx", "…"},
		"multiline":   {func(p *commandApprovalParams) { p.Command = "git add .\ngit push\x1b[31m" }, "Approve in Codex: git add . git push", ""},
		// The command must survive a working directory longer than the whole cap;
		// the directory is shortened from the left instead.
		"long cwd": {func(p *commandApprovalParams) {
			p.Network = json.RawMessage(`{"host":"github.com"}`)
			p.Cwd = "/" + strings.Repeat("deep/", 60) + "bilge-pump"
		}, "Needs network access: git push origin feat/cache-cleaner-meta-tool · in …", "bilge-pump"},
	} {
		t.Run(name, func(t *testing.T) {
			p := base
			tc.mutate(&p)
			got := approvalPending(env, p)
			if got == nil {
				t.Fatal("no pending request")
			}
			if !strings.HasPrefix(got.Summary, tc.wantPrefix) || !strings.Contains(got.Summary, tc.wantText) {
				t.Fatalf("summary %q, want prefix %q containing %q", got.Summary, tc.wantPrefix, tc.wantText)
			}
			if name != "actionable" && name != "network" && strings.HasPrefix(got.Summary, "Run once") {
				t.Fatalf("non-actionable request uses actionable wording: %q", got.Summary)
			}
			if len(got.Summary) > summaryCap || !utf8.ValidString(got.Summary) || bridge.ValidateResponse(got.Summary) != nil || strings.ContainsAny(got.Summary, "\n\x1b") {
				t.Fatalf("summary not safe for display: %q (%d bytes)", got.Summary, len(got.Summary))
			}
		})
	}
	// Approvals without a command (file changes, permission grants) keep the generic label.
	other := approvalPending(envelope{ID: json.RawMessage(`8`), Method: methodItemFileChangeApproval}, commandApprovalParams{ThreadID: "t", TurnID: "u", ItemID: "i"})
	if other == nil || other.Summary != "Approval required in Codex" {
		t.Fatalf("file change summary: %+v", other)
	}
}

// Bosun review: remote-answer memory must survive ownership moving to another
// relay connection (the old TUI's late answer is still dropped), and at the
// storage cap new remote decisions are refused instead of forgetting history.
func TestRemoteAnswerMemory(t *testing.T) {
	t.Run("ownership transfer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server := newFakeAppServer(t)
		endpoint, client, err := Proxy(ctx, server.wsURL())
		if err != nil {
			t.Fatal(err)
		}
		own := func(rpc string) (*websocket.Conn, *websocket.Conn) {
			tui, _, err := websocket.Dial(ctx, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			upstream := server.acceptConn(t)
			serverSend(t, tui, envelope{ID: json.RawMessage(rpc), Method: "thread/start"})
			serverReadEnvelope(t, upstream)
			serverSend(t, upstream, envelope{ID: json.RawMessage(rpc), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]any{"type": "idle"}}})})
			serverReadEnvelope(t, tui)
			<-client.Updates
			return tui, upstream
		}
		tui1, up1 := own(`1`)
		defer func() { _ = tui1.CloseNow(); _ = up1.CloseNow() }()
		forward := func(env envelope) { t.Helper(); serverSend(t, up1, env); serverReadEnvelope(t, tui1) }
		forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}}}))
		<-client.Updates
		forward(envelope{ID: json.RawMessage(`42`), Method: methodItemCommandExecApproval, Params: mustJSON(map[string]any{"threadId": "owner", "turnId": "turn", "itemId": "item", "command": "printf BLUE", "cwd": "/tmp"})})
		update := <-client.Updates
		if err := client.Decide(ctx, update.Pending.ID, "accept"); err != nil {
			t.Fatal(err)
		}
		serverReadEnvelope(t, up1)
		tui2, up2 := own(`2`) // ownership moves to a new relay connection
		defer func() { _ = tui2.CloseNow(); _ = up2.CloseNow() }()
		serverSend(t, tui1, envelope{ID: json.RawMessage(`42`), Result: mustJSON(map[string]string{"decision": "cancel"})})
		quiet, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		_, late, err := up1.Read(quiet)
		stop()
		if err == nil {
			t.Fatalf("old connection's late answer forwarded after ownership moved: %s", late)
		}
	})
	t.Run("capacity", func(t *testing.T) {
		c := &ResponseClient{}
		conn := &websocket.Conn{}
		c.conn = conn
		for i := 0; i < remoteAnswerCap; i++ {
			c.requestID = json.RawMessage(strconv.Itoa(i))
			if !c.markRemoteAnswered() {
				t.Fatalf("refused below the cap at %d", i)
			}
		}
		c.requestID = json.RawMessage(`99999`)
		if c.markRemoteAnswered() {
			t.Fatal("accepted beyond the cap")
		}
		if _, kept := c.answered[conn]["0"]; !kept {
			t.Fatal("history discarded at the cap")
		}
	})
}
