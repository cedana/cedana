package gpu

// The GPU plugin's part in signing checkpoints (see signing.Hasher)
//
// As it writes a file <name>, the plugin writes "sha256.<name>" beside it: the file cut into
// pieces, each with its SHA-256 (cedana-gpu's file_hashes.h). On restore it checks each piece
// it reads.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/signing"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"
)

const (
	piecesPrefix  = "sha256."
	piecesMagic   = 0x48534643 // "CFSH"
	piecesVersion = 1
	pieceMaxSize  = 64 << 10
)

type piece struct {
	Offset uint64
	Len    uint64
	Digest [sha256.Size]byte
}

// HashFiles leaves the checkpoint files that the GPU plugin hashes to it, when the checkpoint is
// signed or verified. It goes before the storage adapters, which do that.
func HashFiles[REQ, RESP any](next types.Handler[REQ, RESP]) types.Handler[REQ, RESP] {
	return func(ctx context.Context, opts types.Opts, resp *RESP, req *REQ) (func() <-chan int, error) {
		h := &hasher{}
		opts.Hasher = h
		return next(context.WithValue(ctx, hasherKey, h), opts, resp, req)
	}
}

// hasherOf returns the hasher of the operation, nil if it has none (see HashFiles)
func hasherOf(ctx context.Context) *hasher {
	h, _ := ctx.Value(hasherKey).(*hasher)
	return h
}

// hasher is one operation's signing.Hasher. The GPU dump runs beside the CRIU dump, and may
// still be returning when the checkpoint is signed.
type hasher struct {
	dumping  chan struct{} // closed once the GPU dump is over; nil when none was started
	checksum string        // the GPU dump's
	parent   string        // the checkpoint the GPU dump was made on top of
	proof    string        // what the GPU restore must report
}

func (h *hasher) start() {
	if h != nil {
		h.dumping = make(chan struct{})
	}
}

func (h *hasher) finish(checksum, parent string) {
	if h != nil {
		h.checksum, h.parent = checksum, parent
		close(h.dumping)
	}
}

// Dumped returns no hashed files unless the plugin reports that it hashed exactly those with
// hashes in dir. Hashes that it does not vouch for could have been left there by anyone. They
// are removed: the plugin checks a file against whatever hashes it finds beside it, and would
// fail a restore over ones that do not describe the file.
func (h *hasher) Dumped(dir string) (signing.Dumped, error) {
	if h.dumping != nil {
		<-h.dumping
	}
	hashed, proof, err := hashedFiles(dir)
	if err != nil {
		return signing.Dumped{}, err
	}
	if proof != "" && proof == proofIn(h.checksum) {
		return signing.Dumped{Hashed: hashed, Proof: proof, Parent: h.parent}, nil
	}
	stale, err := piecesFiles(dir)
	if err != nil {
		return signing.Dumped{}, err
	}
	for _, path := range stale {
		if err := os.Remove(path); err != nil {
			return signing.Dumped{}, err
		}
	}
	return signing.Dumped{Parent: h.parent}, nil
}

func (h *hasher) CopyOf(name string) (string, bool) {
	s, ok := parseStripes(name)
	return s.of, ok
}

func (h *hasher) Check(dir, name string, file signing.File, copy string, read bool) error {
	if file.HashedBy != piecesPrefix+name {
		return fmt.Errorf("%s does not hold the hashes of %s", file.HashedBy, name)
	}
	pieces, _, err := readPieces(filepath.Join(dir, file.HashedBy), file.Size)
	if err != nil || !read {
		return err
	}
	return checkHashed(dir, name, pieces, copy)
}

func (h *hasher) Expect(proof string) { h.proof = proof }

// checkFiles fails a restore from a signed checkpoint whose GPU files the plugin did not
// report having checked: the daemon left those to it.
func checkFiles(ctx context.Context, verify *gpu.VerifySummary) error {
	h := hasherOf(ctx)
	if h == nil || h.proof == "" || proofIn(verify.GetChecksum()) == h.proof {
		return nil
	}
	err := fmt.Errorf("the GPU plugin did not check the checkpoint's files against their signed hashes (is it older than the one that made the checkpoint?)")
	if config.Global.Checkpoint.Signing == "require" {
		return err
	}
	log.Ctx(ctx).Warn().Err(err).Msg("continuing: checkpoint.signing is not \"require\"")
	return nil
}

// fileHashes is whether the GPU plugin hashes the files it writes and checks the ones it
// reads, so that signing and verifying a checkpoint need not read them again.
func fileHashes() string {
	switch {
	case config.Global.Checkpoint.Signing == "warn":
		return "warn" // a file that differs is logged
	case config.Global.Checkpoint.Signing == "require", config.Global.Checkpoint.SigningKey != "":
		return "1"
	}
	return "0"
}

// proofIn returns the part of the plugin's dump or restore checksum that says which files it
// hashed, or checked against their hashes. Empty when it did neither.
func proofIn(checksum string) string {
	for _, part := range strings.Split(checksum, ";") {
		if files, ok := strings.CutPrefix(part, "files="); ok {
			return files
		}
	}
	return ""
}

// readPieces reads the hashes at path of a file of the given size, and returns them with the
// SHA-256 of the file they were read from. They must cover that file exactly, in order.
func readPieces(path string, size int64) ([]piece, [sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	// 48 bytes for each 64 KiB of the file. The GPU plugin reads no more than this either.
	data, err := signing.ReadNoFollow(path, 1<<30)
	if err != nil {
		return nil, sum, err
	}
	sum = sha256.Sum256(data)

	// Decoded by hand: encoding/binary takes a third of a second for the million pieces of
	// an 80 GiB file
	const headerSize, pieceSize = 24, 16 + sha256.Size
	le := binary.LittleEndian
	if len(data) < headerSize || le.Uint32(data) != piecesMagic || le.Uint32(data[4:]) != piecesVersion ||
		le.Uint64(data[16:]) != uint64(size) {
		return nil, sum, fmt.Errorf("%s does not hold the hashes of a %d byte file", path, size)
	}
	raw := data[headerSize:]
	if count := le.Uint64(data[8:]); count != uint64(len(raw))/pieceSize || len(raw)%pieceSize != 0 {
		return nil, sum, fmt.Errorf("%s is not a file of hashes", path)
	}
	pieces := make([]piece, len(raw)/pieceSize)
	for i := range pieces {
		p := raw[i*pieceSize:]
		pieces[i].Offset = le.Uint64(p)
		pieces[i].Len = le.Uint64(p[8:])
		copy(pieces[i].Digest[:], p[16:pieceSize])
	}
	at := uint64(0)
	for _, p := range pieces {
		if p.Offset != at || p.Len == 0 || p.Len > pieceMaxSize {
			return nil, sum, fmt.Errorf("%s does not cover its file", path)
		}
		at += p.Len
	}
	if at != uint64(size) {
		return nil, sum, fmt.Errorf("%s does not cover its file", path)
	}
	return pieces, sum, nil
}

// piecesFiles lists the files of hashes in dir
func piecesFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), piecesPrefix) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// hashedFiles returns the files in dir that have a valid file of hashes beside them, each with
// that file, and what the GPU plugin reports (see proofIn) when those are exactly the files it
// hashed.
func hashedFiles(dir string) (map[string]string, string, error) {
	paths, err := piecesFiles(dir)
	if err != nil {
		return nil, "", err
	}
	hashed := map[string]string{}
	lines := []string{}
	for _, path := range paths {
		name := strings.TrimPrefix(filepath.Base(path), piecesPrefix)
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			continue
		} else if err != nil {
			return nil, "", err
		}
		_, sum, err := readPieces(path, info.Size())
		if err != nil {
			continue
		}
		hashed[name] = piecesPrefix + name
		lines = append(lines, name+" "+hex.EncodeToString(sum[:])+"\n")
	}
	if len(lines) == 0 {
		return nil, "", nil
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	return hashed, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// checkHashed reads the file name in dir and compares it with its hashes. If the file's
// storage keeps stripes of it in memory (the file inMemory, see stripes), what a reader gets
// of those is compared as well.
func checkHashed(dir, name string, pieces []piece, inMemory string) error {
	// Through a storage link, which signing.Verify has checked
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := checkPieces(file, pieces); err != nil || inMemory == "" {
		return err
	}

	memory, err := os.OpenFile(filepath.Join(dir, inMemory), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer memory.Close()
	layout, _ := parseStripes(inMemory)
	held := []piece{}
	for _, p := range pieces {
		if layout.holds(p) {
			held = append(held, p)
		}
	}
	if err := checkPieces(stripedFile{layout, file, memory}, held); err != nil {
		return fmt.Errorf("in the stripes kept in memory: %w", err)
	}
	return nil
}

// checkPieces reads the pieces from file and compares each with its hash
func checkPieces(file io.ReaderAt, pieces []piece) error {
	g := errgroup.Group{}
	g.SetLimit(runtime.NumCPU())
	for _, p := range pieces {
		g.Go(func() error {
			hash := sha256.New()
			n, err := io.Copy(hash, io.NewSectionReader(file, int64(p.Offset), int64(p.Len)))
			if err != nil {
				return err
			}
			if uint64(n) != p.Len || !bytes.Equal(hash.Sum(nil), p.Digest[:]) {
				return fmt.Errorf("%d bytes at offset %d differ", p.Len, p.Offset)
			}
			return nil
		})
	}
	return g.Wait()
}
