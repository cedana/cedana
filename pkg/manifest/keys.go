package manifest

// The keys checkpoints are signed with: ML-DSA-65. A private key is its seed in hex, a public
// key is base64.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// GenerateKey writes a new private key to path (hex seed, owner-only) and its public key to
// path.pub (base64), and returns the key's ID.
func GenerateKey(path string) (string, error) {
	var seed [mldsa65.SeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return "", err
	}
	pk, _ := mldsa65.NewKeyFromSeed(&seed)
	private, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = private.WriteString(hex.EncodeToString(seed[:]) + "\n")
	if err = errors.Join(err, private.Close()); err != nil {
		return "", err
	}
	public := base64.StdEncoding.EncodeToString(pk.Bytes()) + "\n"
	return KeyID(pk), os.WriteFile(path+".pub", []byte(public), 0o644)
}

func KeyID(pk *mldsa65.PublicKey) string {
	sum := sha512.Sum512(pk.Bytes())
	return hex.EncodeToString(sum[:8])
}

// SigningKey is a private key, loaded: a dump loads it before it starts, so that a key
// that is missing or unusable fails the dump while its process can still go on.
type SigningKey struct {
	pk *mldsa65.PublicKey
	sk *mldsa65.PrivateKey
}

func LoadSigningKey(path string) (*SigningKey, error) {
	pk, sk, err := loadPrivateKey(path)
	if err != nil {
		return nil, err
	}
	return &SigningKey{pk, sk}, nil
}

func loadPrivateKey(path string) (*mldsa65.PublicKey, *mldsa65.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read the checkpoint signing key: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, nil, fmt.Errorf("checkpoint signing key %s must be readable by its owner only", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read the checkpoint signing key: %w", err)
	}
	var seed [mldsa65.SeedSize]byte
	if n, err := hex.Decode(seed[:], bytes.TrimSpace(data)); err != nil || n != len(seed) {
		return nil, nil, fmt.Errorf("%s is not a checkpoint signing key", path)
	}
	pk, sk := mldsa65.NewKeyFromSeed(&seed)
	return pk, sk, nil
}

func loadTrustedKeys(path string) (map[string]*mldsa65.PublicKey, error) {
	paths := []string{path}
	if info, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("failed to read the trusted checkpoint keys: %w", err)
	} else if info.IsDir() {
		// Not a glob: the directory's own name may hold a pattern's characters
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read the trusted checkpoint keys: %w", err)
		}
		paths = nil
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".pub") {
				paths = append(paths, filepath.Join(path, entry.Name()))
			}
		}
	}

	keys := map[string]*mldsa65.PublicKey{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read the trusted checkpoint keys: %w", err)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		pk := new(mldsa65.PublicKey)
		if err != nil || pk.UnmarshalBinary(raw) != nil {
			return nil, fmt.Errorf("%s is not a checkpoint public key", path)
		}
		keys[KeyID(pk)] = pk
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no trusted checkpoint keys in %s", path)
	}
	return keys, nil
}
