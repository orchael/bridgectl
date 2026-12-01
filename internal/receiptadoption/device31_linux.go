//go:build linux

package receiptadoption

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const device31Directory = "/var/lib/desktopctl/execution-git/receipt-keys"

type device31Binding struct {
	OperationID    string `json:"operationId"`
	Challenge      string `json:"challenge"`
	TenantID       string `json:"tenantId"`
	ProvisionJobID string `json:"provisionJobId"`
	BindJobID      string `json:"bindJobId"`
	LeaseID        string `json:"leaseId"`
	Generation     int64  `json:"generation"`
	InstanceID     string `json:"instanceId"`
	DeviceID       string `json:"deviceId"`
	ImageID        string `json:"imageId"`
	OrganizationID string `json:"bridgeOrganizationId"`
	InstallationID string `json:"bridgeInstallationId"`
}
type device31File struct {
	Binding device31Binding `json:"binding"`
	Seed    string          `json:"seed"`
}

// Device31Signer exposes only domain-restricted signatures; it never exposes
// the seed or private key. It is not a general receipt-signing interface.
type Device31Signer struct{ key ed25519.PrivateKey }

func (s *Device31Signer) Public() crypto.PublicKey {
	return append(ed25519.PublicKey(nil), s.key[ed25519.SeedSize:]...)
}
func (s *Device31Signer) Sign(_ io.Reader, data []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts == nil || opts.HashFunc() != crypto.Hash(0) || !bytes.HasPrefix(data, []byte("bridge-daemon-adoption-evidence-v1\n")) {
		return nil, ErrPending
	}
	return ed25519.Sign(s.key, data), nil
}
func (s *Device31Signer) Close() { clear(s.key) }

// LoadDevice31Key must run inside the root-owned service. It never creates or
// updates the staged key. The service must independently authenticate the
// Desktops authorization and enforce rollback fencing before calling Decide.
func LoadDevice31Key(expected Binding) (*Device31Signer, error) {
	if os.Geteuid() != 0 {
		return nil, ErrPending
	}
	return loadDevice31KeyAt(device31Directory, expected, 0)
}
func loadDevice31KeyAt(dir string, expected Binding, owner uint32) (*Device31Signer, error) {
	id, err := uuid.Parse(expected.OperationID)
	if err != nil || id.String() != expected.OperationID || !valid(expected) {
		return nil, ErrPending
	}
	dirfd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, ErrPending
	}
	defer func() { _ = unix.Close(dirfd) }()
	var info unix.Stat_t
	if unix.Fstat(dirfd, &info) != nil || info.Uid != owner || info.Mode&0777 != 0700 {
		return nil, ErrPending
	}
	fd, err := unix.Openat(dirfd, filepath.Base(expected.OperationID+".json"), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrPending
	}
	file := os.NewFile(uintptr(fd), "device31-key")
	defer func() { _ = file.Close() }()
	if unix.Fstat(fd, &info) != nil || info.Uid != owner || info.Nlink != 1 || info.Mode&unix.S_IFMT != unix.S_IFREG || info.Mode&0777 != 0600 || info.Size > 4096 {
		return nil, ErrPending
	}
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return nil, ErrPending
	}
	defer clear(data)
	var stored device31File
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&stored) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, ErrPending
	}
	b := stored.Binding
	challenge, err := hex.DecodeString(b.Challenge)
	if err != nil || len(challenge) != 32 || hex.EncodeToString(challenge) != b.Challenge || b.OperationID != expected.OperationID || b.TenantID != expected.TenantID || b.ProvisionJobID != expected.ProvisionJobID || b.BindJobID != expected.BindJobID || b.LeaseID != expected.LeaseID || b.Generation != expected.Generation || b.InstanceID != expected.InstanceID || b.DeviceID != expected.DeviceID || b.ImageID != expected.ImageID || b.OrganizationID != expected.OrganizationID || b.InstallationID != expected.InstallationID {
		return nil, ErrPending
	}
	seed, err := base64.StdEncoding.Strict().DecodeString(stored.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, ErrPending
	}
	defer clear(seed)
	signer := &Device31Signer{key: ed25519.NewKeyFromSeed(seed)}
	if !bytes.Equal(signer.Public().(ed25519.PublicKey), expected.PublicKey) {
		signer.Close()
		return nil, ErrPending
	}
	return signer, nil
}
