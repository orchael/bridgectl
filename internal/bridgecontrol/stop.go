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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// StopRequest identifies one graceful stop in an enrolled installation.
type StopRequest struct {
	ID             string    `json:"command_id"`
	OrganizationID string    `json:"organization_id"`
	InstallationID string    `json:"installation_id"`
	UserID         string    `json:"user_id"`
	SessionID      string    `json:"session_id"`
	ExpiresAt      time.Time `json:"expires_at"`
}

const stopClaimLimit = 10000
const stopClaimDir = "stop-claims"

func (c *Client) stopClaimPath(id string) string {
	return filepath.Join(c.cfg.CommandPath, stopClaimDir, id+".json")
}

func stopClaimCount(path string) (int, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
			count++
		}
	}
	return count, nil
}

func (c *Client) executeStop(ctx context.Context, p StopRequest) CommandResult {
	return c.executeStopWith(ctx, p, c.cfg.StopFunc)
}

func (c *Client) canStop() bool {
	if c.cfg.StopFunc == nil || c.cfg.CommandPath == "" {
		return false
	}
	claimDir := filepath.Join(c.cfg.CommandPath, stopClaimDir)
	if err := ensureDurableCommandDir(claimDir); err != nil {
		return false
	}
	count, err := stopClaimCount(claimDir)
	if err != nil || count >= stopClaimLimit {
		return false
	}
	file, err := os.CreateTemp(claimDir, ".stop-capability-*")
	if err != nil {
		return false
	}
	name := file.Name()
	err = file.Close()
	removeErr := os.Remove(name)
	return err == nil && removeErr == nil
}

func (c *Client) executeStopWith(ctx context.Context, p StopRequest, stopFunc func(context.Context, StopRequest) error) CommandResult {
	c.startMu.Lock()
	locked := true
	defer func() {
		if locked {
			c.startMu.Unlock()
		}
	}()
	result := CommandResult{ID: p.ID, Status: "rejected", Code: "invalid_request"}
	for _, value := range []string{p.ID, p.OrganizationID, p.InstallationID, p.UserID, p.SessionID} {
		if _, err := uuid.Parse(value); err != nil {
			return result
		}
	}
	c.identityMu.Lock()
	org, inst := c.organizationID, c.installationID
	c.identityMu.Unlock()
	if p.OrganizationID != org || p.InstallationID != inst {
		result.Code = "wrong_installation"
		return result
	}
	if stopFunc == nil || c.cfg.CommandPath == "" {
		result.Code = "unsupported"
		return result
	}
	raw, _ := json.Marshal(p)
	mac := hmac.New(sha256.New, []byte(c.cfg.Credential))
	_, _ = mac.Write(raw)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	path := c.stopClaimPath(p.ID)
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
	if time.Now().After(p.ExpiresAt) || p.ExpiresAt.After(time.Now().Add(30*time.Second)) {
		result.Code = "expired"
		return result
	}
	claimDir := filepath.Join(c.cfg.CommandPath, stopClaimDir)
	if ensureDurableCommandDir(claimDir) != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	// Stops have their own bounded ledger and capacity independent of ordinary
	// commands. Existing claims were checked above and remain replayable.
	count, err := stopClaimCount(claimDir)
	if err != nil {
		result.Code = "ledger_unavailable"
		return result
	}
	if count >= stopClaimLimit {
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
	c.startMu.Unlock()
	locked = false
	deadline, cancel := context.WithDeadline(ctx, p.ExpiresAt)
	if deadline.Err() != nil {
		err = deadline.Err()
	} else {
		err = stopFunc(deadline, p)
	}
	cancel()
	if err == nil {
		result.Status = "accepted"
		result.Code = ""
	} else {
		// Only explicit local RPC rejections are definitive. Cancellation and
		// other errors may have occurred after the supervisor accepted the stop.
		result = record.Result
		if rpcStatus, ok := status.FromError(err); ok {
			switch rpcStatus.Code() {
			case codes.InvalidArgument, codes.NotFound:
				result.Status, result.Code = "rejected", "session_unavailable"
			case codes.PermissionDenied, codes.Unauthenticated:
				result.Status, result.Code = "rejected", "permission_denied"
			case codes.ResourceExhausted:
				result.Status, result.Code = "rejected", "resource_limit"
			case codes.Unavailable, codes.FailedPrecondition:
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

// ensureDurableCommandDir makes the ledger's directory entry durable before a
// stop claim can be dispatched. A synced claim in an unlinked directory would
// otherwise disappear after a crash and allow the stop to be dispatched again.
func ensureDurableCommandDir(path string) error {
	if path == "" {
		return fmt.Errorf("empty command directory")
	}
	if info, err := os.Stat(path); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("command path is not a directory")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		parent := filepath.Dir(path)
		if parent == path {
			return err
		}
		if err := ensureDurableCommandDir(parent); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	} else {
		return err
	}
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}
