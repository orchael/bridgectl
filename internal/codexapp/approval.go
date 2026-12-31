package codexapp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/telemetry"
)

type commandApprovalParams struct {
	ApprovalID         json.RawMessage   `json:"approvalId,omitempty"`
	EnvironmentID      json.RawMessage   `json:"environmentId,omitempty"`
	Kind               json.RawMessage   `json:"kind,omitempty"`
	StartedAtMs        json.RawMessage   `json:"startedAtMs,omitempty"`
	ThreadID           string            `json:"threadId"`
	TurnID             string            `json:"turnId"`
	ItemID             string            `json:"itemId"`
	Command            string            `json:"command"`
	Cwd                string            `json:"cwd"`
	Reason             string            `json:"reason"`
	CommandActions     json.RawMessage   `json:"commandActions"`
	ProposedAmendment  json.RawMessage   `json:"proposedExecpolicyAmendment"`
	AvailableDecisions []json.RawMessage `json:"availableDecisions"`
	Network            json.RawMessage   `json:"networkApprovalContext"`
	Permissions        json.RawMessage   `json:"additionalPermissions"`
	NetworkAmendments  json.RawMessage   `json:"proposedNetworkPolicyAmendments,omitempty"`
}

func approvalSummary(p commandApprovalParams) string {
	if network, ok := parseNetworkContext(p.Network); ok && network != nil {
		return "Run once with " + network.Protocol + " access to " + network.Host + " in " + p.Cwd + ": " + p.Command
	}
	return "Run once in " + p.Cwd + ": " + p.Command
}

type networkContext struct {
	Host     string `json:"host"`
	Protocol string `json:"protocol"`
}

// parseNetworkContext accepts only Codex's exact managed-network approval
// shape, {host, protocol}, with a plain host name or IP literal and a known
// protocol. Anything else (extra fields, odd characters, unknown protocols)
// stays non-actionable, so the browser can never approve a scope it doesn't
// display. A missing or null context returns (nil, true).
func parseNetworkContext(raw json.RawMessage) (*networkContext, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 2 || fields["host"] == nil || fields["protocol"] == nil {
		return nil, false
	}
	var n networkContext
	if json.Unmarshal(raw, &n) != nil || !validNetworkHost(n.Host) {
		return nil, false
	}
	switch n.Protocol {
	case "http", "https", "socks5Tcp", "socks5Udp":
		return &n, true
	}
	return nil, false
}

func validNetworkHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, r := range host {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-:[]", r)
		if !ok {
			return false
		}
	}
	return true
}

// informationalSummary names a command approval Bridge cannot answer
// remotely, so the person knows what they are attaching to approve. It never
// uses the actionable "Run once in" wording, flattens control characters, and
// fits summaryCap (Bridge's column limit). The command comes first so it
// survives truncation; the working directory gets whatever space is left and
// is shortened from the left, keeping the most specific path segments.
func informationalSummary(p commandApprovalParams) string {
	reason := "Approve in Codex"
	switch {
	case len(p.Network) > 0 && string(p.Network) != "null":
		reason = "Needs network access"
	case len(p.Permissions) > 0 && string(p.Permissions) != "null":
		reason = "Needs extra permissions"
	}
	head := capRunes(reason+": "+displayText(p.Command), summaryCap)
	cwd := displayText(p.Cwd)
	const sep = " · in "
	if cwd == "" || strings.HasSuffix(head, "…") {
		return head
	}
	room := summaryCap - len(head) - len(sep)
	if room >= len(cwd) {
		return head + sep + cwd
	}
	const ellipsis = "…"
	if room <= len(ellipsis)+1 {
		return head
	}
	start := len(cwd) - (room - len(ellipsis))
	for start < len(cwd) && !utf8.RuneStart(cwd[start]) {
		start++
	}
	return head + sep + ellipsis + cwd[start:]
}

// displayText collapses whitespace (including newlines) to single spaces and
// drops every other control character, so terminal escapes never reach a summary.
func displayText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r) || r == utf8.RuneError:
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// capRunes truncates to at most limit bytes on a rune boundary, ending with
// an ellipsis when anything was cut.
func capRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

func approvalPending(env envelope, p commandApprovalParams) *bridge.PendingRequest {
	if len(env.ID) == 0 || p.ItemID == "" || p.TurnID == "" {
		return nil
	}
	// Bind the public request identity to the complete provider request body.
	// An item can ask more than once or revise its command/scope while keeping
	// thread, turn and item identifiers. A decision for the old request must
	// not apply to the revised one. Raw provider IDs never become paths.
	sum := sha256.Sum256(mustJSON([]string{p.ThreadID, p.TurnID, p.ItemID, string(env.ID), env.Method, string(env.Params)}))
	summary := "Approval required in Codex"
	if approvalSupported(env, p) {
		summary = approvalSummary(p)
	} else if env.Method == methodItemCommandExecApproval && strings.TrimSpace(p.Command) != "" {
		summary = informationalSummary(p)
	}
	return &bridge.PendingRequest{ID: "approval:" + hex.EncodeToString(sum[:]), Type: bridge.PendingRequestApproval, Summary: summary, Kind: approvalKind(env.Method)}
}

// approvalKind classifies a v2 approval request from its JSON-RPC method (the
// structured signal), since command, file-change and permission approvals all
// flow through approvalPending.
func approvalKind(method string) bridge.PendingRequestKind {
	switch method {
	case methodItemCommandExecApproval:
		return bridge.PendingKindCommand
	case methodItemFileChangeApproval:
		return bridge.PendingKindFileChange
	default: // permission grants and any future approval method
		return bridge.PendingKindOther
	}
}
func approvalSupported(env envelope, p commandApprovalParams) bool {
	if verifiedReviewOnly() {
		return false // a summary cannot carry the verified peer and turn binding
	}
	if env.Method != methodItemCommandExecApproval || len(env.ID) == 0 || p.ThreadID == "" || p.TurnID == "" || p.ItemID == "" || strings.TrimSpace(p.Cwd) == "" || bridge.ValidateResponse(p.Command) != nil || !knownApprovalFields(env.Params) {
		return false
	}
	// Preserve the legacy summary path's stricter network metadata boundary.
	if !nullOrAbsent(p.NetworkAmendments) || providerMetadataReason(p) != "" ||
		!validCommandActions(p.CommandActions) || !validProposedAmendment(p.ProposedAmendment) {
		return false
	}
	summary := approvalSummary(p)
	// Never offer approval of truncated commands or hidden permission scopes.
	if len(summary) > summaryCap || bridge.ValidateResponse(summary) != nil {
		return false
	}
	// A managed-network request is actionable only in its exact, displayed
	// shape (the host and protocol are in the summary). Additional permission
	// profiles are never actionable remotely.
	if _, ok := parseNetworkContext(p.Network); !ok {
		return false
	}
	if len(p.Permissions) > 0 && string(p.Permissions) != "null" {
		return false
	}
	if p.AvailableDecisions != nil {
		accept, rejected := false, false
		for _, raw := range p.AvailableDecisions {
			accept = accept || string(raw) == `"accept"`
			rejected = rejected || string(raw) == `"cancel"` || string(raw) == `"decline"`
		}
		if !accept || !rejected {
			return false
		}
	}
	return true
}

// commandActions and amendment proposals may repeat the entire command.
// Keep the decoded command cap independent of its encoded representations.
const (
	maxReviewParams = 64 << 10
	maxReviewScope  = 48 << 10
)

// exactApprovalReason is independent of the 200-byte legacy label. The exact
// path is usable only when the provider's complete, unredacted request fits
// Bridge's structured display and offers a one-time decision explicitly.
func exactApprovalReason(env envelope, p commandApprovalParams) string {
	return exactReviewReason(env, p, nil)
}

func exactReviewReason(env envelope, p commandApprovalParams, owner *ownerTurn) string {
	if reason := validateExactReview(env, p, owner); reason != "" {
		return reason
	}
	if len(approvalSummary(p)) > summaryCap && !RemoteReviewEnabled() {
		return "experimental_disabled"
	}
	return ""
}

func validateExactReview(env envelope, p commandApprovalParams, owner *ownerTurn) string {
	if env.Method != methodItemCommandExecApproval || len(env.ID) == 0 || p.ThreadID == "" || p.TurnID == "" || p.ItemID == "" {
		return "unsupported_request"
	}
	if len(env.Params) > maxReviewParams || len(p.Command) > 8192 || len(p.Cwd) > 2048 || len(p.Reason) > 2048 {
		return "detail_oversized"
	}
	if !bridge.ValidReviewJSON(env.Params) {
		return "malformed_request"
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(env.Params, &fields) != nil {
		return "malformed_request"
	}
	for key := range fields {
		switch key {
		case "threadId", "turnId", "itemId", "command", "cwd", "reason", "commandActions", "proposedExecpolicyAmendment",
			"availableDecisions", "networkApprovalContext", "additionalPermissions", "approvalId", "environmentId", "kind", "startedAtMs", "proposedNetworkPolicyAmendments":
		default:
			return "unknown_request_field"
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(env.Params))
	decoder.DisallowUnknownFields()
	var parsed commandApprovalParams
	if decoder.Decode(&parsed) != nil || decoder.Decode(new(any)) != io.EOF {
		return "unknown_request_field"
	}
	if owner != nil {
		if string(parsed.EnvironmentID) != `"local"` || parsed.ThreadID != owner.thread || parsed.TurnID != owner.turn {
			return "executor_turn_unverified"
		}
		parsed.EnvironmentID = nil // validated above, all other metadata must still pass
	}
	if reason := providerMetadataReason(parsed); reason != "" {
		return reason
	}
	if bridge.ValidateResponse(p.Command) != nil {
		return "invalid_command"
	}
	if bridge.ValidateResponse(p.Cwd) != nil || !filepath.IsAbs(p.Cwd) || strings.ContainsAny(p.Cwd, "\n\t") {
		return "invalid_working_directory"
	}
	if _, ok := parseNetworkContext(p.Network); !ok {
		return "invalid_network_context"
	}
	if !nullOrAbsent(p.Permissions) {
		return "additional_permissions"
	}
	if !validCommandActions(p.CommandActions) {
		return "invalid_command_actions"
	}
	if !validProposedAmendment(p.ProposedAmendment) {
		return "invalid_exec_amendment"
	}
	scope := approvalScope(p)
	if owner != nil {
		scope = localScope(p)
	}
	if scope == "" || len(scope) > maxReviewScope {
		return "detail_oversized"
	}
	if !exactDisplayText(p.Command) || !exactDisplayText(p.Cwd) || !exactDisplayText(p.Reason) || !exactDisplayText(scope) || !exactScopeStrings(scope) {
		return "redacted_detail"
	}
	accept, reject, proposal := false, false, false
	for _, raw := range p.AvailableDecisions {
		switch string(raw) {
		case `"accept"`:
			accept = true
		case `"cancel"`, `"decline"`:
			reject = true
		case `"acceptForSession"`:
			// Offered by Codex, but never exposed as a remote decision.
		default:
			// The pinned provider offers a persistent option alongside
			// accept/cancel. Validate its full shape, but never offer or send it.
			if owner == nil || proposal || !matchingProposal(raw, p.ProposedAmendment) {
				return "provider_decision_unavailable"
			}
			proposal = true
		}
	}
	if p.AvailableDecisions != nil && (!accept || !reject) {
		return "provider_decision_unavailable"
	}
	return ""
}

// Even legacy summary approvals must reject ambiguous or unknown provider
// fields, since a new field could carry scope that the summary omits.
func knownApprovalFields(raw json.RawMessage) bool {
	if len(raw) == 0 { // Unit-level classifiers also accept parsed params.
		return true
	}
	if !bridge.ValidReviewJSON(raw) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for key := range fields {
		switch key {
		case "threadId", "turnId", "itemId", "command", "cwd", "reason", "commandActions", "proposedExecpolicyAmendment",
			"availableDecisions", "networkApprovalContext", "additionalPermissions", "approvalId", "environmentId", "kind", "startedAtMs", "proposedNetworkPolicyAmendments":
		default:
			return false
		}
	}
	return true
}

func nullOrAbsent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// Codex 0.174 CommandExecutionRequestApprovalParams. Only fixed codes may
// cross the review boundary. Never include callback IDs or provider values.
func providerMetadataReason(p commandApprovalParams) string {
	if !nullOrAbsent(p.ApprovalID) {
		var id string
		if json.Unmarshal(p.ApprovalID, &id) != nil {
			return "invalid_approval_id"
		}
		return "approval_id_present"
	}
	if !nullOrAbsent(p.EnvironmentID) {
		var id string
		if json.Unmarshal(p.EnvironmentID, &id) != nil {
			return "invalid_environment_id"
		}
		return "environment_id_present"
	}
	if len(p.Kind) > 0 {
		var kind string
		if nullOrAbsent(p.Kind) || json.Unmarshal(p.Kind, &kind) != nil {
			return "invalid_approval_kind"
		}
		if kind != "command" {
			return "unsupported_approval_kind"
		}
	}
	if len(p.StartedAtMs) > 0 {
		var started int64
		if json.Unmarshal(p.StartedAtMs, &started) != nil || started <= 0 {
			return "invalid_started_at_ms"
		}
	}
	// The optional list describes future allow/deny rules. An empty array
	// proposes no changes. Reject every entry, including null or malformed ones.
	if !nullOrAbsent(p.NetworkAmendments) {
		var amendments []json.RawMessage
		if json.Unmarshal(p.NetworkAmendments, &amendments) != nil || amendments == nil {
			return "invalid_network_amendments"
		}
		if len(amendments) != 0 {
			return "network_amendments_present"
		}
	}
	return ""
}

// Codex reports parsed actions for display only. Validate the documented
// variants so an unfamiliar extension cannot silently alter the review scope.
func validCommandActions(raw json.RawMessage) bool {
	if nullOrAbsent(raw) {
		return true
	}
	var actions []map[string]json.RawMessage
	if json.Unmarshal(raw, &actions) != nil || actions == nil {
		return false
	}
	for _, action := range actions {
		var kind, command string
		if json.Unmarshal(action["type"], &kind) != nil || json.Unmarshal(action["command"], &command) != nil || command == "" {
			return false
		}
		allowed := map[string]bool{"type": true, "command": true}
		switch kind {
		case "unknown":
		case "read":
			allowed["name"] = true
			allowed["path"] = true
			var name, path string
			if json.Unmarshal(action["name"], &name) != nil || json.Unmarshal(action["path"], &path) != nil || name == "" || path == "" {
				return false
			}
		case "listFiles", "search":
			allowed["path"] = true
			if path, present := action["path"]; present && string(path) != "null" {
				var value string
				if json.Unmarshal(path, &value) != nil {
					return false
				}
			}
			if kind == "search" {
				allowed["query"] = true
				if query, present := action["query"]; present && string(query) != "null" {
					var value string
					if json.Unmarshal(query, &value) != nil {
						return false
					}
				}
			}
		default:
			return false
		}
		for key := range action {
			if !allowed[key] {
				return false
			}
		}
	}
	return true
}

func matchingProposal(raw, expected json.RawMessage) bool {
	var outer, inner map[string]json.RawMessage
	if json.Unmarshal(raw, &outer) != nil || len(outer) != 1 ||
		json.Unmarshal(outer["acceptWithExecpolicyAmendment"], &inner) != nil || len(inner) != 1 {
		return false
	}
	args := inner["execpolicy_amendment"]
	if !validProposedAmendment(args) || nullOrAbsent(args) || nullOrAbsent(expected) {
		return false
	}
	var actual, want []string
	return json.Unmarshal(args, &actual) == nil && json.Unmarshal(expected, &want) == nil && len(want) > 0 && slices.Equal(actual, want)
}

func validProposedAmendment(raw json.RawMessage) bool {
	if nullOrAbsent(raw) {
		return true
	}
	// Decoding null into a Go string silently leaves its zero value.
	var amendment []*string
	if json.Unmarshal(raw, &amendment) != nil || amendment == nil {
		return false
	}
	for _, arg := range amendment {
		if arg == nil {
			return false
		}
	}
	return true
}

func approvalScope(p commandApprovalParams) string {
	scope, _ := json.Marshal(map[string]json.RawMessage{"networkApprovalContext": p.Network, "additionalPermissions": p.Permissions,
		"commandActions": p.CommandActions, "proposedExecpolicyAmendment": p.ProposedAmendment})
	return string(scope)
}

// JSON escapes can hide text that the redactor would recognize after decode.
// Check both keys and values before offering an exact decision.
func exactScopeStrings(scope string) bool {
	var value any
	if json.Unmarshal([]byte(scope), &value) != nil {
		return false
	}
	var check func(any) bool
	check = func(value any) bool {
		switch v := value.(type) {
		case string:
			return exactDisplayText(v)
		case []any:
			for _, item := range v {
				if !check(item) {
					return false
				}
			}
		case map[string]any:
			for key, item := range v {
				if !exactDisplayText(key) || !check(item) {
					return false
				}
			}
		}
		return true
	}
	return check(value)
}

func exactDisplayText(value string) bool {
	if !utf8.ValidString(value) || telemetry.DefaultRedactor(value) != value {
		return false
	}
	for _, r := range value {
		if r == utf8.RuneError || unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return false
		}
	}
	return true
}
