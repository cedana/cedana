package signing

// A checkpoint made on top of another, its parent, is restored on top of it: the parent stays
// in its own directory with its own signature, and the child's manifest records which it was.

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// The most checkpoints a restore follows from one to the one it was made on top of
const maxChain = 64

func signatureHash(dir string) (string, error) {
	sig, err := ReadNoFollow(filepath.Join(dir, SIGNATURE_FILE), 1<<20)
	if err != nil {
		return "", err
	}
	sum := sha512.Sum512(sig)
	return hex.EncodeToString(sum[:]), nil
}

// signedParent returns what Sign records of parent, the checkpoint that the one being signed
// was made on top of. A parent that is not signed is recorded too, with no hash: no restore
// that verifies will accept it.
func signedParent(parent string) (map[string]string, error) {
	if parent == "" {
		return nil, nil
	}
	if !filepath.IsAbs(parent) {
		return nil, fmt.Errorf("parent checkpoint %s is not an absolute path", parent)
	}
	parent = filepath.Clean(parent)
	hash, err := signatureHash(parent)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return map[string]string{parent: hash}, nil
}

// VerifyChain is Verify, with leave, for the checkpoint in dir and for every checkpoint it was
// made on top of, each of which must be the one that was there when the next was signed. ok is
// called for each parent directory before it is read: it says whether the directory can be
// relied on to stay as it is verified.
func VerifyChain(dir, trustedKeys string, hasher Hasher, ok func(dir string) bool) (*Manifest, error) {
	signed, err := Verify(dir, trustedKeys, hasher, true)
	if err != nil {
		return nil, err
	}
	// The hasher checks the files it hashed, a parent's too, as it reads them, and proves it
	// with this checkpoint's Proof. With none there is nothing to wait for: the parents' files
	// are then checked here.
	leave := signed.Proof != ""
	seen := map[string]bool{dir: true}
	for child, at := signed, dir; len(child.Parents) > 0; {
		if len(child.Parents) > 1 {
			return nil, fmt.Errorf("checkpoint %s names more than one parent", at)
		}
		for parent, want := range child.Parents {
			if !filepath.IsAbs(parent) {
				return nil, fmt.Errorf("checkpoint %s names a parent that is not an absolute path", at)
			}
			parent = filepath.Clean(parent)
			if seen[parent] || len(seen) > maxChain {
				return nil, fmt.Errorf("checkpoint %s is in a chain of parents that does not end", at)
			}
			seen[parent] = true
			if !ok(parent) {
				return nil, fmt.Errorf("parent checkpoint %s is not a directory only root can change", parent)
			}
			hash, err := signatureHash(parent)
			if err != nil {
				return nil, fmt.Errorf("parent checkpoint %s has no signature: %w", parent, err)
			}
			if want == "" || want != hash {
				return nil, fmt.Errorf("parent checkpoint %s is not the one this checkpoint was made on top of", parent)
			}
			if child, err = Verify(parent, trustedKeys, hasher, leave); err != nil {
				return nil, fmt.Errorf("parent checkpoint %s: %w", parent, err)
			}
			at = parent
		}
	}
	return signed, nil
}
