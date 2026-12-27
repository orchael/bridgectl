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
	changed = base
	changed.Network = json.RawMessage(`{"host":"example.com","protocol":"https"}`)
	env.Params = mustJSON(changed)
	if second := approvalPending(env, changed); second == nil || second.ID == first.ID {
		t.Fatalf("modified scope retained approval identity: %+v", second)
	}
}

// MAR-66: decisions are bound to a specific RPC, never PTY input or an item
// that may have more than one approval request during its lifetime.
func TestProxyStructuredApproval(t *testing.T) {
	for _, kind := range []string{"accept", "cancel", "foreign", "resolved", "network", "network-extra", "network-badhost", "permissions", "long", "long-safe", "long-safe-reject", "restricted", "local", "racing", "racing-after-resolve", "racing-after-next"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "long-safe" || kind == "long-safe-reject" {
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
			if kind == "accept" {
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
				p["command"] = strings.Repeat("x", 201)
				p["networkApprovalContext"] = map[string]any{"host": "example.com", "protocol": "https"}
			case "long-safe-reject":
				p["command"] = strings.Repeat("x", 201)
			case "restricted":
				p["availableDecisions"] = []string{"cancel"}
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
			capable := kind == "accept" || kind == "cancel" || kind == "resolved" || kind == "local" || kind == "racing" || kind == "racing-after-resolve" || kind == "racing-after-next" || kind == "network" || kind == "long-safe" || kind == "long-safe-reject"
			if update.Pending == nil || update.Evidence.Capability.StructuredApprovalSupported != capable {
				t.Fatalf("bad capability: %+v", update)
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
			if kind == "long-safe" || kind == "long-safe-reject" {
				if err := client.Decide(ctx, id, decision); err == nil {
					t.Fatal("legacy decision accepted truncated command")
				}
				detail := client.GetPendingRequest()
				exactDetail = detail
				if detail == nil || detail.Command != p["command"] || detail.WorkingDirectory != p["cwd"] || detail.PermissionScope == "" {
					t.Fatalf("long exact request incomplete: %+v", detail)
				}
				exactDecision := "approve_once"
				if kind == "long-safe" && !strings.Contains(detail.PermissionScope, "example.com") {
					t.Fatalf("network scope missing from exact detail: %+v", detail)
				}
				if kind == "long-safe-reject" {
					exactDecision, decision = "reject", "cancel"
				}
				err = client.DecideExact(ctx, detail.ID, detail.Revision, detail.Digest, exactDecision)
			} else {
				err = client.Decide(ctx, id, decision)
			}
			if !capable || kind == "resolved" || kind == "local" {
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
			if exactDetail != nil {
				if err := client.DecideExact(ctx, exactDetail.ID, exactDetail.Revision, exactDetail.Digest, "approve_once"); err == nil {
					t.Fatal("exact approval replay accepted")
				}
			}
			if err := client.Decide(ctx, id, decision); err == nil {
				t.Fatal("duplicate accepted")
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

func TestNativeApprovalBeyondSummaryLimit(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	for _, tc := range []struct {
		name    string
		command string
	}{
		{"199 bytes", strings.Repeat("x", 199)},
		{"200 bytes", strings.Repeat("x", 200)},
		{"201 bytes", strings.Repeat("x", 201)},
		{"utf8 beyond 200 bytes", strings.Repeat("界", 68)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Cwd: "/repo", Command: tc.command}
			env := envelope{ID: json.RawMessage(`7`), Method: methodItemCommandExecApproval, Params: mustJSON(p)}
			if !approvalSupported(env, p) {
				t.Fatal("complete native approval was disabled by summary length")
			}
			pending := approvalPending(env, p)
			if pending == nil || len(pending.Summary) > summaryCap || !utf8.ValidString(pending.Summary) {
				t.Fatalf("invalid bounded summary: %+v", pending)
			}
			client := &ResponseClient{sessionID: "session", activeTaskID: "task", activePromptID: "prompt", turnID: "turn", approval: true, state: observerState{pending: pending}}
			client.captureApprovalLocked(env, p)
			detail := client.GetPendingRequest()
			if detail == nil || detail.Command != tc.command || detail.WorkingDirectory != p.Cwd || detail.PermissionScope == "" ||
				len(detail.AvailableDecisions) != 2 || detail.AvailableDecisions[0] != "approve_once" || detail.AvailableDecisions[1] != "reject" ||
				detail.ID != pending.ID || detail.Revision != 1 || detail.Digest != requestDigest(env) {
				t.Fatalf("incomplete native request: %+v", detail)
			}
		})
	}
}

func TestNativeApprovalBeyondSummaryLimitDisabledByDefault(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	p := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Cwd: "/repo", Command: strings.Repeat("x", 201)}
	env := envelope{ID: json.RawMessage(`7`), Method: methodItemCommandExecApproval, Params: mustJSON(p)}
	if approvalSupported(env, p) {
		t.Fatal("long approval enabled without an explicit opt-in")
	}
	pending := approvalPending(env, p)
	if pending == nil || !strings.HasPrefix(pending.Summary, "Approve in Codex:") {
		t.Fatalf("missing informational summary: %+v", pending)
	}
	client := &ResponseClient{sessionID: "session", state: observerState{pending: pending}}
	client.captureApprovalLocked(env, p)
	detail := client.GetPendingRequest()
	if detail == nil || len(detail.AvailableDecisions) != 0 {
		t.Fatalf("default-off request offered a remote decision: %+v", detail)
	}
	if err := client.DecideExact(context.Background(), detail.ID, detail.Revision, detail.Digest, "approve_once"); err == nil {
		t.Fatal("default-off exact approval was accepted")
	}
}

func TestNativeApprovalIncompleteOrHiddenScopeIsNotActionable(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	base := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Cwd: "/repo", Command: strings.Repeat("x", 201)}
	for _, tc := range []struct {
		name   string
		change func(*commandApprovalParams, *envelope)
	}{
		{"missing command", func(p *commandApprovalParams, _ *envelope) { p.Command = "" }},
		{"missing cwd", func(p *commandApprovalParams, _ *envelope) { p.Cwd = "" }},
		{"invalid cwd", func(p *commandApprovalParams, _ *envelope) { p.Cwd = "/repo\x1b[31m" }},
		{"hidden permission", func(p *commandApprovalParams, _ *envelope) { p.Permissions = json.RawMessage(`{"filesystem":"all"}`) }},
		{"unknown network scope", func(p *commandApprovalParams, _ *envelope) {
			p.Network = json.RawMessage(`{"host":"example.com","protocol":"https","other":"hidden"}`)
		}},
		{"malformed policy hint", func(p *commandApprovalParams, _ *envelope) { p.ProposedAmendment = json.RawMessage(`{`) }},
		{"unknown provider field", func(_ *commandApprovalParams, env *envelope) {
			env.Params = json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"item","cwd":"/repo","command":"echo ok","hiddenScope":"all"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			env := envelope{ID: json.RawMessage(`7`), Method: methodItemCommandExecApproval}
			tc.change(&p, &env)
			if env.Params == nil {
				env.Params, _ = json.Marshal(p)
			}
			if approvalSupported(env, p) {
				t.Fatal("incomplete or hidden-scope approval became actionable")
			}
		})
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
