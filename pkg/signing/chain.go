package signing

// Incremental GPU checkpoints: one is restored on top of its parent, which stays in its own
// directory with its own signature. The manifest of the child records which parent that was.

import (
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// The file in which the GPU plugin names the checkpoint that an incremental one was made
// on top of: the header all its files start with (cedana-gpu's ckpt_format.h), the
// checkpoint's ID, then the parent's directory.
const (
	gpuChainFile    = "gpu-delta-manifest"
	gpuFileMagic    = 0x48465550474E4443 // "CDNGPUFH"
	gpuFileHeader   = 48                 // magic, type, version, header size, writer
	gpuChainType    = 15
	gpuChainVersion = 1
	gpuChainIDLen   = 36
	maxChain        = 64
)

// GPUParent returns the directory of the checkpoint that the GPU plugin restores the
// checkpoint in dir on top of, empty if there is none.
func GPUParent(dir string) (string, error) {
	data, err := readNoFollow(filepath.Join(dir, gpuChainFile), 1<<16)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	le := binary.LittleEndian
	if len(data) < gpuFileHeader || le.Uint64(data) != gpuFileMagic || le.Uint16(data[8:]) != gpuChainType {
		return "", fmt.Errorf("%s in %s is not a GPU checkpoint chain file", gpuChainFile, dir)
	}
	if version := le.Uint16(data[10:]); version != gpuChainVersion {
		return "", fmt.Errorf("%s in %s has version %d, this release reads %d", gpuChainFile, dir, version, gpuChainVersion)
	}
	// A later release may append to the header, so the body is where the header says it is
	const fixed = gpuChainIDLen + 4
	header := int64(le.Uint32(data[12:]))
	if header < gpuFileHeader || int64(len(data)) < header+fixed {
		return "", fmt.Errorf("%s in %s is not a GPU checkpoint chain file", gpuChainFile, dir)
	}
	body := data[header:]
	if int64(le.Uint32(body[gpuChainIDLen:])) != int64(len(body)-fixed) {
		return "", fmt.Errorf("%s in %s is not a GPU checkpoint chain file", gpuChainFile, dir)
	}
	parent := string(body[fixed:])
	if parent != "" && !filepath.IsAbs(parent) {
		return "", fmt.Errorf("%s in %s names a parent that is not an absolute path", gpuChainFile, dir)
	}
	return parent, nil
}

func signatureHash(dir string) (string, error) {
	sig, err := readNoFollow(filepath.Join(dir, SIGNATURE_FILE), 1<<20)
	if err != nil {
		return "", err
	}
	sum := sha512.Sum512(sig)
	return hex.EncodeToString(sum[:]), nil
}

// signedParent returns what Sign records of the checkpoint that dir was made on top of. A
// parent that is not signed is recorded too, with no hash: no restore that verifies will
// accept it.
func signedParent(dir string) (map[string]string, error) {
	parent, err := GPUParent(dir)
	if err != nil || parent == "" {
		return nil, err
	}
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
		parent, err := GPUParent(at)
		if err != nil {
			return nil, err
		}
		if parent == "" {
			return signed, nil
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
