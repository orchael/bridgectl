package bridgecontrol

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

const interactionClaimLimit = 10000

type interactionBinding struct {
	DetailSHA string `json:"detailSha256,omitempty"`
	Session   string `json:"sessionId"`
	Task      string `json:"taskId"`
	Prompt    string `json:"promptId"`
	Turn      string `json:"turnId"`
	Request   string `json:"requestId,omitempty"`
	Revision  uint64 `json:"revision,string,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Key       string `json:"idempotencyKey"`
}

type interactionRecord struct {
	Organization       string             `json:"organizationId"`
	Installation       string             `json:"installationId"`
	Binding            interactionBinding `json:"binding"`
	Method             string             `json:"method"`
	FingerprintVersion int                `json:"fingerprintVersion,omitempty"`
	Fingerprint        string             `json:"fingerprint"`
	Effect             string             `json:"effect,omitempty"`
	Evidence           json.RawMessage    `json:"evidence"`
}

func (c *Client) interactionDir() string {
	return filepath.Join(c.cfg.CommandPath, "agent-interactions")
}

// A ledger key survives control credential rotation. The durable exclusive
// creation helper never overwrites a key belonging to an existing ledger.
func (c *Client) interactionFingerprintKey() ([]byte, error) {
	dir := c.interactionDir()
	if err := ensureDurableCommandDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "fingerprint.key")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := writeCommandRecord(path, key, true); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var key []byte
	if json.Unmarshal(raw, &key) != nil || len(key) != 32 {
		return nil, errors.New("invalid interaction ledger key")
	}
	return key, nil
}

func (c *Client) canInteract() bool {
	if c.cfg.AgentInteractionFunc == nil || c.cfg.AgentInteractionEvidenceFunc == nil ||
		c.cfg.AgentPromptFunc == nil || c.cfg.AgentReadFunc == nil || c.cfg.CommandPath == "" {
		return false
	}
	dir := c.interactionDir()
	if _, err := c.interactionFingerprintKey(); err != nil {
		return false
	}
	count, err := stopClaimCount(dir)
	if err != nil || count >= interactionClaimLimit {
		return false
	}
	file, err := os.CreateTemp(dir, ".interaction-capability-*")
	if err != nil {
		return false
	}
	closeErr := file.Close()
	removeErr := os.Remove(file.Name())
	return closeErr == nil && removeErr == nil
}

func (c *Client) agentInteraction(ctx context.Context, request agentReadRequest) agentReadResponse {
	reply := agentReadResponse{ID: request.ID, Method: request.Method, Code: "invalid_request"}
	var payload struct {
		interactionBinding
		Decision string   `json:"decision"`
		Answers  []string `json:"answers"`
	}
	if len(request.Params) > 64*1024 || !bridge.ValidReviewJSON(request.Params) || json.Unmarshal(request.Params, &payload) != nil {
		return reply
	}
	b := payload.interactionBinding
	if uuid.Validate(request.ID) != nil ||
		uuid.Validate(b.Session) != nil || uuid.Validate(b.Prompt) != nil || uuid.Validate(b.Key) != nil ||
		b.Task == "" || len(b.Task) > 256 || b.Turn == "" || len(b.Turn) > 256 ||
		request.Deadline.IsZero() || time.Until(request.Deadline) > 10*time.Second {
		return reply
	}
	if b.DetailSHA != "" {
		if _, err := hex.DecodeString(b.DetailSHA); err != nil || len(b.DetailSHA) != 64 || request.Method != "DecideAgentApproval" {
			return reply
		}
	}
	effect := ""
	switch request.Method {
	case "InterruptTurn":
		if b.Request != "" || b.Revision != 0 || b.Digest != "" || payload.Decision != "" || payload.Answers != nil {
			return reply
		}
	case "DecideAgentApproval", "AnswerAgentQuestion":
		if _, err := hex.DecodeString(b.Digest); err != nil || len(b.Digest) != 64 || b.Revision == 0 || b.Request == "" || len(b.Request) > 256 {
			return reply
		}
		if request.Method == "DecideAgentApproval" {
			if payload.Answers != nil || (payload.Decision != "approve_once" && payload.Decision != "reject") {
				return reply
			}
			effect = payload.Decision
		} else {
			if payload.Decision != "" || len(payload.Answers) == 0 {
				return reply
			}
			effect = bridge.AgentAnswerDigest(payload.Answers)
		}
	default:
		reply.Code = "unsupported"
		return reply
	}
	if c.cfg.AgentInteractionFunc == nil || c.cfg.AgentInteractionEvidenceFunc == nil || c.cfg.CommandPath == "" {
		reply.Code = "unsupported"
		return reply
	}
	ctx, cancel := context.WithDeadline(ctx, request.Deadline)
	defer cancel()
	if ctx.Err() != nil {
		reply.Code = "deadline_exceeded"
		return reply
	}
	if !c.leaseMu.TryLock() {
		reply.Code = "unavailable"
		return reply
	}
	defer c.leaseMu.Unlock()
	c.identityMu.Lock()
	org, install := c.organizationID, c.installationID
	c.identityMu.Unlock()
	sealed, err := c.sessionInputSealed(org, install, b.Session)
	bound, boundErr := c.sessionExecutionBound(org, install, b.Session)
	if org == "" || install == "" || sealed || bound || err != nil || boundErr != nil {
		reply.Code = "unavailable"
		return reply
	}

	ledgerKey, err := c.interactionFingerprintKey()
	if err != nil {
		reply.Code = "unavailable"
		return reply
	}
	// Fingerprint the validated values, retaining the order of answer strings.
	canonical, _ := json.Marshal(payload)
	mac := hmac.New(sha256.New, ledgerKey)
	identity, _ := json.Marshal([]string{org, install, request.Method, string(canonical)})
	_, _ = mac.Write(identity)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	dir := c.interactionDir()
	path := filepath.Join(dir, request.ID+".json")
	if raw, err := os.ReadFile(path); err == nil {
		var prior interactionRecord
		if json.Unmarshal(raw, &prior) != nil {
			reply.Code = "unavailable"
		} else if prior.Organization != org || prior.Installation != install || prior.Binding != b || prior.Method != request.Method || prior.Effect != effect ||
			(prior.FingerprintVersion != 0 && (prior.FingerprintVersion != 1 || !hmac.Equal([]byte(prior.Fingerprint), []byte(fingerprint)))) {
			reply.Code = "idempotency_conflict"
		} else {
			reply.Result, reply.Code = c.interactionReceipt(request.ID, prior)
		}
		return reply
	} else if !errors.Is(err, os.ErrNotExist) {
		reply.Code = "unavailable"
		return reply
	}

	if ensureDurableCommandDir(dir) != nil {
		reply.Code = "unavailable"
		return reply
	}
	count, err := stopClaimCount(dir)
	if err != nil || count >= interactionClaimLimit {
		reply.Code = "unavailable"
		return reply
	}
	if ctx.Err() != nil {
		reply.Code = "deadline_exceeded"
		return reply
	}
	record := interactionRecord{Organization: org, Installation: install, Binding: b, Method: request.Method, FingerprintVersion: 1, Fingerprint: fingerprint, Effect: effect,
		Evidence: json.RawMessage(`{"status":"delivery_unknown","providerAcknowledged":false}`)}
	if writeCommandRecord(path, record, true) != nil {
		reply.Code = "unavailable"
		return reply
	}
	if ctx.Err() == nil {
		raw, code := c.cfg.AgentInteractionFunc(ctx, request.Method, request.Params)
		if code == "" && len(raw) <= 4096 && json.Valid(raw) {
			record.Evidence = raw
		} else {
			// Only explicit pre-dispatch rejections are authoritative.
			switch code {
			case "invalid_request", "stale_request", "unsupported", "incomplete_request", "not_found", "idempotency_conflict":
				record.Evidence, _ = json.Marshal(map[string]any{"status": "rejected", "code": code, "providerAcknowledged": false})
			}
		}
		if writeCommandRecord(path, record, false) != nil {
			reply.Code = "unavailable"
			return reply
		}
	}
	reply.Result, reply.Code = c.interactionReceipt(request.ID, record)
	return reply
}

func (c *Client) readInteractionReceipt(raw json.RawMessage) (json.RawMessage, string) {
	var selection struct {
		ID      string `json:"interactionId"`
		Session string `json:"sessionId"`
		Task    string `json:"taskId"`
	}
	if c.cfg.CommandPath == "" || c.cfg.AgentInteractionEvidenceFunc == nil {
		return nil, "unsupported"
	}
	if json.Unmarshal(raw, &selection) != nil || uuid.Validate(selection.ID) != nil ||
		uuid.Validate(selection.Session) != nil || selection.Task == "" {
		return nil, "invalid_request"
	}
	data, err := os.ReadFile(filepath.Join(c.interactionDir(), selection.ID+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "not_found"
	}
	var record interactionRecord
	if err != nil || json.Unmarshal(data, &record) != nil {
		return nil, "unavailable"
	}
	c.identityMu.Lock()
	sameInstallation := c.organizationID != "" && c.installationID != "" &&
		record.Organization == c.organizationID && record.Installation == c.installationID
	c.identityMu.Unlock()
	if !sameInstallation || record.Binding.Session != selection.Session || record.Binding.Task != selection.Task {
		return nil, "not_found"
	}
	return c.interactionReceipt(selection.ID, record)
}

func (c *Client) interactionReceipt(id string, record interactionRecord) (json.RawMessage, string) {
	b := record.Binding
	evidence := record.Evidence
	if record.Method != "InterruptTurn" && c.cfg.AgentInteractionEvidenceFunc != nil {
		// A late native acknowledgement can improve a previously unknown or
		// delivered response without asking the provider to act again.
		fresh, code := c.cfg.AgentInteractionEvidenceFunc(record.Method, b.Session, b.Request, b.Revision, b.Digest, b.Key, record.Effect)
		if code == "" && json.Valid(fresh) {
			evidence = fresh
		}
	}
	data, err := json.Marshal(map[string]any{"interactionId": id, "sessionId": b.Session, "taskId": b.Task,
		"promptId": b.Prompt, "turnId": b.Turn, "requestId": b.Request, "revision": strconv.FormatUint(b.Revision, 10), "digest": b.Digest,
		"method": record.Method, "evidence": evidence})
	if err != nil {
		return nil, "unavailable"
	}
	return data, ""
}
