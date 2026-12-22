package manifest

// What storage does to a checkpoint directory after it is signed, and what Verify accepts of
// it: links to files kept elsewhere (see hashDir), and copies in memory of parts of them.

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// stripes describes <file>.csxram.<stripe bytes>.<n>.<k>: a sparse copy of a file that its
// storage (CSX) keeps on a backing store, holding the stripes that it also keeps in memory.
// n of every k stripes are only on the backing store.
//
// The copy is written after the checkpoint is signed, so it is not in the manifest. It is
// accepted only for a file with piece hashes, which whoever reads the stripes checks them
// against, exactly as it checks what it reads of the file itself.
type stripes struct {
	of         string // the file
	size, n, k uint64
}

func parseStripes(name string) (s stripes, ok bool) {
	of, rest, found := strings.Cut(name, ".csxram.")
	if !found || strings.Contains(name, "/") {
		return s, false
	}
	s.of = of
	if _, err := fmt.Sscanf(rest, "%d.%d.%d", &s.size, &s.n, &s.k); err != nil {
		return s, false
	}
	// Nothing but the three numbers, as the GPU plugin reads them, and none so large that
	// the arithmetic below could overflow
	return s, rest == fmt.Sprintf("%d.%d.%d", s.size, s.n, s.k) &&
		s.size > 0 && s.size%4096 == 0 && s.n < s.k && s.k <= 1<<16
}

// inMemory reports whether stripe i is read from the copy in memory
func (s stripes) inMemory(i uint64) bool {
	return (i+1)*s.n/s.k == i*s.n/s.k
}

// holds reports whether any of the piece is in a stripe kept in memory
func (s stripes) holds(p piece) bool {
	first, last := p.Offset/s.size, (p.Offset+p.Len-1)/s.size
	onlyOnBackingStore := (last+1)*s.n/s.k - first*s.n/s.k
	return onlyOnBackingStore < last-first+1
}

// stripedFile reads a file as its storage serves it: the stripes kept in memory from that
// copy, the others from the file.
type stripedFile struct {
	stripes
	file, memory io.ReaderAt
}

func (f stripedFile) ReadAt(buf []byte, offset int64) (n int, err error) {
	for n < len(buf) {
		at := uint64(offset) + uint64(n)
		stripe := at / f.size
		from := f.file
		if f.inMemory(stripe) {
			from = f.memory
		}
		end := min(uint64(len(buf)), uint64(n)+(stripe+1)*f.size-at)
		read, err := from.ReadAt(buf[n:end], int64(at))
		n += read
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// RootOnly reports whether only root can change the file or directory at path, or put
// another in its place: root owns it and every directory above it, and none is writable by
// others (a sticky directory above it, like /tmp, is fine). A process that is not root
// (a dump or restore without the daemon) counts its own user as it does root: what that
// user can change, it can change in the process as well.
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
	return ok && OwnUser(stat.Uid) && (!writable || sticky && info.Mode()&fs.ModeSticky != 0)
}

// OwnUser reports whether uid is root or the user this process runs as
func OwnUser(uid uint32) bool {
	return uid == 0 || uid == uint32(os.Geteuid())
}
