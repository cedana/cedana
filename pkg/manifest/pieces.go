package manifest

// Hashes the GPU plugin takes of its own files (cedana-gpu's file_hashes.h)
//
// As it writes a file <name>, the plugin writes "sha256.<name>" beside it: the file cut into
// pieces, each with its SHA-256. On restore it checks each piece it reads. Signing such a file
// is then signing its small file of hashes, and neither the dump nor the restore reads the
// large file a second time.

import (
	"bytes"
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

	"golang.org/x/sync/errgroup"
)

const (
	PIECES_PREFIX = "sha256."

	piecesMagic   = 0x48534643 // "CFSH"
	piecesVersion = 1
	pieceMaxSize  = 64 << 10
)

type piece struct {
	Offset uint64
	Len    uint64
	Digest [sha256.Size]byte
}

// GPUFiles returns the part of a GPU plugin's dump or restore checksum that says which files
// it hashed, or checked against their hashes. Empty when it did neither.
func GPUFiles(checksum string) string {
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
	data, err := readNoFollow(path, 1<<30)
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
		if strings.HasPrefix(entry.Name(), PIECES_PREFIX) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// hashedFiles returns the files in dir that have a valid file of hashes beside them, and
// what the GPU plugin reports (see GPUFiles) when those are exactly the files it hashed.
func hashedFiles(dir string) (map[string]bool, string, error) {
	paths, err := piecesFiles(dir)
	if err != nil {
		return nil, "", err
	}
	hashed := map[string]bool{}
	lines := []string{}
	for _, path := range paths {
		name := strings.TrimPrefix(filepath.Base(path), PIECES_PREFIX)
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
		hashed[name] = true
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
	// Through a storage link, which hashDir has checked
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
