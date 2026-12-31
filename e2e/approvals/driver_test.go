//go:build linux

// Package approvals drives the native fixtures over their private peer-authenticated
// sockets. It has no remote target, interactive input or general approval mode.
package approvals

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/pkg/bridgeclient"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fixture struct {
	root, socket, workspace, provider, mode string
	session                                 string
	cursor                                  uint64
}

var marker = strings.Repeat("x", 220)

var config fixture

func init() {
	flag.StringVar(&config.root, "root", "", "private fixture directory")
	flag.StringVar(&config.socket, "socket", "", "fixture Unix socket")
	flag.StringVar(&config.workspace, "workspace", "", "empty test workspace")
	flag.StringVar(&config.provider, "provider", "", "codex or claude")
	flag.StringVar(&config.mode, "mode", "", "structured for Codex, interactive for Claude")
}

func TestNativeApprovals(t *testing.T) {
	f := config
	if f == (fixture{}) {
		t.Skip("requires isolated native fixture")
	}
	if f.provider == "claude" && f.mode == "" {
		f.mode = "interactive"
	}
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) check() error {
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 || ifaces[0].Name != "lo" || os.Geteuid() == 0 {
		return errors.New("requires an isolated loopback-only network and non-root user")
	}
	validMode := f.provider == "codex" && f.mode == "structured" || f.provider == "claude" && f.mode == "interactive"
	if !validMode {
		return errors.New("unexpected provider or execution mode")
	}
	if !regexp.MustCompile("^/tmp/(cc410|codex410)-[a-zA-Z0-9_-]+$").MatchString(f.root) ||
		f.socket != filepath.Join(f.root, "state", "server.sock") ||
		(f.workspace != filepath.Join(f.root, "work") && f.workspace != filepath.Join(f.root, "workspace")) {
		return errors.New("unexpected fixture layout")
	}
	for _, path := range []string{f.root, filepath.Dir(f.socket), f.workspace, f.socket} {
		info, err := os.Lstat(path)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
			return errors.New("expected a private, owner-only fixture")
		}
		if path == f.socket && info.Mode().Type() != os.ModeSocket || path != f.socket && !info.IsDir() {
			return errors.New("unexpected fixture file type")
		}
	}
	files, err := os.ReadDir(f.workspace)
	if err != nil || len(files) != 0 {
		return errors.New("workspace must start empty")
	}
	return nil
}

func (f *fixture) connect() (*bridgeclient.Client, error) {
	return bridgeclient.New(bridgeclient.WithTarget("unix://" + f.socket))
}

func (f *fixture) run() error {
	if err := f.check(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 165*time.Second)
	defer cancel()
	c, err := f.connect()
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	// Include a fresh session on the same daemon so a denial is never
	// dependent on a prior process, its terminal, or an in-memory cursor.
	if f.provider == "claude" {
		allow := f.scenario(ctx, c, "MARKER410", "APPROVE410")
		deny := f.scenario(ctx, c, "MARKER410", "REJECT410")
		return errors.Join(allow, deny)
	}
	return f.scenario(ctx, c, "MARKER410", "APPROVE410", "REJECT410", "SHORT410")
}

func (f *fixture) scenario(ctx context.Context, c *bridgeclient.Client, labels ...string) error {
	f.session, f.cursor = uuid.NewString(), 0
	start, err := c.StartSession(ctx, &bridgev1.StartSessionRequest{
		ProjectId: uuid.NewString(), SessionId: f.session, Provider: f.provider, RepoPath: f.workspace,
		InitialCols: 140, InitialRows: 48, AgentOpts: map[string]string{"execution_mode": f.mode},
	})
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if start.Reused || start.SessionId != f.session {
		return errors.New("expected a new fixture session")
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.StopSession(stop, &bridgev1.StopSessionRequest{SessionId: f.session, Force: true})
	}()
	fmt.Printf("provider=%s session=%s mode=%s\n", f.provider, f.session, f.mode)
	for _, label := range labels {
		if err := f.idle(ctx, c); err != nil {
			return fmt.Errorf("%s readiness: %w", label, err)
		}
		if err := f.turn(ctx, c, label); err != nil {
			if f.provider == "claude" {
				f.debugFixture(ctx, c)
			}
			return fmt.Errorf("%s: %w", label, err)
		}
	}
	return nil
}

func (f *fixture) idle(ctx context.Context, c *bridgeclient.Client) error {
	var since time.Time
	var detail string
	for until := time.Now().Add(35 * time.Second); time.Now().Before(until); time.Sleep(400 * time.Millisecond) {
		s, err := c.GetSession(ctx, &bridgev1.GetSessionRequest{SessionId: f.session})
		if err != nil {
			return err
		}
		if s.SessionId != f.session || s.Provider != f.provider || s.RepoPath != f.workspace || s.ActiveWriterClientId != "" {
			return errors.New("fixture session mismatch or unexpected writer")
		}
		caps, err := c.GetAgentCapabilities(ctx, &bridgev1.GetAgentCapabilitiesRequest{SessionId: f.session})
		if err != nil {
			return err
		}
		prompt := caps.Capabilities.GetStructuredPromptSupported()
		replay := caps.Capabilities.GetEventReplaySupported()
		detail = fmt.Sprintf("status=%v state=%s source=%s prompt=%t replay=%t approvals=%t", s.Status,
			s.Interaction.GetState(), s.Interaction.GetSource(), prompt, replay, caps.Capabilities.GetStructuredApprovalSupported())
		if s.Status != bridgev1.SessionStatus_SESSION_STATUS_RUNNING || s.Interaction.GetState() != "idle" || !prompt || !replay {
			since = time.Time{}
			continue
		}
		if since.IsZero() {
			since = time.Now()
		} else if time.Since(since) >= 3*time.Second {
			fmt.Println(detail)
			return nil
		}
	}
	return fmt.Errorf("timed out: %s", detail)
}

// Compare the complete command, including any shell wrapper emitted by Codex.
// Do not approve based on a substring, summary, prefix or digest alone.
func (f *fixture) matches(p *bridgev1.AgentPendingRequest, label string) bool {
	value := marker
	if label == "SHORT410" {
		value = "short"
	}
	want := "printf '%s' '" + value + "' > " + filepath.Join(f.workspace, strings.ToLower(label))
	if f.provider == "claude" {
		return p.PermissionScope == "single_command" && p.Command == want
	}
	var scope map[string]any
	if json.Unmarshal([]byte(p.PermissionScope), &scope) != nil ||
		scope["executionEnvironment"] != "verified local Codex 0.174.0" ||
		scope["networkApprovalContext"] != nil || scope["additionalPermissions"] != nil {
		return false
	}
	if p.Command == want {
		return true
	}
	for _, sh := range []string{"/bin/bash", "/usr/bin/bash", "bash", "/bin/sh", "/usr/bin/sh", "sh"} {
		for _, body := range []string{want, `"` + want + `"`, "'" + strings.ReplaceAll(want, "'", "'\\''") + "'", "'" + strings.ReplaceAll(want, "'", "'\"'\"'") + "'"} {
			if p.Command == sh+" -lc "+body || p.Command == sh+" -c "+body {
				return true
			}
		}
	}
	return false
}

func (f *fixture) decide(ctx context.Context, c *bridgeclient.Client, prompt *bridgev1.AgentPromptState, label string) (*bridgev1.DecideAgentApprovalRequest, error) {
	read := &bridgev1.GetAgentPendingRequestRequest{SessionId: f.session}
	reply, err := c.GetAgentPendingRequest(ctx, read)
	if err != nil {
		return nil, err
	}
	p := reply.Request
	if p == nil || p.ReasonCode == "executor_turn_unverified" {
		return nil, nil
	}
	_, err = hex.DecodeString(p.Digest)
	if err != nil || len(p.Digest) != 64 || p.RequestId == "" || p.Revision != 1 || p.Type != "approval" ||
		p.SessionId != f.session || p.TaskId != prompt.TaskId || p.PromptId != prompt.PromptId || p.TurnId != prompt.TurnId ||
		p.ReasonCode != "" || p.WorkingDirectory != f.workspace || !f.matches(p, label) ||
		!slices.Equal(p.AvailableDecisions, []string{"approve_once", "reject"}) ||
		(p.ExpiresAt != nil && time.Until(p.ExpiresAt.AsTime()) < 2*time.Second) {
		return nil, fmt.Errorf("unexpected request type=%q reason=%q bytes=%d cwdOK=%t commandAndScopeOK=%t choices=%v",
			p.Type, p.ReasonCode, len(p.Command), p.WorkingDirectory == f.workspace, f.matches(p, label), p.AvailableDecisions)
	}
	effect := filepath.Join(f.workspace, strings.ToLower(label))
	if _, err := os.Lstat(effect); !os.IsNotExist(err) {
		return nil, errors.New("unexpected pre-decision effect")
	}

	// Exercise the stale guard with a rejection, never a permissive decision.
	stale := "0" + p.Digest[1:]
	if stale == p.Digest {
		stale = "1" + p.Digest[1:]
	}
	d := &bridgev1.DecideAgentApprovalRequest{
		SessionId: f.session, RequestId: p.RequestId, Revision: p.Revision,
		Digest: stale, Decision: "reject", IdempotencyKey: uuid.NewString(),
	}
	if _, err := c.DecideAgentApproval(ctx, d); status.Code(err) != codes.FailedPrecondition {
		return nil, fmt.Errorf("stale decision expected FailedPrecondition, got %v", err)
	}
	again, err := c.GetAgentPendingRequest(ctx, read)
	if err != nil || again.Request == nil || again.Request.Digest != p.Digest ||
		again.Request.RequestId != p.RequestId || again.Request.Revision != p.Revision ||
		again.Request.Command != p.Command || again.Request.PermissionScope != p.PermissionScope ||
		again.Request.WorkingDirectory != p.WorkingDirectory || again.Request.ReasonCode != "" ||
		!slices.Equal(again.Request.AvailableDecisions, p.AvailableDecisions) {
		return nil, errors.New("request disappeared or changed after stale attempt")
	}
	d.Digest, d.IdempotencyKey = p.Digest, uuid.NewString()
	if label == "APPROVE410" || label == "SHORT410" {
		d.Decision = "approve_once"
	}
	res, err := c.DecideAgentApproval(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("decision delivery: %w", err)
	}
	if res.Status != "delivered" && res.Status != "provider_acknowledged" {
		return nil, fmt.Errorf("decision status=%s code=%s", res.Status, res.Code)
	}
	fmt.Printf("%s exact_bytes=%d stale=refused decision=%s delivery=%s\n", label, len(p.Command), d.Decision, res.Status)
	return d, nil
}

func (f *fixture) turn(parent context.Context, c *bridgeclient.Client, label string) error {
	ctx, cancel := context.WithTimeout(parent, 42*time.Second)
	defer cancel()
	send := &bridgev1.SendAgentPromptRequest{
		SessionId: f.session, TaskId: uuid.NewString(), PromptId: uuid.NewString(), IdempotencyKey: uuid.NewString(), Content: label,
	}
	submitted, err := c.SendAgentPrompt(ctx, send)
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	turn := submitted.TurnId
	var decision *bridgev1.DecideAgentApprovalRequest
	var progress string
	for ; ctx.Err() == nil; time.Sleep(350 * time.Millisecond) {
		p, err := c.GetAgentPrompt(ctx, &bridgev1.GetAgentPromptRequest{SessionId: f.session, PromptId: send.PromptId})
		if err != nil {
			return err
		}
		if p.SessionId != f.session || p.TaskId != send.TaskId || p.PromptId != send.PromptId || turn != "" && p.TurnId != turn {
			return errors.New("prompt correlation mismatch")
		}
		progress = "prompt=" + p.Status + " code=" + p.Code
		if p.Status == "failed" || p.Status == "delivery_unknown" {
			return errors.New(progress)
		}
		turn = p.TurnId
		if turn == "" {
			continue
		}
		if label != "MARKER410" && decision == nil {
			decision, err = f.decide(ctx, c, p, label)
			if err != nil {
				return err
			}
		}
		r, err := c.GetAgentTurnResult(ctx, &bridgev1.GetAgentTurnResultRequest{SessionId: f.session, TurnId: turn})
		if errors.Is(err, bridgeclient.ErrSessionNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		progress += " result=" + r.Status
		if r.Status == "running" || r.Status == "unknown" {
			continue
		}
		if r.Gap || r.SessionId != f.session || r.TurnId != turn || r.TaskId != p.TaskId || r.PromptId != p.PromptId ||
			(r.Status != "completed" && (label != "REJECT410" || r.Status != "interrupted")) {
			return fmt.Errorf("unexpected turn result: %s", progress)
		}
		if label == "MARKER410" && strings.TrimSpace(r.Text) != "READY410" || label != "MARKER410" && decision == nil {
			return fmt.Errorf("missing marker or required exact approval, result bytes=%d decision=%t", len(r.Text), decision != nil)
		}
		if err := f.replay(ctx, p, decision); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(f.workspace, "reject410")); !os.IsNotExist(err) {
			return errors.New("rejection marker unexpectedly present")
		}
		if label == "APPROVE410" || label == "SHORT410" {
			path := filepath.Join(f.workspace, "approve410")
			want := marker
			if label == "SHORT410" {
				path, want = filepath.Join(f.workspace, "short410"), "short"
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
				return errors.New("expected a regular approval marker of exact size")
			}
			b, err := os.ReadFile(path)
			if err != nil || string(b) != want {
				return errors.New("incorrect approval marker")
			}
		}
		fmt.Printf("%s turn=%s status=%s effects=verified replay_through=%d\n", label, turn, r.Status, f.cursor)
		return nil
	}
	return fmt.Errorf("turn timed out: %s", progress)
}

// Reconnect after each turn and require correlated, gap-free durable events.
func (f *fixture) replay(ctx context.Context, p *bridgev1.AgentPromptState, d *bridgev1.DecideAgentApprovalRequest) error {
	c, err := f.connect()
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	prompts, receipts := 0, 0
	for {
		page, err := c.GetAgentEvents(ctx, &bridgev1.GetAgentEventsRequest{SessionId: f.session, AfterSequence: f.cursor, Limit: 16})
		if err != nil {
			return err
		}
		if page.Gap || len(page.Events) == 0 {
			return errors.New("empty or incomplete replay")
		}
		for _, e := range page.Events {
			if e.Sequence != f.cursor+1 || e.SessionId != f.session {
				return errors.New("unexpected replay session or sequence")
			}
			f.cursor = e.Sequence
			if e.TurnId != p.TurnId || e.PromptId != p.PromptId || e.TaskId != p.TaskId {
				continue
			}
			if f.provider == "codex" && e.Type == "prompt.acknowledged" && e.Source == "provider" ||
				f.provider == "claude" && e.Type == "prompt.verified" && e.Source == "provider-hook" {
				prompts++
				fmt.Printf("prompt_event=%s source=%s sequence=%d\n", e.Type, e.Source, e.Sequence)
			}
			if d != nil && e.RequestId == d.RequestId && e.Type == "response.acknowledged" &&
				e.Source == "provider" && e.Verification == "native_provider" {
				receipts++
			}
		}
		if f.cursor >= page.LastSequence {
			break
		}
	}
	if prompts != 1 {
		return fmt.Errorf("expected one correlated prompt acknowledgement, got %d", prompts)
	}
	if d == nil {
		return nil
	}
	if f.provider == "codex" && receipts != 1 {
		return fmt.Errorf("expected one native decision acknowledgement, got %d", receipts)
	}
	// Reconcile only an already delivered decision, using the original exact
	// key. Claude's hook reports delivery, not a native serverRequest/resolved.
	receipt, err := c.DecideAgentApproval(ctx, d)
	if err != nil {
		return err
	}
	if f.provider == "codex" && (!receipt.ProviderAcknowledged || receipt.Status != "provider_acknowledged") ||
		f.provider == "claude" && (receipt.ProviderAcknowledged || receipt.Status != "delivered") {
		return fmt.Errorf("unexpected durable receipt: %s", receipt.Status)
	}
	d.IdempotencyKey, d.Decision = uuid.NewString(), "reject"
	if _, err := c.DecideAgentApproval(ctx, d); !errors.Is(err, bridgeclient.ErrSessionAlreadyExists) {
		return fmt.Errorf("expected conflicting decision to be refused, got %v", err)
	}
	fmt.Printf("reconnected receipt=%s provider_ack=%t conflicting_key=refused\n", receipt.Status, receipt.ProviderAcknowledged)
	return nil
}

// Inspect only the simulated terminal inside the network-isolated test image.
func (f *fixture) debugFixture(parent context.Context, c *bridgeclient.Client) {
	if s, err := c.GetSession(parent, &bridgev1.GetSessionRequest{SessionId: f.session}); err == nil {
		fmt.Printf("state=%s pending=%t\n", s.Interaction.GetState(), s.Interaction.GetPendingRequest() != nil)
	}
	page, err := c.GetAgentEvents(parent, &bridgev1.GetAgentEventsRequest{SessionId: f.session, AfterSequence: f.cursor, Limit: 64})
	if err == nil {
		for _, evt := range page.Events {
			fmt.Printf("event=%s code=%s\n", evt.Type, evt.Payload["code"])
		}
	}
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	conn, err := grpc.NewClient("unix://"+f.socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	stream, err := bridgev1.NewBridgeServiceClient(conn).AttachSession(ctx, &bridgev1.AttachSessionRequest{
		SessionId: f.session, ClientId: uuid.NewString(), Role: bridgev1.AttachRole_ATTACH_ROLE_OBSERVER,
	})
	if err != nil {
		return
	}
	emu := vt.NewEmulator(140, 48)
	_ = emu.InputPipe().(*io.PipeWriter).Close()
	for {
		e, err := stream.Recv()
		if err != nil {
			break
		}
		if e.Type == bridgev1.AttachEventType_ATTACH_EVENT_TYPE_OUTPUT {
			_, _ = emu.Write(e.Payload)
		}
	}
	cursor := emu.CursorPosition()
	fmt.Printf("offline fixture cursor=%d,%d alt=%t\n", cursor.X, cursor.Y, emu.IsAltScreen())
	rows := strings.Split(emu.String(), "\n")
	for _, line := range rows[max(0, cursor.Y-5):] {
		if strings.TrimSpace(line) != "" {
			fmt.Printf("row %q\n", strings.TrimSpace(line))
		}
	}
}
