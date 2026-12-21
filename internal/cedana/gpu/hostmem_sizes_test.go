package gpu

import (
	"encoding/binary"
	"testing"

	"github.com/spf13/afero"
)

func writeHostmem(t *testing.T, fs afero.Fs, idx string, size uint64, name string, nameInMeta bool) {
	t.Helper()
	sz := binary.LittleEndian.AppendUint64(nil, size)
	seg := make([]byte, hostmemSegNameSize)
	copy(seg, name)
	meta := sz
	if nameInMeta {
		meta = append(append([]byte{}, sz...), seg...)
	}
	hdr := append(append(append([]byte{}, sz...), make([]byte, 8)...), seg...)
	afero.WriteFile(fs, "gpu-hostmem-metadata-"+idx, meta, 0o644)
	afero.WriteFile(fs, "gpu-hostmem-"+idx, append(hdr, make([]byte, 64)...), 0o644)
}

// A trainer: a 512 MiB segment dumped as worker 0 and a 4 GiB one as worker 3. Each file must get
// its own size, not worker 0's.
func TestHostmemSizesByPid(t *testing.T) {
	for _, inMeta := range []bool{false, true} {
		fs := afero.NewMemMapFs()
		writeHostmem(t, fs, "0", 512<<20, "/hostmem-2259", inMeta)
		writeHostmem(t, fs, "3", 4<<30, "/hostmem-1888", inMeta)
		sizes, fallback := hostmemSizesByPid(fs, false)
		if sizes[1888] != 4<<30 || sizes[2259] != 512<<20 || fallback != 512<<20 {
			t.Fatalf("nameInMeta=%v: sizes %v fallback %d", inMeta, sizes, fallback)
		}
		// A streamed dump can't reread the header: only names in the metadata match
		sizes, _ = hostmemSizesByPid(fs, true)
		if inMeta && sizes[1888] != 4<<30 || !inMeta && len(sizes) != 0 {
			t.Fatalf("stream nameInMeta=%v: sizes %v", inMeta, sizes)
		}
	}
}
