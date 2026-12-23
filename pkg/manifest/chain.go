package manifest

// Incremental GPU checkpoints: one is restored on top of its parent, which stays in its own
// directory with its own signature. The manifest of the child records which parent that was.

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
	sig, err := readNoFollow(filepath.Join(dir, SIGNATURE_FILE), 1<<20)
	if err != nil {
		return "", err
	}
	sum := sha512.Sum512(sig)
	return hex.EncodeToString(sum[:]), nil
}

// signedParent returns what Sign records of parent, the checkpoint that the one being
// signed was made on top of. A parent that is not signed is recorded too, with no hash: no
// restore that verifies will accept it.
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

// VerifyChain is Verify for the checkpoint in dir and for every checkpoint it was made on
// top of, each of which must be the one that was there when the next was signed. ok is
// called for each parent directory before it is read: it says whether the directory can be
// relied on to stay as it is verified.
func VerifyChain(dir string, trustedKeys string, gpuChecks bool, ok func(dir string) bool) (*Manifest, error) {
	signed, err := Verify(dir, trustedKeys, gpuChecks)
	if err != nil {
		return nil, err
	}
	// The plugin checks the files it hashed, a parent's too, as it reads them, and the caller
	// sees that it did from its report of this checkpoint's (GPUFiles). With none of those
	// there is no such report to wait for: the parents' files are then checked here.
	gpuChecks = gpuChecks && signed.GPUFiles != ""
	seen := map[string]bool{dir: true}
	for child, at := signed, dir; ; {
		// The parent is the one the GPU plugin named when this checkpoint was dumped, as its
		// signed manifest has it: the plugin's own record of it is one of the signed files.
		if len(child.Parents) == 0 {
			return signed, nil
		}
		if len(child.Parents) > 1 {
			return nil, fmt.Errorf("checkpoint %s names more than one parent", at)
		}
		parent := ""
		for parent = range child.Parents {
		}
		if !filepath.IsAbs(parent) {
			return nil, fmt.Errorf("checkpoint %s names a parent that is not an absolute path", at)
		}
		parent = filepath.Clean(parent)
		if seen[parent] || len(seen) > maxChain {
			return nil, fmt.Errorf("checkpoint %s is in a chain of parents that does not end", at)
		}
		seen[parent] = true
		if ok != nil && !ok(parent) {
			return nil, fmt.Errorf("parent checkpoint %s is not a directory only root can change", parent)
		}
		hash, err := signatureHash(parent)
		if err != nil {
			return nil, fmt.Errorf("parent checkpoint %s has no signature: %w", parent, err)
		}
		if want := child.Parents[parent]; want == "" || want != hash {
			return nil, fmt.Errorf("parent checkpoint %s is not the one this checkpoint was made on top of", parent)
		}
		if child, err = Verify(parent, trustedKeys, gpuChecks); err != nil {
			return nil, fmt.Errorf("parent checkpoint %s: %w", parent, err)
		}
		at = parent
	}
}
