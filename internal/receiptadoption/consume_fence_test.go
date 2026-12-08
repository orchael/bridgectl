package receiptadoption

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPrepareConsumeExactFence(t *testing.T) {
	authority, private, _ := ed25519.GenerateKey(rand.Reader)
	device, _, _ := ed25519.GenerateKey(rand.Reader)
	op := "00000000-0000-4000-8000-000000000001"
	workspace := "00000000-0000-4000-8000-000000000002"
	effect := "00000000-0000-4000-8000-000000000003"
	host := "00000000-0000-4000-8000-000000000004"
	b := BindingV2{Binding: Binding{OperationID: op, TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "host", ImageID: "image", DeviceID: "device", KeyID: KeyID(device), PublicKey: device}, WorkspaceID: workspace}
	now := time.Unix(1700000000, 0)
	expiry := now.Add(20 * time.Second).Unix()
	f := EffectFenceV2{Version: 2, Binding: b, Action: "activate", EffectID: effect, ActivationID: &effect, ExpiresAt: &expiry}
	body, _ := json.Marshal(f)
	signature := ed25519.Sign(private, append([]byte("desktops-bridge-adoption-fence-v2\n"), body...))
	previous, next := strings.Repeat("0", 64), strings.Repeat("a", 64)
	req, err := PrepareConsume(f, signature, authority, b, host, previous, next, now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := DigestV2(b)
	if req.OperationID != op || req.EffectID != effect || req.BindingDigest != digest || req.Action != "activate" || req.HostIncarnation != host {
		t.Fatalf("wrong request: %+v", req)
	}
	changed := b
	changed.Generation++
	if _, err := PrepareConsume(f, signature, authority, changed, host, previous, next, now); err == nil {
		t.Fatal("accepted stale generation")
	}
	changed = b
	changed.WorkspaceID = "00000000-0000-4000-8000-000000000005"
	if _, err := PrepareConsume(f, signature, authority, changed, host, previous, next, now); err == nil {
		t.Fatal("accepted workspace substitution")
	}
	changed = b
	changed.TenantID = "other"
	if _, err := PrepareConsume(f, signature, authority, changed, host, previous, next, now); err == nil {
		t.Fatal("accepted tenant substitution")
	}
	if _, err := PrepareConsume(f, signature, authority, b, host, previous, next, now.Add(time.Minute)); err == nil {
		t.Fatal("accepted expired activation")
	}
	if _, err := PrepareConsume(f, signature, authority, b, host, previous, previous, now); err == nil {
		t.Fatal("accepted unchanged checkpoint")
	}
	revocationID := "00000000-0000-4000-8000-000000000006"
	revocation := EffectFenceV2{Version: 2, Binding: b, Action: "revoke", EffectID: revocationID, ActivationID: &effect}
	body, _ = json.Marshal(revocation)
	revocationSignature := ed25519.Sign(private, append([]byte("desktops-bridge-adoption-fence-v2\n"), body...))
	revocationRequest, err := PrepareConsume(revocation, revocationSignature, authority, b, host, previous, next, now.Add(time.Hour))
	if err != nil || revocationRequest.Action != "revoke" || revocationRequest.EffectID != revocationID {
		t.Fatalf("revocation request: %+v %v", revocationRequest, err)
	}
	signature[0] ^= 1
	if _, err := PrepareConsume(f, signature, authority, b, host, previous, next, now); err == nil {
		t.Fatal("accepted forged fence")
	}
}
