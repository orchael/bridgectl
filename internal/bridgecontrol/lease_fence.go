package bridgecontrol

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// LeaseBinding is an opaque, tenant-scoped identity supplied by the authorized
// controller. It does not by itself prove ownership of a host workspace.
type LeaseBinding struct {
	LeaseID     string `json:"lease_id"`
	Generation  int64  `json:"generation"`
	WorkspaceID string `json:"workspace_id"`
}

type LeaseSealRequest struct {
	ID             string       `json:"command_id"`
	OrganizationID string       `json:"organization_id"`
	InstallationID string       `json:"installation_id"`
	UserID         string       `json:"user_id"`
	SessionID      string       `json:"session_id"`
	Lease          LeaseBinding `json:"lease"`
	ExpiresAt      time.Time    `json:"expires_at"`
}

func (c *Client) canLeaseSeal() bool {
	return c.cfg.ScopedStartFunc != nil && c.cfg.ScopedStopFunc != nil && c.cfg.ScopedSessionMatchesFunc != nil && c.cfg.CommandPath != ""
}

func validLeaseBinding(b LeaseBinding) bool {
	for _, value := range []string{b.LeaseID, b.WorkspaceID} {
		id, err := uuid.Parse(value)
		if err != nil || id.String() != value {
			return false
		}
	}
	return b.Generation > 0 && b.Generation <= 9007199254740991
}

// leaseFence is called with leaseMu held. Its durable tombstone prevents a
// previously delayed start from passing after sealing, including on restart.
func (c *Client) leaseFence(org, inst, sid string, b LeaseBinding, seal, reserve bool) string {
	if c.cfg.CommandPath == "" || !validLeaseBinding(b) {
		return "invalid_request"
	}
	for _, value := range []string{org, inst, sid} {
		id, err := uuid.Parse(value)
		if err != nil || id.String() != value {
			return "invalid_request"
		}
	}
	if reserve {
		if err := os.MkdirAll(c.cfg.CommandPath, 0700); err != nil {
			return "ledger_unavailable"
		}
		// A synced entry inside a newly created directory is not sufficient if
		// the parent directory entry itself is lost after a crash.
		parent, err := os.Open(filepath.Dir(c.cfg.CommandPath))
		if err != nil {
			return "ledger_unavailable"
		}
		if err = parent.Sync(); err != nil {
			_ = parent.Close()
			return "ledger_unavailable"
		}
		if err = parent.Close(); err != nil {
			return "ledger_unavailable"
		}
	}
	// Check an existing lease before reserving a workspace: a conflicting
	// seal must not quarantine a workspace belonging to another run.
	scope, _ := json.Marshal([]any{org, inst, b.LeaseID, b.Generation})
	nameHash := sha256.Sum256(scope)
	path := filepath.Join(c.cfg.CommandPath, fmt.Sprintf("lease-%x.json", nameHash))
	binding, _ := json.Marshal([]any{org, inst, b.LeaseID, b.Generation, b.WorkspaceID, sid})
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(binding)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	if raw, err := os.ReadFile(path); err == nil {
		var old commandRecord
		if json.Unmarshal(raw, &old) != nil || (old.Result.Status != "open" && old.Result.Status != "sealed") {
			return "ledger_unavailable"
		}
		if old.Fingerprint != fingerprint {
			return "lease_binding_conflict"
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "ledger_unavailable"
	}
	// Until a trustworthy termination proof exists, a workspace remains bound
	// to its original run across generations and daemon restarts.
	workspaceScope, _ := json.Marshal([]any{org, inst, b.WorkspaceID})
	workspaceHash := sha256.Sum256(workspaceScope)
	workspacePath := filepath.Join(c.cfg.CommandPath, fmt.Sprintf("workspace-%x.json", workspaceHash))
	workspaceBinding, _ := json.Marshal([]any{org, inst, b.WorkspaceID, b.LeaseID, b.Generation, sid})
	workspaceMAC := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = workspaceMAC.Write(workspaceBinding)
	workspaceFingerprint := hex.EncodeToString(workspaceMAC.Sum(nil))
	workspaceRaw, workspaceErr := os.ReadFile(workspacePath)
	if workspaceErr == nil {
		var old commandRecord
		if json.Unmarshal(workspaceRaw, &old) != nil || old.Result.Status != "reserved" {
			return "ledger_unavailable"
		}
		if old.Fingerprint != workspaceFingerprint {
			return "workspace_quarantined"
		}
	} else if errors.Is(workspaceErr, os.ErrNotExist) && reserve {
		entries, err := os.ReadDir(c.cfg.CommandPath)
		if err != nil {
			return "ledger_unavailable"
		}
		if len(entries) >= 9999 {
			return "ledger_full"
		}
		if writeCommandRecord(workspacePath, commandRecord{Fingerprint: workspaceFingerprint, Result: CommandResult{Status: "reserved"}}, true) != nil {
			return "ledger_unavailable"
		}
	} else if !errors.Is(workspaceErr, os.ErrNotExist) {
		return "ledger_unavailable"
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		var old commandRecord
		if json.Unmarshal(raw, &old) != nil || (old.Result.Status != "open" && old.Result.Status != "sealed") {
			return "ledger_unavailable"
		}
		if old.Fingerprint != fingerprint {
			return "lease_binding_conflict"
		}
		if old.Result.Status == "sealed" {
			if seal {
				return ""
			}
			return "lease_sealed"
		}
		if !seal {
			return ""
		}
		if writeCommandRecord(path, commandRecord{Fingerprint: fingerprint, Result: CommandResult{Status: "sealed"}}, false) != nil {
			return "ledger_unavailable"
		}
		return ""
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "ledger_unavailable"
	}
	if !reserve {
		return ""
	}
	entries, err := os.ReadDir(c.cfg.CommandPath)
	if err != nil {
		return "ledger_unavailable"
	}
	if len(entries) >= 10000 {
		return "ledger_full"
	}
	state := "open"
	if seal {
		state = "sealed"
	}
	if writeCommandRecord(path, commandRecord{Fingerprint: fingerprint, Result: CommandResult{Status: state}}, true) != nil {
		return "ledger_unavailable"
	}
	return ""
}

// executeLeaseSeal only acknowledges a durable seal and an optional scoped stop.
// It never asserts process-tree termination; proof remains pending.
func (c *Client) executeLeaseSeal(ctx context.Context, p LeaseSealRequest) CommandResult {
	result := CommandResult{ID: p.ID, Status: "rejected", Code: "invalid_request"}
	for _, value := range []string{p.ID, p.OrganizationID, p.InstallationID, p.UserID, p.SessionID} {
		id, err := uuid.Parse(value)
		if err != nil || id.String() != value {
			return result
		}
	}
	if !validLeaseBinding(p.Lease) || time.Now().After(p.ExpiresAt) || p.ExpiresAt.After(time.Now().Add(30*time.Second)) {
		return result
	}
	c.identityMu.Lock()
	org, inst := c.organizationID, c.installationID
	c.identityMu.Unlock()
	if p.OrganizationID != org || p.InstallationID != inst {
		result.Code = "wrong_installation"
		return result
	}
	deadlineCtx, cancel := context.WithDeadline(ctx, p.ExpiresAt)
	defer cancel()
	c.leaseMu.Lock()
	if deadlineCtx.Err() != nil {
		c.leaseMu.Unlock()
		return CommandResult{ID: p.ID, Status: "unknown", Code: "seal_unconfirmed"}
	}
	code := c.leaseFence(org, inst, p.SessionID, p.Lease, true, true)
	matched := false
	if code == "" && c.canLeaseSeal() {
		var err error
		matched, err = c.cfg.ScopedSessionMatchesFunc(deadlineCtx, p)
		if deadlineCtx.Err() != nil {
			c.leaseMu.Unlock()
			return CommandResult{ID: p.ID, Status: "unknown", Code: "seal_unconfirmed"}
		}
		if err == nil && matched {
			code = c.sealSessionInput(org, inst, p.SessionID, p.Lease)
		} else {
			matched = false
		}
	}
	c.leaseMu.Unlock()
	if code != "" {
		result.Code = code
		return result
	}
	// An ordinary session stop is not authorized by a lease binding: it might
	// target an unrelated session or an uncontained process. The scoped stop
	// implementation must verify the complete binding before acting.
	if matched {
		_ = c.executeStopWith(ctx, StopRequest{ID: p.ID, OrganizationID: org, InstallationID: inst, UserID: p.UserID, SessionID: p.SessionID, ExpiresAt: p.ExpiresAt}, func(ctx context.Context, _ StopRequest) error {
			return c.cfg.ScopedStopFunc(ctx, p)
		})
	}
	return CommandResult{ID: p.ID, Status: "pending", Code: "termination_unverified"}
}

// sessionInputPath is installation scoped, so a different session or tenant is
// unaffected by a prior seal. Callers hold leaseMu around reads and writes.
func (c *Client) sessionInputPath(org, inst, sid string) string {
	scope, _ := json.Marshal([]string{org, inst, sid})
	digest := sha256.Sum256(scope)
	return filepath.Join(c.cfg.CommandPath, fmt.Sprintf("session-seal-%x.json", digest))
}

func (c *Client) sealSessionInput(org, inst, sid string, b LeaseBinding) string {
	binding, _ := json.Marshal([]any{org, inst, sid, b.LeaseID, b.Generation, b.WorkspaceID})
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(binding)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	path := c.sessionInputPath(org, inst, sid)
	raw, err := os.ReadFile(path)
	if err == nil {
		var old commandRecord
		if json.Unmarshal(raw, &old) != nil || old.Result.Status != "sealed" {
			return "ledger_unavailable"
		}
		if old.Fingerprint != fingerprint {
			return "lease_binding_conflict"
		}
		return ""
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "ledger_unavailable"
	}
	if writeCommandRecord(path, commandRecord{Fingerprint: fingerprint, Result: CommandResult{Status: "sealed"}}, true) != nil {
		return "ledger_unavailable"
	}
	return ""
}

func (c *Client) sessionInputSealed(org, inst, sid string) (bool, error) {
	raw, err := os.ReadFile(c.sessionInputPath(org, inst, sid))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var record commandRecord
	if json.Unmarshal(raw, &record) != nil || record.Result.Status != "sealed" || record.Fingerprint == "" {
		return false, errors.New("invalid session seal")
	}
	return true, nil
}

// sessionExecutionPath binds a session to a scoped start before its provider
// is invoked. Ordinary session input must never bypass that binding.
func (c *Client) sessionExecutionPath(org, inst, sid string) string {
	raw, _ := json.Marshal([]string{org, inst, sid})
	sum := sha256.Sum256(raw)
	return filepath.Join(c.cfg.CommandPath, fmt.Sprintf("session-execution-%x.json", sum))
}

func (c *Client) executionFingerprint(org, inst, sid string, b LeaseBinding) string {
	raw, _ := json.Marshal([]any{org, inst, sid, b.LeaseID, b.Generation, b.WorkspaceID})
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *Client) reserveSessionExecution(org, inst, sid string, b LeaseBinding) error {
	path := c.sessionExecutionPath(org, inst, sid)
	fingerprint := c.executionFingerprint(org, inst, sid, b)
	raw, err := os.ReadFile(path)
	if err == nil {
		var old commandRecord
		if json.Unmarshal(raw, &old) != nil || old.Result.Status != "reserved" || old.Fingerprint != fingerprint {
			return errors.New("session execution conflict")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeCommandRecord(path, commandRecord{Fingerprint: fingerprint, Result: CommandResult{Status: "reserved"}}, true)
}

func (c *Client) sessionExecutionBound(org, inst, sid string) (bool, error) {
	if c.cfg.CommandPath == "" {
		return false, nil
	}
	raw, err := os.ReadFile(c.sessionExecutionPath(org, inst, sid))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var r commandRecord
	if json.Unmarshal(raw, &r) != nil || r.Result.Status != "reserved" || r.Fingerprint == "" {
		return false, errors.New("invalid session execution binding")
	}
	return true, nil
}

func (c *Client) sessionExecutionMatches(org, inst, sid string, b LeaseBinding) bool {
	raw, err := os.ReadFile(c.sessionExecutionPath(org, inst, sid))
	var r commandRecord
	return err == nil && json.Unmarshal(raw, &r) == nil && r.Result.Status == "reserved" && hmac.Equal([]byte(r.Fingerprint), []byte(c.executionFingerprint(org, inst, sid, b)))
}
