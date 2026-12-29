package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Codex can send a large thread snapshot when resuming a conversation. Keep
// this bounded, but above the 16 MiB limit that caused the TUI to reconnect
// on real sessions.
const relayReadLimit = 64 << 20

// Proxy keeps the real TUI as the protocol owner. Codex sends pending
// requests only to that owner, not to a second status observer. Forwarding
// its connection gives responses the original RPC request identity and
// lets the TUI receive the provider's subsequent resolution notification.
// Picker and reconnect clients may use separate connections. Only a successful
// non-ephemeral thread start/resume/fork selects the response owner.
func Proxy(ctx context.Context, upstream string, sessionIDs ...string) (string, *ResponseClient, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	return proxyWithListener(ctx, upstream, listener, fmt.Sprintf("ws://%s", listener.Addr()), sessionIDs...)
}

// ProxyUnix exposes the relay only to processes able to traverse its
// session-owned 0700 directory. The Codex TUI supports unix:// remote URLs.
func ProxyUnix(ctx context.Context, upstream, socketPath string, sessionIDs ...string) (string, *ResponseClient, error) {
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return "", nil, err
	}
	return proxyWithListener(ctx, upstream, listener, "unix://"+socketPath, sessionIDs...)
}

func proxyWithListener(ctx context.Context, upstream string, listener net.Listener, endpoint string, sessionIDs ...string) (string, *ResponseClient, error) {
	updates := make(chan bridge.Interaction, 64)
	sessionID := ""
	if len(sessionIDs) > 0 {
		sessionID = sessionIDs[0]
	}
	client := &ResponseClient{Updates: updates, sessionID: sessionID}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// RPC IDs are scoped to a connection, including picker requests.
		threadRequests := make(map[string]bool)
		tui, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = tui.CloseNow() }()
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, peer, err := dialOwner(dialCtx, upstream, false)
		cancel()
		if err != nil {
			slog.Warn("codexapp relay upstream dial failed", "error", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(relayReadLimit)
		tui.SetReadLimit(relayReadLimit)
		defer func() {
			client.mu.Lock()
			defer client.mu.Unlock()
			delete(client.answered, conn)
			if client.conn != conn {
				return
			}
			client.conn = nil
			client.peer = peerProof{}
			client.acknowledged = nil
			client.deferred = nil
			client.emitEventLocked(bridge.AgentEvent{Source: "bridgectl", Type: "session.disconnected"})
			client.closed = true
			client.turnID = ""
			client.promptInFlight = false
			client.interruptInFlight = false
			client.promptRequestID = ""
			client.interruptRequestID = ""
			client.abandonRPCsLocked()
			client.state.pending = nil
			client.requestID = nil
			client.questionID = ""
			client.binding = nil
			client.deferred = nil
			client.pendingDetail = nil
			client.approval = false
			client.exactApproval = false
			client.remoteSubmitted = false
			// Losing the structured channel invalidates the last live state,
			// even if the terminal process has not exited yet.
			next := bridge.Interaction{State: bridge.InteractionUnknown, Evidence: bridge.InteractionEvidence{Source: evidenceSource, Capability: Capabilities}}
			select {
			case updates <- next:
			default:
				select {
				case <-updates:
				default:
				}
				select {
				case updates <- next:
				default:
				}
			}
		}()
		relayCtx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			defer stop()
			for {
				typ, b, err := tui.Read(relayCtx)
				if err != nil {
					slog.Debug("codexapp relay TUI read ended", "error", err)
					return
				}
				var request envelope
				if json.Unmarshal(b, &request) == nil && len(request.ID) > 0 && (request.Method == "thread/start" || request.Method == "thread/resume" || request.Method == "thread/fork") {
					client.mu.Lock()
					threadRequests[string(request.ID)] = true
					slog.Debug("codexapp owner request", "method", request.Method, "rpc_id", string(request.ID))
					client.mu.Unlock()
				}
				client.mu.Lock()
				drop := false
				if request.Method == "" && len(request.ID) > 0 {
					// First answer wins: Bridge already answered this request on
					// this relay, whether or not it is still the current pending
					// one and whether or not this relay still owns the session.
					_, drop = client.answered[conn][string(request.ID)]
					if client.conn == conn && string(request.ID) == string(client.requestID) {
						client.submitted = true
					}
				}
				client.mu.Unlock()
				if drop {
					slog.Debug("codexapp dropped local answer after remote decision", "rpc_id", string(request.ID))
					continue
				}
				err = conn.Write(relayCtx, typ, b)
				if err != nil {
					if relayCtx.Err() == nil {
						slog.Warn("codexapp relay upstream write failed", "error", err)
					}
					return
				}
			}
		}()
		for {
			typ, b, err := conn.Read(relayCtx)
			if err != nil {
				if relayCtx.Err() == nil {
					slog.Warn("codexapp relay upstream read ended", "error", err)
				}
				return
			}
			var env envelope
			if json.Unmarshal(b, &env) == nil {
				client.mu.Lock()
				// Internal instruction responses never leak into the TUI's RPC namespace.
				if env.Method == "" && strings.HasPrefix(string(env.ID), `"bridgectl-`) {
					if pending, ok := client.instructionResults[string(env.ID)]; ok {
						delete(client.instructionResults, string(env.ID))
						var resultErr error
						var acknowledgedTurnID string
						if pending.owner != conn || client.conn != conn || pending.threadID != client.state.threadID {
							resultErr = bridge.ErrProviderDeliveryUnknown
						} else if env.Error != nil {
							resultErr = bridge.ErrPendingRequestMismatch
							switch pending.method {
							case "turn/start":
								if client.promptRequestID == string(env.ID) {
									client.promptInFlight = false
									client.promptRequestID = ""
									client.pendingTaskID, client.pendingPromptID = "", ""
								}
							case "turn/interrupt":
								if client.interruptRequestID == string(env.ID) {
									client.interruptInFlight = false
									client.interruptRequestID = ""
								}
							}
						} else if pending.method == "turn/start" {
							var result struct {
								Turn struct {
									ID string `json:"id"`
								} `json:"turn"`
							}
							if json.Unmarshal(env.Result, &result) != nil || result.Turn.ID == "" {
								resultErr = bridge.ErrProviderDeliveryUnknown
							} else {
								acknowledgedTurnID = result.Turn.ID
								client.recordTurnLocked(pending, acknowledgedTurnID)
								if client.activePromptID == "" {
									client.activeTaskID, client.activePromptID = client.pendingTaskID, client.pendingPromptID
								}
								if pending.generation == client.turnGeneration && client.lastCompletedTurnID != result.Turn.ID {
									changed := client.turnID != result.Turn.ID
									client.turnID = result.Turn.ID
									if changed && client.state.status.Type != "" {
										client.publishInteractionLocked(updates, statusToInteraction(&client.state, client.state.status))
									}
								}
							}
						} else if pending.method == "turn/interrupt" {
							var result map[string]json.RawMessage
							if json.Unmarshal(env.Result, &result) != nil || result == nil {
								resultErr = bridge.ErrProviderDeliveryUnknown
							}
						}
						if pending.method == "turn/start" && pending.ch == nil && pending.promptID != "" && pending.owner == conn && client.conn == conn && pending.threadID == client.state.threadID {
							if resultErr == nil {
								client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "prompt.acknowledged", TaskID: pending.taskID, PromptID: pending.promptID, TurnID: acknowledgedTurnID})
							} else if env.Error != nil {
								client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "prompt.failed", TaskID: pending.taskID, PromptID: pending.promptID, Payload: map[string]string{"code": "provider_rejected"}})
							}
						}
						select {
						case pending.ch <- rpcOutcome{turnID: acknowledgedTurnID, err: resultErr}:
						default:
						}
					}
					client.mu.Unlock()
					continue
				}
				// The TUI reads historical threads during startup. Only a
				// response to its own non-ephemeral start/resume/fork operation establishes
				// session ownership; an unrelated thread/read result must not.
				if env.Method == "" && threadRequests[string(env.ID)] {
					delete(threadRequests, string(env.ID))
					var result threadStartedParams
					if json.Unmarshal(env.Result, &result) == nil && result.Thread.ID != "" && !result.Thread.Ephemeral {
						slog.Debug("codexapp owner binding", "rpc_id", string(env.ID), "thread_id", result.Thread.ID, "status", result.Thread.Status.Type)
						logThreadPermissions(result.Thread.ID, env.Result)
						if client.conn != conn || client.state.threadID != result.Thread.ID {
							if client.state.threadID != result.Thread.ID {
								client.activeTaskID, client.activePromptID = "", ""
								client.pendingTaskID, client.pendingPromptID = "", ""
								client.lastCompletedTurnID = ""
								client.completedTurns = nil
							}
							client.abandonRPCsLocked()
							client.state = observerState{threadID: result.Thread.ID}
							client.turnID = ""
							client.turnGeneration = 0
							client.promptInFlight = false
							client.interruptInFlight = false
							client.promptRequestID = ""
							client.interruptRequestID = ""
							client.requestID = nil
							client.questionID = ""
							client.binding = nil
							client.deferred = nil
							client.pendingDetail = nil
							client.approval = false
							client.exactApproval = false
							client.submitted = false
							client.remoteSubmitted = false
						}
						if result.Thread.Status.Type == threadStatusActive {
							activeTurn := ""
							for _, turn := range result.Thread.Turns {
								if turn.Status == "inProgress" && turn.ID != "" {
									if activeTurn != "" {
										activeTurn = "" // ambiguous; fail closed
										break
									}
									activeTurn = turn.ID
								}
							}
							client.turnID = activeTurn
						} else if result.Thread.Status.Type == threadStatusIdle {
							client.turnID = ""
						}
						client.acknowledged = nil
						client.deferred = nil
						client.peer = peer
						client.conn = conn
						client.closed = false
						if client.everConnected {
							client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "session.reconnected"})
						} else {
							client.everConnected = true
							client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "session.started"})
						}
						env.Method = methodThreadStarted
						env.Params = env.Result
					}
				}
				if client.conn != conn {
					client.mu.Unlock()
					if err := tui.Write(relayCtx, typ, b); err != nil {
						return
					}
					continue
				}
				turnChanged := client.observeActivityLocked(env)
				if env.Method == methodThreadStatusChanged || env.Method == methodItemToolRequestUserInput {
					var meta struct {
						ThreadID string              `json:"threadId"`
						Status   threadStatusPayload `json:"status"`
					}
					_ = json.Unmarshal(env.Params, &meta)
					slog.Debug("codexapp thread evidence", "method", env.Method, "thread_id", meta.ThreadID, "owner_thread", client.state.threadID, "status", meta.Status)
				}
				if env.Method == "item/completed" {
					var completion struct {
						ThreadID string `json:"threadId"`
						Item     struct {
							Type     string `json:"type"`
							ID       string `json:"id"`
							Status   string `json:"status"`
							ExitCode *int   `json:"exitCode"`
						} `json:"item"`
					}
					if json.Unmarshal(env.Params, &completion) == nil && completion.ThreadID == client.state.threadID && completion.Item.Type == "commandExecution" {
						var exitCode any
						if completion.Item.ExitCode != nil {
							exitCode = *completion.Item.ExitCode
						}
						slog.Debug("codexapp command completion", "thread_id", completion.ThreadID, "item_id", completion.Item.ID, "status", completion.Item.Status, "exit_code", exitCode)
					}
				}
				var interaction bridge.Interaction
				var emit bool
				if client.state.threadID != "" {
					interaction, emit = handleMessage(&client.state, env, slog.Default())
				}
				if !emit && turnChanged && client.state.status.Type != "" {
					// The provider may report active/idle before turn/started or
					// turn/completed. Re-publish its last authoritative status so
					// Bridge receives the changed exact turn ID in this update.
					interaction = statusToInteraction(&client.state, client.state.status)
					emit = true
				}
				if env.Method == methodItemToolRequestUserInput {
					var p toolRequestUserInputParams
					if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == client.state.threadID && string(client.requestID) != string(env.ID) {
						client.questionID = ""
						client.binding = nil
						client.deferred = nil
						client.pendingDetail = nil
						client.approval = false
						client.exactApproval = false
						client.remoteDecision = ""
						client.rejectDecision = ""
						client.remoteSubmitted = false
						client.requestID = nil
						client.submitted = false
					}
					if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == client.state.threadID && len(p.Questions) == 1 && p.Questions[0].ID != "" && !p.Questions[0].IsSecret && len(env.ID) > 0 {
						if string(client.requestID) != string(env.ID) {
							client.submitted = false
						}
						client.requestID = append(json.RawMessage(nil), env.ID...)
						client.questionID = p.Questions[0].ID
						client.captureQuestionLocked(env, p)
					}
				}
				if env.Method == methodItemCommandExecApproval || env.Method == methodItemFileChangeApproval || env.Method == methodItemPermissionsApproval {
					var p commandApprovalParams
					if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == client.state.threadID {
						if string(client.requestID) != string(env.ID) {
							client.submitted = false
						}
						client.requestID = append(json.RawMessage(nil), env.ID...)
						client.questionID = ""
						client.approval = approvalSupported(env, p)
						client.approvalReason = client.reviewReasonLocked(env, p)
						client.exactApproval = client.approvalReason == ""
						client.remoteDecision = ""
						client.remoteSubmitted = false
						client.captureApprovalLocked(env, p)
						slog.Debug("codexapp approval capability", "method", env.Method, "legacy_supported", client.approval, "exact_supported", client.exactApproval, "reason_code", client.approvalReason, "command_bytes", len(p.Command), "cwd_bytes", len(p.Cwd), "turn_present", p.TurnID != "", "network_present", len(p.Network) > 0 && string(p.Network) != "null", "permissions_present", len(p.Permissions) > 0 && string(p.Permissions) != "null", "decision_count", len(p.AvailableDecisions))
					}
				}
				if env.Method == "serverRequest/resolved" {
					var p struct {
						ThreadID  string          `json:"threadId"`
						RequestID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == client.state.threadID && string(p.RequestID) == string(client.requestID) {
						if client.pendingDetail != nil && client.remoteSubmitted {
							requestID := client.pendingDetail.ID
							client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "response.acknowledged", TurnID: client.turnID, RequestID: requestID})
							if client.pendingDetail.Type == bridge.PendingRequestApproval && client.remoteDecision != "" {
								typeName := "approval.approved"
								if client.remoteDecision == "cancel" || client.remoteDecision == "decline" {
									typeName = "approval.rejected"
								}
								client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: typeName, TurnID: client.turnID, RequestID: requestID})
							} else if client.pendingDetail.Type == bridge.PendingRequestInput {
								client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "question.answered", TurnID: client.turnID, RequestID: requestID})
							}
						}
						client.questionID = ""
						client.binding = nil
						client.deferred = nil
						client.pendingDetail = nil
						client.approval = false
						client.exactApproval = false
						client.remoteDecision = ""
						client.remoteSubmitted = false
						client.requestID = nil
						client.submitted = true
					}
				}
				if emit {
					switch interaction.State {
					case bridge.InteractionIdle:
						client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "session.ready"})
					case bridge.InteractionWaitingForInput:
						if interaction.Pending != nil {
							client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "question.requested", TurnID: client.turnID, RequestID: interaction.Pending.ID})
						}
					case bridge.InteractionWaitingForApproval:
						if interaction.Pending != nil {
							client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "approval.requested", TurnID: client.turnID, RequestID: interaction.Pending.ID})
						}
					}
					client.publishInteractionLocked(updates, interaction)
				}
				client.mu.Unlock()
			}
			if err := tui.Write(relayCtx, typ, b); err != nil {
				return
			}
		}
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	go func() { <-ctx.Done(); _ = server.Close() }()
	return endpoint, client, nil
}

// publishInteractionLocked forwards the latest provider-derived state while
// holding c.mu. The supervisor refreshes the exact turn ID for each update.
func (c *ResponseClient) publishInteractionLocked(updates chan bridge.Interaction, interaction bridge.Interaction) {
	if interaction.State != c.lastActivityState {
		c.lastActivityState = interaction.State
		label := map[bridge.InteractionStateValue]string{bridge.InteractionWorking: "Working", bridge.InteractionIdle: "Idle", bridge.InteractionWaitingForInput: "Waiting for your answer", bridge.InteractionWaitingForApproval: "Waiting for approval", bridge.InteractionUnknown: "Interaction state unknown"}[interaction.State]
		c.activity.Append("status", label, time.Now())
	}
	// This legacy capability authorizes summary-only Decide. Exact-only
	// requests advertise their decisions through GetPendingRequest instead.
	interaction.Evidence.Capability.StructuredApprovalSupported = interaction.State == bridge.InteractionWaitingForApproval && interaction.Pending != nil && c.approval && !c.submitted && len(c.requestID) > 0
	interaction.Evidence.Capability.RemoteResponseSupported = interaction.State == bridge.InteractionWaitingForInput && interaction.Pending != nil && c.questionID != "" && len(c.requestID) > 0 && !c.submitted
	// Never block the TUI on Bridge consumption. A saturated watcher keeps
	// the latest authoritative state instead of terminal traffic.
	select {
	case updates <- interaction:
	default:
		select {
		case <-updates:
		default:
		}
		select {
		case updates <- interaction:
		default:
		}
	}
}

// Permission metadata is optional and may vary across Codex versions. Read it
// independently so an unfamiliar policy cannot break thread observation.
func logThreadPermissions(threadID string, result json.RawMessage) {
	var settings struct {
		ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
		Sandbox        struct {
			Type string `json:"type"`
		} `json:"sandbox"`
	}
	if json.Unmarshal(result, &settings) != nil {
		return
	}
	var approval string
	if json.Unmarshal(settings.ApprovalPolicy, &approval) != nil && len(settings.ApprovalPolicy) > 0 && settings.ApprovalPolicy[0] == '{' {
		approval = "custom"
	}
	if settings.Sandbox.Type != "" || approval != "" {
		slog.Info("Codex thread permissions", "thread_id", threadID,
			"sandbox", settings.Sandbox.Type, "approval_policy", approval)
	}
}
