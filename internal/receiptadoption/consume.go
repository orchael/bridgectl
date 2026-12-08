package receiptadoption

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ConsumeRequest is the exact Desktops consume-v2 signed field order.
type ConsumeRequest struct {
	OperationID        string `json:"operation_id"`
	BindingDigest      string `json:"binding_digest"`
	EffectID           string `json:"effect_id"`
	Action             string `json:"action"`
	HostIncarnation    string `json:"host_incarnation"`
	PreviousCheckpoint string `json:"previous_checkpoint_sha256"`
	NextCheckpoint     string `json:"next_checkpoint_sha256"`
}
type ConsumeObservation struct {
	State              string `json:"state"`
	OperationID        string `json:"operation_id"`
	BindingDigest      string `json:"binding_digest"`
	EffectID           string `json:"effect_id"`
	Action             string `json:"action"`
	HostIncarnation    string `json:"host_incarnation"`
	PreviousCheckpoint string `json:"previous_checkpoint_sha256"`
	Checkpoint         string `json:"checkpoint_sha256"`
	RequestDigest      string `json:"request_digest"`
}

const consumeDomain = "desktops-bridge-adoption-consume-v2\n"

func validHash(s string) bool {
	v, err := hex.DecodeString(s)
	return err == nil && len(v) == 32 && hex.EncodeToString(v) == s
}
func consumeBytes(r ConsumeRequest) ([]byte, error) {
	if !canonicalUUID(r.OperationID) || !canonicalUUID(r.EffectID) || !canonicalUUID(r.HostIncarnation) || (r.Action != "activate" && r.Action != "revoke") || !validHash(r.BindingDigest) || !validHash(r.PreviousCheckpoint) || !validHash(r.NextCheckpoint) || r.PreviousCheckpoint == r.NextCheckpoint || r.NextCheckpoint == strings.Repeat("0", 64) {
		return nil, ErrPending
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, ErrPending
	}
	return append([]byte(consumeDomain), body...), nil
}

// ConsumeClient uses the separate desktops:bridge-adoption-host credential and
// pinned independent host signer. The caller must configure verified TLS.
// Observations are historical and never authorize a local effect by themselves.
type ConsumeClient struct {
	Client        *http.Client
	Endpoint      string
	Token         string
	Signer        crypto.Signer
	HostPublicKey ed25519.PublicKey
}

func (c ConsumeClient) call(ctx context.Context, r ConsumeRequest, lookup bool) (*ConsumeObservation, error) {
	signed, err := consumeBytes(r)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "/api/machine/v2/bridge-key-adoptions/consume" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.Client == nil || c.Token == "" || len(c.Token) > 8192 || strings.ContainsAny(c.Token, " \t\r\n") || c.Signer == nil || len(c.HostPublicKey) != ed25519.PublicKeySize {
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
	method := http.MethodPost
	var body []byte
	var signature []byte
	if lookup {
		method = http.MethodGet
		q := url.Values{}
		q.Set("operationId", r.OperationID)
		q.Set("effectId", r.EffectID)
		u.RawQuery = q.Encode()
	} else {
		body, err = json.Marshal(r)
		if err != nil {
			return nil, ErrPending
		}
		signature, err = c.Signer.Sign(rand.Reader, signed, crypto.Hash(0))
		if err != nil || len(signature) != ed25519.SignatureSize || !ed25519.Verify(c.HostPublicKey, signed, signature) {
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
		req.Header.Set("X-Bridge-Adoption-Binding-Digest", r.BindingDigest)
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
	if err != nil || len(raw) > 4096 {
		return nil, ErrPending
	}
	if !uniqueConsumeJSON(raw) {
		return nil, ErrPending
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var o ConsumeObservation
	if dec.Decode(&o) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return nil, ErrPending
	}
	sum := sha256.Sum256(signed)
	if o.State != "checkpoint_recorded" || o.OperationID != r.OperationID || o.BindingDigest != r.BindingDigest || o.EffectID != r.EffectID || o.Action != r.Action || o.HostIncarnation != r.HostIncarnation || o.PreviousCheckpoint != r.PreviousCheckpoint || o.Checkpoint != r.NextCheckpoint || o.RequestDigest != hex.EncodeToString(sum[:]) {
		return nil, ErrPending
	}
	return &o, nil
}

// Consume sends one attempt; unknown outcomes must be reconciled via Lookup.
func (c ConsumeClient) Consume(ctx context.Context, r ConsumeRequest) (*ConsumeObservation, error) {
	return c.call(ctx, r, false)
}

// Lookup uses the same original operation, effect and complete payload for
// comparison. It does not treat a historical checkpoint as a current lease.
func (c ConsumeClient) Lookup(ctx context.Context, r ConsumeRequest) (*ConsumeObservation, error) {
	return c.call(ctx, r, true)
}

// Consume responses are flat objects; reject duplicate fields and trailing
// values before typed decoding so no intermediary can reinterpret a binding.
func uniqueConsumeJSON(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		token, err = d.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return false
		}
	}
	token, err = d.Token()
	if err != nil || token != json.Delim('}') {
		return false
	}
	return errors.Is(d.Decode(new(any)), io.EOF)
}
