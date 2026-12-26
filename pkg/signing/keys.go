package signing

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
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// CreateKey makes a new key pair, unless there is a private key at path already: the private key
// at path, for its owner only, and the public key at path.pub. It returns whether it did.
//
// Several nodes may do it for the same path at once: one pair is kept, and complete from the
// moment anyone sees it. A public key left without its private one is an error: the private key is
// lost or out of reach, and checkpoints signed with it still need that public key.
func CreateKey(path string) (created bool, err error) {
	public := path + ".pub"
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		key, err := LoadSigningKey(path)
		if err != nil {
			return false, err
		}
		if _, err := os.Lstat(public); errors.Is(err, fs.ErrNotExist) {
			// Whoever made the private key was stopped before it wrote this. Not needed to sign.
			_ = writePublic(public, key.pk)
		}
		return false, nil
	}
	if _, err := os.Lstat(public); err == nil {
		if _, err := LoadSigningKey(path); err != nil { // both may have been made just now
			return false, fmt.Errorf("%w, though its public key is at %s: bring it back, or remove that public key for a new pair", err, public)
		}
		return false, nil
	}

	var seed [mldsa65.SeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return false, err
	}
	private, err := os.CreateTemp(filepath.Dir(path), ".signing-key-") // only its owner can open it
	if err != nil {
		return false, err
	}
	defer os.Remove(private.Name())
	_, err = private.WriteString(hex.EncodeToString(seed[:]) + "\n")
	if err = errors.Join(err, private.Sync(), private.Close()); err != nil {
		return false, err
	}
	if err := os.Link(private.Name(), path); errors.Is(err, fs.ErrExist) {
		_, err = LoadSigningKey(path)
		return false, err
	} else if err != nil {
		return false, err
	}
	pk, _ := mldsa65.NewKeyFromSeed(&seed)
	if err := writePublic(public, pk); err != nil {
		return false, errors.Join(err, os.Remove(path))
	}
	return true, nil
}

// writePublic writes the public key at path, whole from the moment anyone sees it.
func writePublic(path string, pk *mldsa65.PublicKey) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".signing-key-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(base64.StdEncoding.EncodeToString(pk.Bytes()) + "\n")
	if err = errors.Join(err, file.Chmod(0o644), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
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
