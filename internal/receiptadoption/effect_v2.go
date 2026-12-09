package receiptadoption

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// EffectFenceV2 matches the Desktops signed effect fence. A valid signature is
// historical evidence, not authority to apply an effect after lease loss.
type EffectFenceV2 struct {
	Version      int       `json:"version"`
	Binding      BindingV2 `json:"binding"`
	Action       string    `json:"action"`
	EffectID     string    `json:"effect_id"`
	ActivationID *string   `json:"activation_id"`
	ExpiresAt    *int64    `json:"expires_at"`
}
type HostReceiptV2 struct {
	Version          int       `json:"version"`
	Binding          BindingV2 `json:"binding"`
	Action           string    `json:"action"`
	EffectID         string    `json:"effect_id"`
	ActivationID     *string   `json:"activation_id"`
	CheckpointSHA256 string    `json:"checkpoint_sha256"`
}

func canonicalUUID(s string) bool { v, e := uuid.Parse(s); return e == nil && v.String() == s }
func equalBindingV2(a, b BindingV2) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
func verifySignedV2(domain string, v any, sig []byte, pub ed25519.PublicKey) bool {
	raw, err := json.Marshal(v)
	return err == nil && len(pub) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, append([]byte(domain), raw...), sig)
}

// VerifyEffectFenceV2 verifies exact scope and signature only. Callers must
// still establish an atomic current-lease and anti-rollback fence.
func VerifyEffectFenceV2(f EffectFenceV2, sig []byte, authority ed25519.PublicKey, expected BindingV2, now time.Time) bool {
	if f.Version != 2 || !equalBindingV2(f.Binding, expected) || !canonicalUUID(f.EffectID) || bytes.Equal(authority, expected.PublicKey) {
		return false
	}
	if _, err := DigestV2(expected); err != nil {
		return false
	}
	if f.ActivationID != nil && !canonicalUUID(*f.ActivationID) {
		return false
	}
	switch f.Action {
	case "activate":
		if f.ActivationID == nil || *f.ActivationID != f.EffectID || f.ExpiresAt == nil || *f.ExpiresAt <= now.Unix() || *f.ExpiresAt > now.Add(30*time.Second).Unix() {
			return false
		}
	case "revoke":
		if f.ExpiresAt != nil {
			return false
		}
	default:
		return false
	}
	return verifySignedV2("desktops-bridge-adoption-fence-v2\n", f, sig, authority)
}

// VerifyHostReceiptV2 checks wire integrity against an independent host key.
// It does not establish the truth of the signed checkpoint or process exit.
func VerifyHostReceiptV2(r HostReceiptV2, sig []byte, verifier, authority ed25519.PublicKey, f EffectFenceV2) bool {
	if r.Version != 2 || !equalBindingV2(r.Binding, f.Binding) || r.EffectID != f.EffectID || (r.Action == "activated" && f.Action != "activate") || (r.Action == "revoked" && f.Action != "revoke") || (r.Action != "activated" && r.Action != "revoked") || (r.ActivationID == nil) != (f.ActivationID == nil) || (r.ActivationID != nil && *r.ActivationID != *f.ActivationID) || len(verifier) != ed25519.PublicKeySize || bytes.Equal(verifier, authority) || bytes.Equal(verifier, f.Binding.PublicKey) {
		return false
	}
	checkpoint, err := hex.DecodeString(r.CheckpointSHA256)
	if err != nil || len(checkpoint) != 32 || hex.EncodeToString(checkpoint) != r.CheckpointSHA256 {
		return false
	}
	return verifySignedV2("bridge-host-adoption-receipt-v2\n", r, sig, verifier)
}
