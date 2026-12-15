// Package manifest signs a checkpoint directory and verifies it before a restore.
//
// The manifest lists every file of the checkpoint with its size and SHA-512 hashes. The
// signature over the manifest is ML-DSA-65 (FIPS 204), a post-quantum scheme.
//
// The GPU plugin hashes its large files itself, as it writes them, and checks them as it
// reads them (see pieces.go): the manifest then holds the hash of that file's hashes.
package manifest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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
	// Name of the file (itself in the manifest) holding this one's hashes, when the GPU
	// plugin took them. Such a file has no Chunks.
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
	// What the GPU plugin must report having checked for a restore to rely on the files it
	// hashed (see GPUFiles). Empty when there are none.
	GPUFiles string `json:"gpu_files,omitempty"`
	// For an incremental GPU checkpoint: the directory of the checkpoint it was made on top
	// of (see GPUParent), and the SHA-512 of that checkpoint's signature. A restore reads
	// both checkpoints, so it verifies both (VerifyChain).
	Parents map[string]string `json:"parents,omitempty"`
}

type Signature struct {
	Algorithm string `json:"algorithm"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// Sign writes the manifest of the checkpoint in dir, and its signature made with the key
// at keyPath, into dir. gpuChecksum is what the GPU plugin returned from its dump, if there
// was one: the files it reports having hashed are not hashed again.
func Sign(dir, name, keyPath, gpuChecksum string) error {
	pk, sk, err := loadPrivateKey(keyPath)
	if err != nil {
		return err
	}

	// Hashes that the plugin does not vouch for could have been left here by anyone. They
	// are removed: the plugin checks a file against whatever hashes it finds beside it, and
	// would fail a restore over ones that do not describe the file.
	hashed, gpuFiles, err := hashedFiles(dir)
	if err != nil {
		return err
	}
	if gpuFiles == "" || gpuFiles != GPUFiles(gpuChecksum) {
		hashed, gpuFiles = nil, ""
		stale, err := piecesFiles(dir)
		if err != nil {
			return err
		}
		for _, path := range stale {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}

	files, err := hashDir(dir, CHUNK_SIZE, hashed, false)
	if err != nil {
		return err
	}

	parents, err := signedParent(dir)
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
		GPUFiles:  gpuFiles,
		Parents:   parents,
	})
	if err != nil {
		return err
	}

	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(sk, data, []byte(sigContext), true, sig); err != nil {
		return fmt.Errorf("failed to sign the checkpoint manifest: %w", err)
	}
	sigData, err := json.Marshal(Signature{
		Algorithm: ALGORITHM,
		KeyID:     KeyID(pk),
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
// With gpuChecks, the files the GPU plugin hashed are left for it to check as it restores
// from them: the caller must then see the plugin report the manifest's GPUFiles.
func Verify(dir, trustedPath string, gpuChecks bool) (*Manifest, error) {
	trusted, err := loadTrustedKeys(trustedPath)
	if err != nil {
		return nil, err
	}

	data, err := readNoFollow(filepath.Join(dir, MANIFEST_FILE), 64<<20)
	if err != nil {
		return nil, fmt.Errorf("checkpoint has no manifest: %w", err)
	}
	sigData, err := readNoFollow(filepath.Join(dir, SIGNATURE_FILE), 64<<20)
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
	hashed := map[string]bool{}
	for path, file := range manifest.Files {
		if file.HashedBy == "" {
			continue
		}
		if _, ok := manifest.Files[file.HashedBy]; !ok || file.HashedBy != PIECES_PREFIX+path || manifest.GPUFiles == "" {
			return nil, fmt.Errorf("invalid checkpoint manifest: hashes of %s", path)
		}
		hashed[path] = true
	}

	files, err := hashDir(dir, manifest.ChunkSize, hashed, true)
	if err != nil {
		return nil, err
	}
	for path, want := range manifest.Files {
		got, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("checkpoint file %s is missing", path)
		}
		if got.Size != want.Size || got.Link != want.Link || got.HashedBy != want.HashedBy || !equal(got.Chunks, want.Chunks) {
			return nil, fmt.Errorf("checkpoint file %s was modified after it was signed", path)
		}
	}
	stripes := map[string]string{}
	for path := range files {
		if _, ok := manifest.Files[path]; ok {
			continue
		}
		if of, _, _, _, ok := stripesOf(path); ok && hashed[of] && stripes[of] == "" {
			stripes[of] = path
			continue
		}
		return nil, fmt.Errorf("checkpoint file %s was added after it was signed", path)
	}

	// The files holding hashes are now known to be the signed ones
	// Each of a large model's files has a hundred MiB of hashes to read: all at once
	checks := errgroup.Group{}
	for path := range hashed {
		checks.Go(func() error {
			pieces, _, err := readPieces(filepath.Join(dir, PIECES_PREFIX+path), manifest.Files[path].Size)
			if err == nil && !gpuChecks {
				// Through a storage link, which hashDir has checked
				target, evalErr := filepath.EvalSymlinks(filepath.Join(dir, path))
				if err = evalErr; err == nil {
					err = checkPieces(target, pieces)
				}
				if stripes[path] != "" && err == nil {
					_, stripe, n, k, _ := stripesOf(stripes[path])
					err = checkStripes(target, filepath.Join(dir, stripes[path]), pieces, stripe, n, k)
				}
			}
			if err != nil {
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

// The file in which the GPU plugin names the checkpoint that an incremental one was made
// on top of: "FMCG", a version, the checkpoint's ID, then the parent's directory.
const (
	gpuChainFile  = "gpu-delta-manifest"
	gpuChainMagic = 0x47434D46
	gpuChainIDLen = 36
	maxChain      = 64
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
	const header = 4 + 4 + gpuChainIDLen + 4
	if len(data) < header || binary.LittleEndian.Uint32(data) != gpuChainMagic {
		return "", fmt.Errorf("%s in %s is not a GPU checkpoint chain file", gpuChainFile, dir)
	}
	length := int(binary.LittleEndian.Uint32(data[header-4:]))
	if length != len(data)-header {
		return "", fmt.Errorf("%s in %s is not a GPU checkpoint chain file", gpuChainFile, dir)
	}
	parent := string(data[header:])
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

// CRIU still appends to its log and writes its stats after the checkpoint is signed, and a
// restore from a checkpoint directory leaves its own in it. These are outputs only, nothing
// reads them back, so they are not part of the manifest.
func unsigned(path string) bool {
	return path == MANIFEST_FILE || path == SIGNATURE_FILE ||
		!strings.Contains(path, "/") && (strings.HasSuffix(path, ".log") || path == "stats-dump" || path == "stats-restore")
}

// A storage plugin that keeps a large file on its backing store (see hashDir) may keep some
// of it in memory as well: <file>.csxram.<stripe bytes>.<n>.<k> is a sparse copy of the file
// that holds the stripes kept in memory, where n of every k stripes are only on the backing
// store. It is written after the checkpoint is signed, so it is not in the manifest. It is
// accepted only for a file with piece hashes, which whoever reads the stripes checks them
// against, exactly as it checks what it reads of the file itself.
func stripesOf(path string) (of string, stripe, n, k uint64, ok bool) {
	of, rest, found := strings.Cut(path, ".csxram.")
	if !found || strings.Contains(path, "/") {
		return "", 0, 0, 0, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return "", 0, 0, 0, false
	}
	var values [3]uint64
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return "", 0, 0, 0, false
		}
		values[i] = value
	}
	stripe, n, k = values[0], values[1], values[2]
	return of, stripe, n, k, stripe > 0 && k > 0 && n < k
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// hashDir lists every signed file under dir with its hashes. CRIU's link to the parent
// checkpoint is recorded, never followed. The files in hashed are listed with the file holding
// their hashes in place of hashes of their own.
//
// With storageLinks, a link to a file only root can change is listed as that file: storage
// that keeps a checkpoint's largest files elsewhere (CSX's backing files) leaves such links,
// and what is read through one is the content checked here. Any other link is refused.
func hashDir(dir string, chunkSize int64, hashed map[string]bool, storageLinks bool) (map[string]File, error) {
	defer allCPUs()()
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
		if d.IsDir() || unsigned(rel) {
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
			if of, _, _, _, ok := stripesOf(rel); ok && storageLinks && hashed[of] {
				// Checked against the hashes of the file it holds stripes of, by whoever reads it
				files[rel] = File{Size: size, HashedBy: PIECES_PREFIX + of}
				return nil
			}
			if hashed[rel] {
				files[rel] = File{Size: size, HashedBy: PIECES_PREFIX + rel}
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

// RootOnly reports whether only root can change the file or directory at path, or put
// another in its place: root owns it and every directory above it, and none is writable by
// others (a sticky directory above it, like /tmp, is fine).
func RootOnly(path string) bool {
	path, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for sticky := false; ; path, sticky = filepath.Dir(path), true {
		info, err := os.Lstat(path)
		if err != nil || sticky && !info.IsDir() || !rootOnly(info, sticky) {
			return false
		}
		if path == "/" {
			return true
		}
	}
}

func rootOnly(info fs.FileInfo, sticky bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	writable := info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSymlink == 0
	return ok && stat.Uid == 0 && (!writable || sticky && info.Mode()&fs.ModeSticky != 0)
}

// allCPUs lets the hashing that follows run on every CPU, and returns what puts the limit back.
// A restore in Kubernetes runs under containerd's shim, which sets GOMAXPROCS=4 for itself and
// what it starts: hashing a checkpoint on 4 threads held a restore up for seconds.
// Callers overlap (files are checked at once), so the limit goes back when the last is done.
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

func readNoFollow(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	// Read into one buffer of the file's size: growing one costs as much as the read for the
	// hundred MiB of hashes of a large file
	if info, err := file.Stat(); err == nil && info.Mode().IsRegular() && info.Size() <= limit {
		data := make([]byte, info.Size())
		if _, err := io.ReadFull(file, data); err == nil {
			return data, nil
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

////////////
/// Keys ///
////////////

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
		if paths, err = filepath.Glob(filepath.Join(path, "*.pub")); err != nil {
			return nil, err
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
