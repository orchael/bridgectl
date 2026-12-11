package bridgecontrol

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

// ExecutionInput binds a structured instruction to one execution effect.
// PayloadSHA256 is lowercase SHA-256 of the UTF-8 instruction text.
type ExecutionInput struct {
	TenantID        string       `json:"tenant_id"`
	Lease           LeaseBinding `json:"lease"`
	OperationID     string       `json:"operation_id"`
	EffectID        string       `json:"effect_id"`
	AttemptID       string       `json:"attempt_id"`
	HostIncarnation string       `json:"host_incarnation"`
	BindingDigest   string       `json:"binding_digest"`
	Checkpoint      string       `json:"checkpoint_sha256"`
	PayloadSHA256   string       `json:"payload_sha256"`
}

type Command struct {
	ID               string          `json:"command_id"`
	OrganizationID   string          `json:"organization_id"`
	InstallationID   string          `json:"installation_id"`
	SessionID        string          `json:"session_id"`
	UserID           string          `json:"user_id"`
	Action           string          `json:"action"`
	PendingRequestID string          `json:"pending_request_id"`
	TurnID           string          `json:"turn_id,omitempty"`
	ExpiresAt        time.Time       `json:"expires_at"`
	Text             string          `json:"text"`
	Decision         string          `json:"decision,omitempty"`
	Execution        *ExecutionInput `json:"execution,omitempty"`
}
type CommandResult struct {
	ID                     string `json:"command_id"`
	Status                 string `json:"status"`
	Code                   string `json:"code,omitempty"`
	ProviderAcknowledged   bool   `json:"provider_acknowledged"`
	TerminalInputDelivered bool   `json:"terminal_input_delivered,omitempty"`
	Verification           string `json:"verification,omitempty"`
}
type commandRecord struct {
	Fingerprint string        `json:"fingerprint"`
	Result      CommandResult `json:"result"`
}

// executeCommand is serialized by the connection reader. A durable claim is
// synced before dispatch. Unknown outcomes never cause another submission,
// including after restart. The ledger contains metadata/HMAC only, no text.
func (c *Client) executeCommand(ctx context.Context, cmd Command) CommandResult {
	c.commandMu.Lock()
	defer c.commandMu.Unlock()
	result := CommandResult{ID: cmd.ID, Status: "rejected", Code: "invalid_command"}
	id, err := uuid.Parse(cmd.ID)
	if err != nil || id.String() != cmd.ID || cmd.UserID == "" || len(cmd.UserID) > 256 || cmd.SessionID == "" || len(cmd.SessionID) > 256 || (cmd.Action != "instruct" && cmd.Action != "interrupt" && cmd.PendingRequestID == "") || len(cmd.PendingRequestID) > 256 || !validCommandPayload(cmd) {
		return result
	}
	c.identityMu.Lock()
	organizationID, installationID := c.organizationID, c.installationID
	c.identityMu.Unlock()
	if cmd.OrganizationID != organizationID || cmd.InstallationID != installationID {
		result.Code = "wrong_installation"
		return result
	}
	if c.cfg.CommandPath == "" {
		result.Code = "unsupported"
		return result
	}
	body, _ := json.Marshal(cmd)
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(body)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	path := filepath.Join(c.cfg.CommandPath, cmd.ID+".json")
	if raw, err := os.ReadFile(path); err == nil {
		var previous commandRecord
		if json.Unmarshal(raw, &previous) != nil {
			result.Code = "ledger_unavailable"
			return result
		}
		if previous.Fingerprint != fingerprint {
			result.Code = "idempotency_conflict"
			return result
		}
		return previous.Result
	} else if !errors.Is(err, os.ErrNotExist) {
		result.Code = "ledger_unavailable"
		return result
	}
	// A seal waits for in-flight input, and no later input can cross it.
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	if c.cfg.CommandPath != "" {
		sealed, err := c.sessionInputSealed(organizationID, installationID, cmd.SessionID)
		if err != nil {
			result.Code = "ledger_unavailable"
			return result
		}
		if sealed {
			result.Code = "lease_sealed"
			return result
		}
	}
	bound, err := c.sessionExecutionBound(organizationID, installationID, cmd.SessionID)
	if err != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	if cmd.Execution == nil && bound {
		result.Code = "execution_binding_required"
		return result
	}
	if cmd.Execution != nil {
		if cmd.Action != "instruct" || !validExecutionInput(cmd) {
			return result
		}
		if !bound || !c.sessionExecutionMatches(organizationID, installationID, cmd.SessionID, cmd.Execution.Lease) {
			result.Code = "execution_binding_mismatch"
			return result
		}
	}
	dispatch := c.cfg.RespondFunc
	value := cmd.Text
	if cmd.Action == "instruct" {
		dispatch = c.cfg.InstructionFunc
	}
	if cmd.Action == "approve" {
		dispatch = c.cfg.ApprovalFunc
		value = cmd.Decision
	}
	if cmd.Action == "interrupt" {
		dispatch = c.cfg.InterruptFunc
		value = cmd.TurnID
	}
	if dispatch == nil && cmd.Execution == nil && (cmd.Action != "interrupt" || c.cfg.InterruptWithReceiptFunc == nil) {
		result.Code = "unsupported"
		return result
	}
	if cmd.Execution != nil && c.cfg.ScopedInstructionFunc == nil {
		result.Code = "execution_authority_unavailable"
		return result
	}
	if time.Now().After(cmd.ExpiresAt) || cmd.ExpiresAt.After(time.Now().Add(30*time.Second)) {
		result.Code = "expired"
		return result
	}
	if err := os.MkdirAll(c.cfg.CommandPath, 0700); err != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	entries, err := os.ReadDir(c.cfg.CommandPath)
	if err != nil || ordinaryCommandCount(entries) >= 10000 {
		result.Code = "ledger_full"
		return result
	}
	record := commandRecord{Fingerprint: fingerprint, Result: CommandResult{ID: cmd.ID, Status: "unknown", Code: "delivery_unknown"}}
	if err := writeCommandRecord(path, record, true); err != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	if cmd.Execution != nil {
		effectPath := filepath.Join(c.cfg.CommandPath, "input-effect-"+cmd.Execution.EffectID+".json")
		if raw, err := os.ReadFile(effectPath); err == nil {
			var prior commandRecord
			if json.Unmarshal(raw, &prior) != nil || prior.Fingerprint != fingerprint {
				result.Code = "idempotency_conflict"
			} else {
				result = record.Result
			}
			record.Result = result
			_ = writeCommandRecord(path, record, false)
			return result
		} else if !errors.Is(err, os.ErrNotExist) || writeCommandRecord(effectPath, record, true) != nil {
			return record.Result
		}
	}
	deadline, cancel := context.WithDeadline(ctx, cmd.ExpiresAt)
	var interruptReceipt bridge.InterruptReceipt
	if deadline.Err() != nil {
		err = deadline.Err()
	} else if cmd.Execution != nil {
		err = c.cfg.ScopedInstructionFunc(deadline, cmd)
	} else if cmd.Action == "interrupt" && c.cfg.InterruptWithReceiptFunc != nil {
		interruptReceipt, err = c.cfg.InterruptWithReceiptFunc(deadline, cmd.SessionID, cmd.PendingRequestID, value)
	} else {
		err = dispatch(deadline, cmd.SessionID, cmd.PendingRequestID, value)
	}
	if cmd.Execution != nil && err == nil && deadline.Err() != nil {
		err = deadline.Err()
	}
	cancel()
	switch {
	case err == nil:
		result.Status = "accepted"
		result.Code = ""
		// The current structured Codex instruction path waits for turn/start
		// to return an actual turn ID. Interrupt waits for its exact-turn RPC
		// result. Pending answers/approvals only establish delivery; their
		// subsequent provider resolution remains separately observable.
		result.ProviderAcknowledged = cmd.Execution == nil && (cmd.Action == "instruct" && c.cfg.InstructionAcknowledgesProvider || cmd.Action == "interrupt" && (c.cfg.InterruptWithReceiptFunc != nil && interruptReceipt.ProviderAccepted || c.cfg.InterruptWithReceiptFunc == nil && c.cfg.InterruptAcknowledgesProvider))
		if cmd.Action == "interrupt" && c.cfg.InterruptWithReceiptFunc != nil {
			result.TerminalInputDelivered = interruptReceipt.TerminalInputDelivered
			result.Verification = interruptReceipt.Verification
		}
	case cmd.Execution != nil:
		// An error or loss of authority can occur after delivery; do not infer rejection.
		result = record.Result
	case errors.Is(err, bridge.ErrWriterConflict):
		result.Code = "writer_conflict"
	case errors.Is(err, bridge.ErrPendingRequestMismatch):
		result.Code = "pending_request_mismatch"
	case errors.Is(err, bridge.ErrSessionNotFound), errors.Is(err, bridge.ErrSessionNotRunning), errors.Is(err, bridge.ErrSessionRecoveryUnavailable):
		result.Code = "session_unavailable"
	case errors.Is(err, bridge.ErrRemoteResponseUnsupported):
		result.Code = "unsupported"
	default:
		result = record.Result
	}
	record.Result = result
	// If persistence fails, the on-disk unknown claim still prevents replay.
	_ = writeCommandRecord(path, record, false)
	return result
}

func ordinaryCommandCount(entries []os.DirEntry) int {
	count := 0
	for _, entry := range entries {
		if entry.Name() != stopClaimDir {
			count++
		}
	}
	return count
}

func writeCommandRecord(path string, record commandRecord, claim bool) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	target := path
	if !claim {
		target = path + ".tmp"
	}
	file, err := os.OpenFile(target, flags, 0600)
	if err != nil {
		return err
	}
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if !claim {
		if err = os.Rename(target, path); err != nil {
			return err
		}
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func validCommandPayload(cmd Command) bool {
	if cmd.Action == "interrupt" {
		return cmd.PendingRequestID == "" && cmd.Text == "" && cmd.Decision == "" && cmd.Execution == nil && cmd.TurnID != "" && len(cmd.TurnID) <= 256
	}
	if cmd.TurnID != "" {
		return false
	}
	if cmd.Action == "instruct" {
		return cmd.PendingRequestID == "" && cmd.Decision == "" && bridge.ValidateResponse(cmd.Text) == nil
	}
	if cmd.Action == "respond" {
		return cmd.Decision == "" && bridge.ValidateResponse(cmd.Text) == nil
	}
	return cmd.Action == "approve" && cmd.Text == "" && (cmd.Decision == "accept" || cmd.Decision == "cancel")
}

func validExecutionInput(cmd Command) bool {
	e := cmd.Execution
	if e == nil || !validLeaseBinding(e.Lease) {
		return false
	}
	for _, value := range []string{e.TenantID, e.OperationID, e.EffectID, e.AttemptID, e.HostIncarnation, cmd.OrganizationID, cmd.InstallationID, cmd.SessionID} {
		id, err := uuid.Parse(value)
		if err != nil || id.String() != value {
			return false
		}
	}
	for _, digest := range []string{e.BindingDigest, e.Checkpoint} {
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size || hex.EncodeToString(decoded) != digest {
			return false
		}
	}
	sum := sha256.Sum256([]byte(cmd.Text))
	return e.PayloadSHA256 == hex.EncodeToString(sum[:])
}
