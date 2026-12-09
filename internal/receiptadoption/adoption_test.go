//go:build linux

package receiptadoption

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

type unavailableSigner struct{ public ed25519.PublicKey }

func (s unavailableSigner) Public() crypto.PublicKey { return s.public }
func (s unavailableSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, errors.New("offline")
}

func TestDecisionJournal(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	authority, authorityPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	a := Authorization{Version: 1, Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(public), PublicKey: public}, Decision: "adopted", ExpiresAt: now.Add(20 * time.Second).Unix()}
	sign := func(a Authorization) []byte {
		m, e := AuthorizationBytes(a)
		if e != nil {
			t.Fatal(e)
		}
		return ed25519.Sign(authorityPrivate, m)
	}
	sig := sign(a)
	if _, err := j.Decide(a, sig, authority, unavailableSigner{public}, now); !errors.Is(err, ErrPending) {
		t.Fatalf("signer unavailable: %v", err)
	}
	first, err := j.Decide(a, sig, authority, private, now)
	if err != nil || !Verify(*first, authority) {
		t.Fatalf("first: %+v %v", first, err)
	}
	looked, err := j.Lookup(a, sig, authority)
	if err != nil || !bytes.Equal(first.Signature, looked.Signature) {
		t.Fatalf("lookup: %+v %v", looked, err)
	}
	wrongSig := append([]byte(nil), sig...)
	wrongSig[0] ^= 1
	if _, err := j.Lookup(a, wrongSig, authority); !errors.Is(err, ErrPending) {
		t.Fatalf("unauthenticated lookup: %v", err)
	}
	// A lost response is reconciled from the committed journal after restart and expiry.
	j, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(struct {
		Authorization Authorization
		Signature     []byte
		Authority     []byte
	}{a, sig, authority})
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestLookupHelper$")
	child.Env = append(os.Environ(), "ADOPTION_LOOKUP_DIR="+dir)
	child.Stdin = bytes.NewReader(request)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("cross-process lookup: %v %s", err, output)
	}
	looked, err = j.Lookup(a, sig, authority)
	if err != nil || !bytes.Equal(first.Signature, looked.Signature) {
		t.Fatalf("lookup after restart: %+v %v", looked, err)
	}
	replay, err := j.Decide(a, sig, authority, private, now.Add(time.Minute))
	if err != nil || !bytes.Equal(first.Signature, replay.Signature) {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	for _, change := range []func(*Authorization){func(x *Authorization) { x.Binding.TenantID = "other" }, func(x *Authorization) { x.Binding.InstallationID = "other" }, func(x *Authorization) { x.Decision = "aborted" }} {
		modified := a
		change(&modified)
		if _, err := j.Decide(modified, sign(modified), authority, private, now); !errors.Is(err, ErrConflict) {
			t.Fatalf("conflict: %v", err)
		}
	}
	forged := a
	forged.Binding.InstallationID = "other"
	if _, err := j.Decide(forged, sig, authority, private, now); !errors.Is(err, ErrPending) {
		t.Fatalf("forgery: %v", err)
	}
	wrongPublic, wrongPrivate, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := j.Decide(a, sig, authority, wrongPrivate, now); !errors.Is(err, ErrPending) {
		t.Fatalf("key substitution: %v", err)
	}
	forged = a
	forged.Binding.KeyID = KeyID(wrongPublic)
	if _, err := j.Decide(forged, sign(forged), authority, private, now); !errors.Is(err, ErrPending) {
		t.Fatalf("key ID substitution: %v", err)
	}
	bad := *first
	bad.Authorization.Binding.DeviceID = "other"
	if Verify(bad, authority) {
		t.Fatal("accepted altered evidence")
	}
	otherOperation := a
	otherOperation.Binding.OperationID = "other-operation"
	if _, err := j.Decide(otherOperation, sign(otherOperation), authority, private, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("same generation: %v", err)
	}
	expired := a
	expired.Binding.OperationID = "expired"
	expired.Binding.Generation = 2
	expired.ExpiresAt = now.Unix()
	if _, err := j.Decide(expired, sign(expired), authority, private, now); !errors.Is(err, ErrPending) {
		t.Fatalf("expired: %v", err)
	}
	newer := a
	newer.Binding.Generation = 2
	newer.Binding.OperationID = "newer"
	newer.Decision = "aborted"
	if _, err := j.Decide(newer, sign(newer), authority, private, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Lookup(a, sig, authority); !errors.Is(err, ErrStale) {
		t.Fatalf("stale lookup: %v", err)
	}
	if _, err := j.Decide(a, sig, authority, private, now); !errors.Is(err, ErrStale) {
		t.Fatalf("stale: %v", err)
	}
}
func TestMissingJournalAndExpiredAuthorization(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("missing journal accepted")
	}
	if _, err := Create(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir); err == nil {
		t.Fatal("recreated journal")
	}
}

func TestLookupHelper(t *testing.T) {
	dir := os.Getenv("ADOPTION_LOOKUP_DIR")
	if dir == "" {
		return
	}
	var req struct {
		Authorization Authorization
		Signature     []byte
		Authority     []byte
	}
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		t.Fatal(err)
	}
	journal, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := journal.Lookup(req.Authorization, req.Signature, ed25519.PublicKey(req.Authority))
	if err != nil || !Verify(*evidence, ed25519.PublicKey(req.Authority)) {
		t.Fatalf("lookup: %v", err)
	}
}

func TestLookupRejectsUnsafePermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("accepted shared journal directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := dir + "/receipt-adoption.db"
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("accepted shared journal file")
	}
}
