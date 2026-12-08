package receiptadoption

import (
	"crypto/ed25519"
	"testing"
)

func TestReservationDigestWorkspaceBinding(t *testing.T) {
	pub := make(ed25519.PublicKey, ed25519.PublicKeySize)
	b := Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(pub), PublicKey: pub}
	got, err := ReservationDigest(b, "00000000-0000-4000-8000-000000000001")
	if err != nil || got != "e1db9bbe62255691a17e8e4991344a5d3194c6ca65d7c0923df5a98050c66605" {
		t.Fatalf("digest %q: %v", got, err)
	}
	other, err := ReservationDigest(b, "00000000-0000-4000-8000-000000000002")
	if err != nil || other == got {
		t.Fatal("workspace substitution")
	}
	if _, err := ReservationDigest(b, "invalid"); err == nil {
		t.Fatal("accepted invalid workspace")
	}
}
