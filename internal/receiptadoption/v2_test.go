package receiptadoption

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"
)

func TestV2AuthorizationBindsWorkspaceAndGeneration(t *testing.T) {
	authority, private, _ := ed25519.GenerateKey(rand.Reader)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	b := BindingV2{Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(pub), PublicKey: pub}, WorkspaceID: "00000000-0000-4000-8000-000000000001"}
	now := time.Unix(1700000000, 0)
	a := AuthorizationV2{Version: 2, Binding: b, Decision: "adopted", ExpiresAt: now.Add(20 * time.Second).Unix()}
	raw, _ := json.Marshal(a)
	sig := ed25519.Sign(private, append([]byte("desktops-bridge-adoption-authorization-v2\n"), raw...))
	if !VerifyAuthorizationV2(a, sig, authority, b, now) {
		t.Fatal("valid authorization rejected")
	}
	wrong := b
	wrong.WorkspaceID = "00000000-0000-4000-8000-000000000002"
	if VerifyAuthorizationV2(a, sig, authority, wrong, now) {
		t.Fatal("workspace substitution")
	}
	wrong = b
	wrong.Generation++
	if VerifyAuthorizationV2(a, sig, authority, wrong, now) {
		t.Fatal("stale generation")
	}
	if VerifyAuthorizationV2(a, sig, authority, b, now.Add(time.Minute)) {
		t.Fatal("expired authorization")
	}
	d1, err := DigestV2(b)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := DigestV2(wrong)
	if err != nil || d1 == d2 {
		t.Fatal("generation missing from digest")
	}
}
