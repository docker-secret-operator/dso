package checkpoint

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

const keyHeader = "dso-checkpoint-signing-key-v1\n"

var (
	ErrKeyMissing  = errors.New("checkpoint: signing key not found; it is never regenerated automatically")
	ErrKeyExists   = errors.New("checkpoint: a signing key file already exists; refusing to replace it")
	ErrKeyMismatch = errors.New("checkpoint: the signing key is not the expected key")
	ErrKeyFile     = errors.New("checkpoint: unusable signing key file")
)

// FileSigner is a Signer backed by a private file. The key is used only for
// checkpoints and shares nothing with vault, database or session keys.
type FileSigner struct {
	private ed25519.PrivateKey
}

// PublicKey returns the verification key.
func (s *FileSigner) PublicKey() ed25519.PublicKey {
	return append(ed25519.PublicKey(nil), s.private.Public().(ed25519.PublicKey)...)
}

// Sign signs message.
func (s *FileSigner) Sign(ctx context.Context, message []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ed25519.Sign(s.private, message), nil
}

// String, GoString and Format keep the private key out of logs.
func (s FileSigner) String() string             { return "checkpoint.FileSigner(redacted)" }
func (s FileSigner) GoString() string           { return s.String() }
func (s FileSigner) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// syncKeyDir is a variable so tests can fail the directory sync.
var syncKeyDir = func(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- a directory whose chain was just checked
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// GenerateKeyFile creates a new signing key at path and returns its public key.
// It never replaces a file. The key becomes visible only complete (temporary
// file, sync, link). An error after the link means the file exists but its
// durability is unconfirmed; do not generate another over it.
func GenerateKeyFile(path string) (ed25519.PublicKey, error) {
	dir := filepath.Dir(path)
	if err := securefs.EnsureDir(dir); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeyFile, err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	var r [12]byte
	if _, err := io.ReadFull(rand.Reader, r[:]); err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, ".ckpt-key-"+hex.EncodeToString(r[:]))
	f, err := securefs.CreateExclusive(tmp, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp) }()
	_, err = io.WriteString(f, keyHeader+hex.EncodeToString(private.Seed())+"\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("%w: %s", ErrKeyExists, path)
		}
		return nil, err
	}
	if err := syncKeyDir(dir); err != nil {
		return nil, fmt.Errorf("checkpoint: key %s installed but durability is unconfirmed: %w", path, err)
	}
	return pub, nil
}

// LoadFileSigner reads the key at path under the private-file rules and requires
// it to be the key named by expected, so a substituted file is not used.
func LoadFileSigner(path string, expected KeyID) (*FileSigner, error) {
	b, err := securefs.ReadPrivateFile(path, 256)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrKeyMissing, path)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeyFile, err)
	}
	body, ok := strings.CutPrefix(string(b), keyHeader)
	if !ok || len(body) != 2*ed25519.SeedSize+1 || body[len(body)-1] != '\n' {
		return nil, fmt.Errorf("%w: %s is not a version 1 checkpoint key", ErrKeyFile, path)
	}
	seed, err := hex.DecodeString(body[:len(body)-1])
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not a version 1 checkpoint key", ErrKeyFile, path) // never quote the content
	}
	s := &FileSigner{private: ed25519.NewKeyFromSeed(seed)}
	if KeyIDOf(s.PublicKey()) != expected {
		return nil, ErrKeyMismatch
	}
	return s, nil
}
