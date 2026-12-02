package receiptadoption

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/google/uuid"
)

// ReservationDigest matches the Desktops adoption-47 reserve digest. It does
// not establish a current lease or authorize a decision.
func ReservationDigest(binding Binding, workspaceID string) (string, error) {
	id, err := uuid.Parse(workspaceID)
	if err != nil || id.String() != workspaceID || workspaceID == binding.LeaseID || !valid(binding) {
		return "", ErrPending
	}
	payload, err := json.Marshal(struct {
		Binding     Binding `json:"binding"`
		WorkspaceID string  `json:"workspace_id"`
	}{binding, workspaceID})
	if err != nil {
		return "", ErrPending
	}
	sum := sha256.Sum256(append([]byte("desktops-bridge-adoption-reservation-v1\n"), payload...))
	return hex.EncodeToString(sum[:]), nil
}
