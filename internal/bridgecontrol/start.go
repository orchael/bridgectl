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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type StartRequest struct {
	ID             string        `json:"command_id"`
	OrganizationID string        `json:"organization_id"`
	InstallationID string        `json:"installation_id"`
	UserID         string        `json:"user_id"`
	SessionID      string        `json:"session_id"`
	Directory      string        `json:"directory"`
	Provider       string        `json:"provider"`
	ProjectID      string        `json:"project_id"`
	ExpiresAt      time.Time     `json:"expires_at"`
	Lease          *LeaseBinding `json:"lease,omitempty"`
}

// Persist the claim before starting a process. An interrupted or ambiguous
// start is never replayed automatically, including after a daemon restart.
func (c *Client) executeStart(ctx context.Context, p StartRequest) CommandResult {
	result := CommandResult{ID: p.ID, Status: "rejected", Code: "invalid_request"}
	for _, value := range []string{p.ID, p.OrganizationID, p.InstallationID, p.UserID, p.SessionID} {
		if _, err := uuid.Parse(value); err != nil {
			return result
		}
	}
	if p.Directory == "" || len(p.Directory) > 4096 || p.Provider == "" || len(p.Provider) > 128 || p.ProjectID == "" || len(p.ProjectID) > 256 {
		return result
	}
	c.identityMu.Lock()
	org, inst := c.organizationID, c.installationID
	c.identityMu.Unlock()
	if p.OrganizationID != org || p.InstallationID != inst {
		result.Code = "wrong_installation"
		return result
	}
	raw, _ := json.Marshal(p)
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(raw)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	path := filepath.Join(c.cfg.CommandPath, p.ID+".json")
	if c.cfg.CommandPath != "" {
		c.startMu.Lock()
		// A writer holds startMu from claim creation through its first sync.
		// Reading outside that lock can mistake a partial claim for corruption.
		var replay *CommandResult
		if b, err := os.ReadFile(path); err == nil {
			var old commandRecord
			if json.Unmarshal(b, &old) != nil {
				result.Code = "ledger_unavailable"
				replay = &result
			} else if old.Fingerprint != fingerprint {
				result.Code = "idempotency_conflict"
				replay = &result
			} else {
				replay = &old.Result
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			result.Code = "ledger_unavailable"
			replay = &result
		}
		c.startMu.Unlock()
		if replay != nil {
			return *replay
		}
	}
	leaseLocked := false
	defer func() {
		if leaseLocked {
			c.leaseMu.Unlock()
		}
	}()
	if p.Lease != nil {
		c.leaseMu.Lock()
		leaseLocked = true
		if code := c.leaseFence(org, inst, p.SessionID, *p.Lease, false, false); code != "" {
			result.Code = code
			return result
		}
	}
	startFunc := c.cfg.StartFunc
	if p.Lease != nil {
		startFunc = c.cfg.ScopedStartFunc
		if !c.canLeaseSeal() {
			result.Code = "containment_unavailable"
			return result
		}
	}
	if startFunc == nil || c.cfg.CommandPath == "" {
		result.Code = "unsupported"
		return result
	}
	c.startMu.Lock()
	locked := true
	defer func() {
		if locked {
			c.startMu.Unlock()
		}
	}()
	if b, err := os.ReadFile(path); err == nil {
		var old commandRecord
		if json.Unmarshal(b, &old) != nil {
			result.Code = "ledger_unavailable"
			return result
		}
		if old.Fingerprint != fingerprint {
			result.Code = "idempotency_conflict"
			return result
		}
		return old.Result
	} else if !errors.Is(err, os.ErrNotExist) {
		result.Code = "ledger_unavailable"
		return result
	}
	// Scoped reservations are created under startMu, so this check remains
	// atomic with the ordinary claim without waiting for unrelated input's
	// lease fence during provider dispatch.
	if p.Lease == nil {
		bound, err := c.sessionExecutionBound(org, inst, p.SessionID)
		if err != nil {
			result.Code = "ledger_unavailable"
			return result
		}
		if bound {
			result.Code = "execution_binding_required"
			return result
		}
	}
	if time.Now().After(p.ExpiresAt) || p.ExpiresAt.After(time.Now().Add(30*time.Second)) {
		result.Code = "expired"
		return result
	}
	if os.MkdirAll(c.cfg.CommandPath, 0700) != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	entries, err := os.ReadDir(c.cfg.CommandPath)
	if err != nil || ordinaryCommandCount(entries) >= 10000 {
		result.Code = "ledger_full"
		return result
	}
	record := commandRecord{Fingerprint: fingerprint, Result: CommandResult{ID: p.ID, Status: "unknown", Code: "delivery_unknown"}}
	if ctx.Err() != nil {
		return CommandResult{ID: p.ID, Status: "rejected", Code: "server_or_provider_unavailable"}
	}
	if writeCommandRecord(path, record, true) != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	if p.Lease != nil {
		if code := c.leaseFence(org, inst, p.SessionID, *p.Lease, false, true); code != "" {
			// The claim is durable, so an uncertain reservation cannot be retried.
			// No provider has been invoked, but a partial fence may exist.
			return record.Result
		}
		if err := c.reserveSessionExecution(org, inst, p.SessionID, *p.Lease); err != nil {
			return record.Result
		}
	}
	c.startMu.Unlock()
	locked = false
	deadline, cancel := context.WithDeadline(ctx, p.ExpiresAt)
	if deadline.Err() != nil {
		err = deadline.Err()
	} else {
		err = startFunc(deadline, p)
	}
	cancel()
	if err == nil {
		result.Status = "accepted"
		result.Code = ""
	} else {
		result = record.Result
		// These are explicit rejections from the local StartSession method.
		// Timeouts, internal errors, and an existing session stay unknown.
		if grpcStatus, ok := status.FromError(err); ok {
			switch grpcStatus.Code() {
			case codes.InvalidArgument:
				result.Status, result.Code = "rejected", "invalid_request"
			case codes.PermissionDenied:
				result.Status, result.Code = "rejected", "permission_denied"
			case codes.ResourceExhausted:
				result.Status, result.Code = "rejected", "resource_limit"
			case codes.FailedPrecondition:
				result.Status, result.Code = "rejected", "setup_failed"
			case codes.Unavailable:
				result.Status, result.Code = "rejected", "server_or_provider_unavailable"
			}
		}
	}
	record.Result = result
	c.startMu.Lock()
	defer c.startMu.Unlock()
	_ = writeCommandRecord(path, record, false)
	return result
}

func (c *Client) stopStartWorkers() {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	c.workerStopping = true
	c.workerCancel()
}

func (c *Client) launchStartWorker(work func(context.Context)) bool {
	return c.launchWorker(c.workerSlots, work)
}

func (c *Client) launchStopWorker(work func(context.Context)) bool {
	return c.launchWorker(c.stopSlots, work)
}

func (c *Client) launchSealWorker(work func(context.Context)) bool {
	return c.launchWorker(c.sealSlots, work)
}

func (c *Client) launchWorker(slots chan struct{}, work func(context.Context)) bool {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.workerStopping {
		return false
	}
	select {
	case slots <- struct{}{}:
	default:
		return false
	}
	c.workerWG.Add(1)
	go func() { defer c.workerWG.Done(); defer func() { <-slots }(); work(c.workerCtx) }()
	return true
}
