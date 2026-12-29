// Package signing signs a checkpoint directory and verifies it before a restore.
//
// The manifest lists every file of the checkpoint with its size and SHA-512 hashes. The
// signature over the manifest is ML-DSA-65 (FIPS 204), a post-quantum scheme.
//
// A plugin may hash its own files as it writes them, and check them as it reads them (see
// Hasher): the manifest then holds the hash of that file's hashes.
package signing

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cedana/cedana/pkg/version"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/sync/errgroup"
)

const (
	MANIFEST_FILE  = "cedana-manifest.json"
	SIGNATURE_FILE = "cedana-manifest.sig"

	ALGORITHM = "ML-DSA-65"
	HASH      = "sha512"

	// Large files are hashed in pieces of this size, in parallel
	CHUNK_SIZE = 64 << 20

	// Binds a signature to this use of the key
	sigContext = "cedana-checkpoint-v1"
)

type File struct {
	Size   int64    `json:"size"`
	Chunks []string `json:"chunks,omitempty"` // hash of each ChunkSize piece, in order
	Link   string   `json:"link,omitempty"`   // target, for a symlink
	// Name of the file (itself in the manifest) holding this one's hashes, when a plugin
	// took them. Such a file has no Chunks.
	HashedBy string `json:"hashed_by,omitempty"`
}

type Manifest struct {
	Version   int             `json:"version"`
	Name      string          `json:"name"`
	Host      string          `json:"host"`
	Cedana    string          `json:"cedana"`
	Created   time.Time       `json:"created"`
	Hash      string          `json:"hash"`
	ChunkSize int64           `json:"chunk_size"`
	Files     map[string]File `json:"files"`
	// What the plugin that hashed files must report on a restore for them to be relied on
	// (see Hasher). Empty when there are none.
	Proof string `json:"proof,omitempty"`
	// For a checkpoint made on top of another: that one's directory, and the SHA-512 of its
	// signature. A restore reads both checkpoints, so it verifies both (VerifyChain).
	Parents map[string]string `json:"parents,omitempty"`
}

type Signature struct {
	Algorithm string `json:"algorithm"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// Sign writes the manifest of the checkpoint in dir, and its signature made with key, into dir.
// The files that hasher (nil for none) hashed are not hashed again.
func (key *SigningKey) Sign(dir, name string, hasher Hasher) error {
	dumped := Dumped{}
	if hasher != nil {
		var err error
		if dumped, err = hasher.Dumped(dir); err != nil {
			return err
		}
	}

	files, err := hashDir(dir, CHUNK_SIZE, func(name string) string { return dumped.Hashed[name] }, false)
	if err != nil {
		return err
	}

	parents, err := signedParent(dumped.Parent)
	if err != nil {
		return err
	}

	host, _ := os.Hostname()
	data, err := json.Marshal(Manifest{
		Version:   1,
		Name:      name,
		Host:      host,
		Cedana:    version.Version,
		Created:   time.Now().UTC(),
		Hash:      HASH,
		ChunkSize: CHUNK_SIZE,
		Files:     files,
		Proof:     dumped.Proof,
		Parents:   parents,
	})
	if err != nil {
		return err
	}

	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(key.sk, data, []byte(sigContext), true, sig); err != nil {
		return fmt.Errorf("failed to sign the checkpoint manifest: %w", err)
	}
	sigData, err := json.Marshal(Signature{
		Algorithm: ALGORITHM,
		KeyID:     KeyID(key.pk),
		Signature: base64.StdEncoding.EncodeToString(sig),
	})
	if err != nil {
		return err
	}

	if err := writeNew(filepath.Join(dir, MANIFEST_FILE), data); err != nil {
		return err
	}
	return writeNew(filepath.Join(dir, SIGNATURE_FILE), sigData)
}

// The checkpoint directory can belong to the job's user, who could have left a link here for
// this (root) process to write through. O_EXCL never follows one, nor opens an existing file.
func writeNew(path string, data []byte) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// Verify checks that the checkpoint in dir is exactly what one of the keys at trustedPath
// (a public key file, or a directory of them) signed.
//
// With leave, the files that hasher hashed are left for it to check as it restores from them:
// the caller must then have it Expect the manifest's Proof.
func Verify(dir, trustedPath string, hasher Hasher, leave bool) (*Manifest, error) {
	trusted, err := loadTrustedKeys(trustedPath)
	if err != nil {
		return nil, err
	}

	data, err := ReadNoFollow(filepath.Join(dir, MANIFEST_FILE), 64<<20)
	if err != nil {
		return nil, fmt.Errorf("checkpoint has no manifest: %w", err)
	}
	sigData, err := ReadNoFollow(filepath.Join(dir, SIGNATURE_FILE), 64<<20)
	if err != nil {
		return nil, fmt.Errorf("checkpoint has no signature: %w", err)
	}

	var signature Signature
	if err := json.Unmarshal(sigData, &signature); err != nil {
		return nil, fmt.Errorf("invalid checkpoint signature file: %w", err)
	}
	if signature.Algorithm != ALGORITHM {
		return nil, fmt.Errorf("unsupported signature algorithm %q", signature.Algorithm)
	}
	pk, ok := trusted[signature.KeyID]
	if !ok {
		return nil, fmt.Errorf("checkpoint is signed by key %s, which is not trusted", signature.KeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(signature.Signature)
	if err != nil || !mldsa65.Verify(pk, data, []byte(sigContext), sig) {
		return nil, errors.New("checkpoint signature is not valid")
	}

	// The manifest is authentic from here on

	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("invalid checkpoint manifest: %w", err)
	}
	if manifest.Version != 1 || manifest.Hash != HASH || manifest.ChunkSize <= 0 {
		return nil, fmt.Errorf("unsupported checkpoint manifest (version %d, hash %q)", manifest.Version, manifest.Hash)
	}

	defer allCPUs()()
	for path, file := range manifest.Files {
		if file.HashedBy == "" {
			continue
		}
		if _, ok := manifest.Files[file.HashedBy]; !ok || manifest.Proof == "" || hasher == nil {
			return nil, fmt.Errorf("invalid checkpoint manifest: hashes of %s", path)
		}
	}
	// A copy that storage made of part of a hashed file is checked with that file
	copyOf := func(name string) (string, bool) {
		if hasher == nil {
			return "", false
		}
		of, ok := hasher.CopyOf(name)
		return of, ok && manifest.Files[of].HashedBy != ""
	}

	files, err := hashDir(dir, manifest.ChunkSize, func(name string) string {
		if of, ok := copyOf(name); ok {
			name = of
		}
		return manifest.Files[name].HashedBy
	}, true)
	if err != nil {
		return nil, err
	}
	for path, want := range manifest.Files {
		got, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("checkpoint file %s is missing", path)
		}
		if got.Size != want.Size || got.Link != want.Link || got.HashedBy != want.HashedBy || !slices.Equal(got.Chunks, want.Chunks) {
			return nil, fmt.Errorf("checkpoint file %s was modified after it was signed", path)
		}
	}
	// Nothing may be added but one such copy of each hashed file
	copies := map[string]string{}
	for path := range files {
		if _, ok := manifest.Files[path]; ok {
			continue
		}
		if of, ok := copyOf(path); ok && copies[of] == "" {
			copies[of] = path
			continue
		}
		return nil, fmt.Errorf("checkpoint file %s was added after it was signed", path)
	}

	// The files holding hashes are now known to be the signed ones
	// Each of a large model's files has a hundred MiB of hashes to read: all at once
	checks := errgroup.Group{}
	for path, file := range manifest.Files {
		if file.HashedBy == "" {
			continue
		}
		checks.Go(func() error {
			if err := hasher.Check(dir, path, file, copies[path], !leave); err != nil {
				return fmt.Errorf("checkpoint file %s was modified after it was signed: %w", path, err)
			}
			return nil
		})
	}
	if err := checks.Wait(); err != nil {
		return nil, err
	}

	return &manifest, nil
}

// CRIU still appends to its log and writes its stats after the checkpoint is signed, and a
// restore from a checkpoint directory leaves its own in it. These are outputs only, nothing
// reads them back, so they are not part of the manifest.
func unsigned(path string) bool {
	return path == MANIFEST_FILE || path == SIGNATURE_FILE ||
		!strings.Contains(path, "/") && (strings.HasSuffix(path, ".log") || path == "stats-dump" || path == "stats-restore")
}

// hashDir lists every signed file under dir with its hashes. CRIU's link to the parent
// checkpoint is recorded, never followed. A file that hashedBy names a file of hashes for is
// listed with that name in place of hashes of its own.
//
// With storageLinks, a link to a file only root can change is listed as that file: storage
// that keeps a checkpoint's largest files elsewhere leaves such links, and what is read
// through one is the content checked here. Any other link is refused.
func hashDir(dir string, chunkSize int64, hashedBy func(name string) string, storageLinks bool) (map[string]File, error) {
	files := map[string]File{}
	chunks := map[string][]string{}

	g := errgroup.Group{}
	g.SetLimit(runtime.NumCPU())

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if unsigned(rel) {
			// CRIU opens its log and stats by name, as root, and follows a link there
			// (the manifest and its signature are never read or written through one)
			if !d.Type().IsRegular() && rel != MANIFEST_FILE && rel != SIGNATURE_FILE {
				return fmt.Errorf("checkpoint file %s is not a regular file", rel)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if storageLinks && info.Mode()&fs.ModeSymlink != 0 && rel != "parent" {
			// Whoever can change the target, or a directory on the way to it, could swap the
			// content after this check
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return fmt.Errorf("checkpoint file %s is a broken link: %w", rel, err)
			}
			if info, err = os.Lstat(target); err != nil {
				return err
			}
			if !info.Mode().IsRegular() || !RootOnly(target) {
				return fmt.Errorf("checkpoint file %s is a link to %s, which is not a file only root can change", rel, target)
			}
			path = target
		}

		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			// Any other link could stand in for a signed file and lead to unsigned content.
			// shortcut: the parent checkpoint CRIU links to is not covered by this signature,
			// bind its manifest hash here when incremental checkpoints need to be verified.
			if rel != "parent" {
				return fmt.Errorf("checkpoint file %s is a link", rel)
			}
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			files[rel] = File{Link: target}
		case info.Mode().IsRegular():
			size := info.Size()
			if by := hashedBy(rel); by != "" {
				files[rel] = File{Size: size, HashedBy: by}
				return nil
			}
			files[rel] = File{Size: size}
			sums := make([]string, (size+chunkSize-1)/chunkSize)
			chunks[rel] = sums
			for i := range sums {
				offset := int64(i) * chunkSize
				g.Go(func() error {
					sum, err := hashChunk(path, offset, min(chunkSize, size-offset))
					sums[i] = sum
					return err
				})
			}
		default:
			return fmt.Errorf("checkpoint file %s is neither a regular file nor a symlink", rel)
		}
		return nil
	})
	if err = errors.Join(err, g.Wait()); err != nil {
		return nil, fmt.Errorf("failed to hash the checkpoint: %w", err)
	}

	for rel, sums := range chunks {
		file := files[rel]
		file.Chunks = sums
		files[rel] = file
	}
	return files, nil
}

// allCPUs lets a verification run on every CPU, and returns what puts the limit back.
// A restore in Kubernetes runs under containerd's shim, which sets GOMAXPROCS=4 for itself and
// what it starts: hashing a checkpoint on 4 threads held a restore up for seconds.
// The daemon may verify several checkpoints at once: the limit goes back after the last.
func allCPUs() func() {
	cpus.Lock()
	defer cpus.Unlock()
	if cpus.users == 0 {
		cpus.previous = runtime.GOMAXPROCS(runtime.NumCPU())
	}
	cpus.users++
	return func() {
		cpus.Lock()
		defer cpus.Unlock()
		if cpus.users--; cpus.users == 0 {
			runtime.GOMAXPROCS(cpus.previous)
		}
	}
}

var cpus struct {
	sync.Mutex
	users, previous int
}

func hashChunk(path string, offset, length int64) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := sha512.New()
	n, err := io.Copy(hash, io.NewSectionReader(file, offset, length))
	if err != nil {
		return "", err
	}
	if n != length {
		return "", fmt.Errorf("%s changed while it was being hashed", path)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// ReadNoFollow reads the file at path, which may not be a link nor larger than limit
func ReadNoFollow(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	// One buffer of the file's size: the hashes of a large file are a hundred MiB, and
	// growing a buffer to that costs as much as the read
	data := make([]byte, info.Size())
	_, err = io.ReadFull(file, data)
	return data, err
}
