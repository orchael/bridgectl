package receiptadoption

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const hostEffectDomain = "desktops-bridge-host-effect-v2\n"
const hostEffectPath = "/api/machine/v2/bridge-key-adoptions/effects"

// HostEffectRequest is signed in the exact field order used by Desktops.
type HostEffectRequest struct {
	OperationID     string `json:"operation_id"`
	BindingDigest   string `json:"binding_digest"`
	EffectID        string `json:"effect_id"`
	HostIncarnation string `json:"host_incarnation"`
	Checkpoint      string `json:"checkpoint_sha256"`
	Action          string `json:"action"`
	SessionID       string `json:"session_id"`
	PayloadDigest   string `json:"payload_sha256"`
}

type HostEffectTarget struct {
	LeaseID        string
	Generation     int64
	WorkspaceID    string
	InstallationID string
}

type HostEffectObservation struct {
	State          string `json:"state"`
	EffectID       string `json:"effect_id"`
	OperationID    string `json:"operation_id"`
	LeaseID        string `json:"lease_id"`
	Generation     int64  `json:"generation"`
	WorkspaceID    string `json:"workspace_id"`
	InstallationID string `json:"installation_id"`
	SessionID      string `json:"session_id"`
	Action         string `json:"action"`
	Checkpoint     string `json:"checkpoint_sha256"`
	PayloadDigest  string `json:"payload_sha256"`
}

// HostEffectClient reserves or looks up historical effects. A reservation is
// not a held lease, a rollback anchor, or permission to dispatch a process.
type HostEffectClient struct {
	Client        *http.Client
	Endpoint      string
	Token         string
	Signer        crypto.Signer
	HostPublicKey ed25519.PublicKey
}

func (c HostEffectClient) call(ctx context.Context, request HostEffectRequest, target HostEffectTarget, lookup bool) (*HostEffectObservation, error) {
	if ctx == nil || !canonicalUUID(request.OperationID) || !canonicalUUID(request.EffectID) || !canonicalUUID(request.HostIncarnation) || !canonicalUUID(request.SessionID) || !canonicalUUID(target.LeaseID) || !canonicalUUID(target.WorkspaceID) || !canonicalUUID(target.InstallationID) || target.Generation <= 0 || (request.Action != "start" && request.Action != "input") || !validHash(request.BindingDigest) || !validHash(request.Checkpoint) || !validHash(request.PayloadDigest) {
		return nil, ErrPending
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != hostEffectPath || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.Client == nil || c.Token == "" || len(c.Token) > 8192 || strings.ContainsAny(c.Token, " \t\r\n") || c.Signer == nil || len(c.HostPublicKey) != ed25519.PublicKeySize {
		return nil, ErrPending
	}
	if c.Client.Transport != nil {
		transport, ok := c.Client.Transport.(*http.Transport)
		if !ok || (transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify) {
			return nil, ErrPending
		}
	}
	public, ok := c.Signer.Public().(ed25519.PublicKey)
	if !ok || !bytes.Equal(public, c.HostPublicKey) {
		return nil, ErrPending
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, ErrPending
	}
	method := http.MethodPost
	var signature []byte
	if lookup {
		method = http.MethodGet
		q := url.Values{}
		q.Set("operationId", request.OperationID)
		q.Set("effectId", request.EffectID)
		q.Set("hostIncarnation", request.HostIncarnation)
		u.RawQuery = q.Encode()
		body = nil
	} else {
		signed := append([]byte(hostEffectDomain), body...)
		signature, err = c.Signer.Sign(rand.Reader, signed, crypto.Hash(0))
		if err != nil || !ed25519.Verify(c.HostPublicKey, signed, signature) {
			return nil, ErrPending
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, ErrPending
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if lookup {
		req.Header.Set("X-Bridge-Adoption-Binding-Digest", request.BindingDigest)
		req.Header.Set("X-Bridge-Adoption-Checkpoint", request.Checkpoint)
	} else {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Bridge-Adoption-Host-Signature", base64.StdEncoding.EncodeToString(signature))
	}
	client := *c.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout == 0 || client.Timeout > 10*time.Second {
		client.Timeout = 10 * time.Second
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, ErrPending
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusConflict {
		return nil, ErrConflict
	}
	if res.StatusCode != http.StatusOK {
		return nil, ErrPending
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(raw) > 4096 || !uniqueConsumeJSON(raw) {
		return nil, ErrPending
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var o HostEffectObservation
	if dec.Decode(&o) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return nil, ErrPending
	}
	if o.State == "revoked" || o.State == "sealed" {
		return nil, ErrStale
	}
	if o.State != "reserved" || o.EffectID != request.EffectID || o.OperationID != request.OperationID || o.LeaseID != target.LeaseID || o.Generation != target.Generation || o.WorkspaceID != target.WorkspaceID || o.InstallationID != target.InstallationID || o.SessionID != request.SessionID || o.Action != request.Action || o.Checkpoint != request.Checkpoint || o.PayloadDigest != request.PayloadDigest {
		return nil, ErrPending
	}
	return &o, nil
}

// Reserve sends a single signed request. Reconcile uncertain replies by Lookup.
func (c HostEffectClient) Reserve(ctx context.Context, request HostEffectRequest, target HostEffectTarget) (*HostEffectObservation, error) {
	return c.call(ctx, request, target, false)
}

// Lookup checks the original full effect and target; it never dispatches it.
func (c HostEffectClient) Lookup(ctx context.Context, request HostEffectRequest, target HostEffectTarget) (*HostEffectObservation, error) {
	return c.call(ctx, request, target, true)
}
