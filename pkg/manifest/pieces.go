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

type piecesHeader struct {
	Magic    uint32
	Version  uint32
	Count    uint64
	FileSize uint64
}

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

	reader := bytes.NewReader(data)
	var header piecesHeader
	if err := binary.Read(reader, binary.LittleEndian, &header); err != nil ||
		header.Magic != piecesMagic || header.Version != piecesVersion ||
		header.FileSize != uint64(size) || header.Count != uint64(reader.Len())/uint64(binary.Size(piece{})) {
		return nil, sum, fmt.Errorf("%s does not hold the hashes of a %d byte file", path, size)
	}
	// Decoded by hand: binary.Read takes a third of a second for the million pieces of an
	// 80 GiB file
	const pieceSize = 16 + sha256.Size
	rest := data[len(data)-reader.Len():]
	if uint64(len(rest)) != header.Count*pieceSize {
		return nil, sum, fmt.Errorf("%s is not a file of hashes", path)
	}
	pieces := make([]piece, header.Count)
	for i := range pieces {
		raw := rest[i*pieceSize:]
		pieces[i].Offset = binary.LittleEndian.Uint64(raw)
		pieces[i].Len = binary.LittleEndian.Uint64(raw[8:])
		copy(pieces[i].Digest[:], raw[16:pieceSize])
	}
	at := uint64(0)
	for _, p := range pieces {
		if p.Offset != at || p.Len == 0 || p.Len > pieceMaxSize {
			return nil, sum, fmt.Errorf("%s does not cover its file", path)
		}
		at += p.Len
	}
	if at != header.FileSize {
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

// checkPieces reads the file at path and compares it with its hashes
func checkPieces(path string, pieces []piece) error {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	defer allCPUs()()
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

// checkStripes checks the pieces that are at least partly in the stripes of a file that its
// storage keeps in memory (see stripesOf), reading as a reader of the file would: those
// stripes from the copy in memory, the others from the file.
func checkStripes(path, memoryPath string, pieces []piece, stripe, n, k uint64) error {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	memory, err := os.OpenFile(memoryPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer memory.Close()
	inMemory := func(offset uint64) bool {
		i := offset / stripe
		return (i+1)*n/k == i*n/k
	}

	defer allCPUs()()
	g := errgroup.Group{}
	g.SetLimit(runtime.NumCPU())
	for _, p := range pieces {
		if p.Len == 0 || !inMemory(p.Offset) && !inMemory(p.Offset+p.Len-1) {
			continue
		}
		g.Go(func() error {
			hash := sha256.New()
			for offset, end := p.Offset, p.Offset+p.Len; offset < end; {
				from, stop := file, min(end, (offset/stripe+1)*stripe)
				if inMemory(offset) {
					from = memory
				}
				n, err := io.Copy(hash, io.NewSectionReader(from, int64(offset), int64(stop-offset)))
				if err != nil {
					return err
				}
				if uint64(n) != stop-offset {
					return fmt.Errorf("%d bytes at offset %d are missing", p.Len, p.Offset)
				}
				offset = stop
			}
			if !bytes.Equal(hash.Sum(nil), p.Digest[:]) {
				return fmt.Errorf("%d bytes at offset %d differ in the stripes kept in memory", p.Len, p.Offset)
			}
			return nil
		})
	}
	return g.Wait()
}
