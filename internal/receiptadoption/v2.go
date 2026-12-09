package receiptadoption

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// BindingV2 appends workspace_id to the DEVICE-31 binding.
type BindingV2 struct {
	Binding
	WorkspaceID string `json:"workspace_id"`
}
type AuthorizationV2 struct {
	Version   int       `json:"version"`
	Binding   BindingV2 `json:"binding"`
	Decision  string    `json:"decision"`
	ExpiresAt int64     `json:"expires_at"`
}

// DigestV2 implements the Desktops adoption-49 binding digest, not a fence.
func DigestV2(b BindingV2) (string, error) {
	id, err := uuid.Parse(b.WorkspaceID)
	if err != nil || id.String() != b.WorkspaceID || b.WorkspaceID == b.LeaseID || !valid(b.Binding) {
		return "", ErrPending
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return "", ErrPending
	}
	hash := sha256.Sum256(append([]byte("desktops-bridge-adoption-reservation-v2\n"), raw...))
	return hex.EncodeToString(hash[:]), nil
}

// VerifyAuthorizationV2 checks the exact binding and signature. It is not an
// atomic lease fence, cannot detect rollback, and never activates a key.
func VerifyAuthorizationV2(a AuthorizationV2, signature []byte, authority ed25519.PublicKey, expected BindingV2, now time.Time) bool {
	if a.Version != 2 || a.Decision != "adopted" || a.ExpiresAt <= now.Unix() || a.ExpiresAt > now.Add(30*time.Second).Unix() || len(authority) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return false
	}
	if _, err := DigestV2(expected); err != nil {
		return false
	}
	actual, _ := json.Marshal(a.Binding)
	want, _ := json.Marshal(expected)
	if !bytes.Equal(actual, want) {
		return false
	}
	raw, err := json.Marshal(a)
	return err == nil && ed25519.Verify(authority, append([]byte("desktops-bridge-adoption-authorization-v2\n"), raw...), signature)
}
