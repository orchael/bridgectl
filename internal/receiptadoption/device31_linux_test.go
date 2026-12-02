//go:build linux

package receiptadoption

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDevice31LoaderExactBindingAndPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b := Binding{OperationID: "00000000-0000-4000-8000-000000000001", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(pub), PublicKey: pub}
	staged := device31File{Binding: device31Binding{OperationID: b.OperationID, Challenge: strings.Repeat("ab", 32), TenantID: b.TenantID, ProvisionJobID: b.ProvisionJobID, BindJobID: b.BindJobID, LeaseID: b.LeaseID, Generation: b.Generation, InstanceID: b.InstanceID, ImageID: b.ImageID, DeviceID: b.DeviceID, OrganizationID: b.OrganizationID, InstallationID: b.InstallationID}, Seed: base64.StdEncoding.EncodeToString(private.Seed())}
	raw, err := json.Marshal(staged)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, b.OperationID+".json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	owner := uint32(os.Geteuid())
	signer, err := loadDevice31KeyAt(dir, b, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer signer.Close()
	msg := []byte("bridge-daemon-adoption-evidence-v1\nexample")
	sig, err := signer.Sign(rand.Reader, msg, crypto.Hash(0))
	if err != nil || !ed25519.Verify(pub, msg, sig) {
		t.Fatal("signature rejected")
	}
	if _, err := signer.Sign(rand.Reader, []byte("arbitrary"), crypto.Hash(0)); err == nil {
		t.Fatal("signed unrelated payload")
	}
	for _, change := range []func(*Binding){func(v *Binding) { v.TenantID = "other" }, func(v *Binding) { v.InstallationID = "other" }, func(v *Binding) { v.Generation++ }, func(v *Binding) { v.OperationID = "../../invalid" }} {
		bad := b
		change(&bad)
		if _, err := loadDevice31KeyAt(dir, bad, owner); err == nil {
			t.Fatal("accepted substituted binding")
		}
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	bad := b
	bad.PublicKey = other
	bad.KeyID = KeyID(other)
	if _, err := loadDevice31KeyAt(dir, bad, owner); err == nil {
		t.Fatal("accepted substituted key")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDevice31KeyAt(dir, b, owner); err == nil {
		t.Fatal("accepted unsafe permissions")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", path); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDevice31KeyAt(dir, b, owner); err == nil {
		t.Fatal("accepted symlink")
	}
}
