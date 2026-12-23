package signing

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignAndVerify(t *testing.T) {
	keys := t.TempDir()
	key := filepath.Join(keys, "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if _, err := GenerateKey(other); err != nil {
		t.Fatal(err)
	}

	// A checkpoint with a file of several chunks, an empty file, a subdirectory and a symlink
	checkpoint := func() string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2500)), 0o644)
		os.WriteFile(filepath.Join(dir, "empty.img"), nil, 0o644)
		os.Mkdir(filepath.Join(dir, "sub"), 0o755)
		os.WriteFile(filepath.Join(dir, "sub", "core.img"), []byte("core"), 0o644)
		os.Symlink("../parent", filepath.Join(dir, "parent"))
		if err := Sign(dir, "ckpt", key, ""); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	cases := map[string]struct {
		tamper  func(dir string)
		trusted string
		want    string // "" if it must verify
	}{
		"untouched":         {func(string) {}, key + ".pub", ""},
		"trusted directory": {func(string) {}, keys, ""},
		"restore log added": {func(dir string) { os.WriteFile(filepath.Join(dir, "criu-restore.log"), []byte("log"), 0o644) }, keys, ""},
		"byte flipped": {func(dir string) {
			os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2499)+"y"), 0o644)
		}, keys, "modified"},
		"file removed":    {func(dir string) { os.Remove(filepath.Join(dir, "empty.img")) }, keys, "missing"},
		"file added":      {func(dir string) { os.WriteFile(filepath.Join(dir, "tty-info.img"), []byte("new"), 0o644) }, keys, "added"},
		"log added below": {func(dir string) { os.WriteFile(filepath.Join(dir, "sub", "x.log"), []byte("new"), 0o644) }, keys, "added"},
		"symlink retargeted": {func(dir string) {
			os.Remove(filepath.Join(dir, "parent"))
			os.Symlink("/etc", filepath.Join(dir, "parent"))
		}, keys, "modified"},
		"file swapped for symlink": {func(dir string) {
			os.Remove(filepath.Join(dir, "sub", "core.img"))
			os.Symlink("/etc/hostname", filepath.Join(dir, "sub", "core.img"))
		}, keys, "modified"}, // a link to a file only root can change is read as that file
		"manifest edited": {func(dir string) {
			data, _ := os.ReadFile(filepath.Join(dir, MANIFEST_FILE))
			os.WriteFile(filepath.Join(dir, MANIFEST_FILE), []byte(strings.Replace(string(data), `"ckpt"`, `"evil"`, 1)), 0o644)
		}, keys, "not valid"},
		"signature removed": {func(dir string) { os.Remove(filepath.Join(dir, SIGNATURE_FILE)) }, keys, "no signature"},
		"untrusted key":     {func(string) {}, other + ".pub", "not trusted"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := checkpoint()
			c.tamper(dir)
			_, err := Verify(dir, c.trusted, false)
			if c.want == "" && err != nil {
				t.Fatalf("must verify: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want an error with %q, got: %v", c.want, err)
			}
		})
	}

	t.Run("signing key readable by others", func(t *testing.T) {
		os.Chmod(key, 0o644)
		defer os.Chmod(key, 0o600)
		if err := Sign(t.TempDir(), "ckpt", key, ""); err == nil {
			t.Fatal("must refuse a signing key that others can read")
		}
	})
}

func TestChunks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcc"), 0o644)
	files, err := hashDir(dir, 4, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	before := files["f"].Chunks
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcd"), 0o644)
	files, _ = hashDir(dir, 4, nil, false)
	after := files["f"].Chunks
	if len(before) != 3 || before[0] != after[0] || before[1] != after[1] || before[2] == after[2] {
		t.Fatalf("want 3 chunks with only the last one changed: %v %v", before, after)
	}
}

// A link planted where the manifest goes is replaced, not written through.
func TestSignPlantedLink(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
	os.Symlink(victim, filepath.Join(dir, MANIFEST_FILE))
	os.Symlink(victim, filepath.Join(dir, SIGNATURE_FILE))

	if err := Sign(dir, "ckpt", key, ""); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Fatalf("signing wrote through a link: %q", data)
	}
	if _, err := Verify(dir, key+".pub", false); err != nil {
		t.Fatal(err)
	}
}

// A link (but CRIU's to the parent checkpoint) could lead a signed name to unsigned content.
func TestSignRefusesLinks(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "payload.log"), []byte("{}"), 0o644)
	os.Symlink("payload.log", filepath.Join(dir, "process_state.json"))
	if err := Sign(dir, "ckpt", key, ""); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("want an error with \"is a link\", got: %v", err)
	}
}

// CRIU's log and stats are not signed, and CRIU opens them by name as root: a link left
// under one of those names would have it write wherever the link leads.
func TestUnsignedNamesAreRegularFiles(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	for _, name := range []string{"criu-restore.log", "stats-restore", "stats-dump"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
		os.WriteFile(filepath.Join(dir, "criu-dump.log"), []byte("log"), 0o644)
		os.Symlink(victim, filepath.Join(dir, name))
		if err := Sign(dir, "ckpt", key, ""); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("%s as a link must not be signed, got: %v", name, err)
		}
		// Left after the checkpoint was signed
		os.Remove(filepath.Join(dir, name))
		if err := Sign(dir, "ckpt", key, ""); err != nil {
			t.Fatal(err)
		}
		os.Symlink(victim, filepath.Join(dir, name))
		if _, err := Verify(dir, key+".pub", true); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("%s as a link must not verify, got: %v", name, err)
		}
	}
}

// Storage may keep a checkpoint's large files elsewhere and leave links to them (CSX's backing
// files). A restore reads through such a link only where no one but root could change the file.
func TestVerifyStorageLinks(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	dir, backing := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"), []byte(strings.Repeat("x", 2500)), 0o600)
	if err := Sign(dir, "ckpt", key, ""); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, "gpu-mem-0-0"), filepath.Join(backing, "gpu-mem-0-0"))
	os.Symlink(filepath.Join(backing, "gpu-mem-0-0"), filepath.Join(dir, "gpu-mem-0-0"))

	// As root, or as this user for a file of its own
	os.Chmod(backing, 0o755)
	_, err := Verify(dir, key+".pub", false)
	if err != nil {
		t.Fatalf("a link to a file only root can change must verify: %v", err)
	}
	os.WriteFile(filepath.Join(backing, "gpu-mem-0-0"), []byte(strings.Repeat("y", 2500)), 0o600)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Fatalf("changed content behind the link must be refused, got: %v", err)
	}
	os.Chmod(backing, 0o777)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "not a file only root can change") {
		t.Fatalf("a link into a directory others can write must be refused, got: %v", err)
	}
}

// writePieces writes the hashes of dir/name the way the GPU plugin does
func writePieces(t *testing.T, dir, name string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	count := (len(data) + pieceMaxSize - 1) / pieceMaxSize
	binary.Write(out, binary.LittleEndian, [2]uint32{piecesMagic, piecesVersion})
	binary.Write(out, binary.LittleEndian, [2]uint64{uint64(count), uint64(len(data))})
	for at := 0; at < len(data); at += pieceMaxSize {
		part := data[at:min(at+pieceMaxSize, len(data))]
		binary.Write(out, binary.LittleEndian, piece{uint64(at), uint64(len(part)), sha256.Sum256(part)})
	}
	if err := os.WriteFile(filepath.Join(dir, PIECES_PREFIX+name), out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFilesHashedByGPUPlugin(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	newDir := func() string {
		// A name that is also a pattern: the checkpoint's own files are the only ones touched
		dir := filepath.Join(t.TempDir(), "ckpt[1]")
		os.Mkdir(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte("pages"), 0o644)
		os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"), bytes.Repeat([]byte("gpu"), pieceMaxSize), 0o644)
		writePieces(t, dir, "gpu-mem-0-0")
		return dir
	}
	flip := func(dir string) {
		file, _ := os.OpenFile(filepath.Join(dir, "gpu-mem-0-0"), os.O_WRONLY, 0)
		file.WriteAt([]byte("X"), 2*pieceMaxSize+7)
		file.Close()
	}

	t.Run("the plugin vouches for its hashes", func(t *testing.T) {
		dir := newDir()
		_, gpuFiles, err := hashedFiles(dir)
		if err != nil || gpuFiles == "" {
			t.Fatalf("hashedFiles: %q, %v", gpuFiles, err)
		}
		if err := Sign(dir, "ckpt", key, "sha256:00;files="+gpuFiles); err != nil {
			t.Fatal(err)
		}
		signed, err := Verify(dir, key+".pub", false)
		if err != nil {
			t.Fatal(err)
		}
		if signed.GPUFiles != gpuFiles || signed.Files["gpu-mem-0-0"].HashedBy != PIECES_PREFIX+"gpu-mem-0-0" || len(signed.Files["gpu-mem-0-0"].Chunks) != 0 {
			t.Fatalf("gpu-mem-0-0 was not left to its hashes: %+v", signed.Files["gpu-mem-0-0"])
		}

		flip(dir)
		if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "gpu-mem-0-0 was modified") {
			t.Fatalf("a modified file passed without the plugin: %v", err)
		}
		// Left to the plugin, which reads the file anyway: the caller must see it report GPUFiles
		if signed, err := Verify(dir, key+".pub", true); err != nil || signed.GPUFiles != gpuFiles {
			t.Fatalf("Verify left to the plugin: %v", err)
		}

		// The hashes themselves are signed
		writePieces(t, dir, "gpu-mem-0-0")
		if _, err := Verify(dir, key+".pub", true); err == nil || !strings.Contains(err.Error(), PIECES_PREFIX+"gpu-mem-0-0 was modified") {
			t.Fatalf("modified hashes passed: %v", err)
		}
	})

	t.Run("hashes the plugin does not vouch for are not relied on", func(t *testing.T) {
		for _, checksum := range []string{"", "sha256:00", "files=sha256:00"} {
			dir := newDir()
			writePieces(t, dir, "pages-1.img") // left by someone else
			if err := Sign(dir, "ckpt", key, checksum); err != nil {
				t.Fatal(err)
			}
			flip(dir)
			if _, err := Verify(dir, key+".pub", true); err == nil || !strings.Contains(err.Error(), "gpu-mem-0-0 was modified") {
				t.Fatalf("checksum %q: a modified file passed: %v", checksum, err)
			}
			if left, _ := piecesFiles(dir); len(left) != 0 {
				t.Fatalf("checksum %q: hashes nobody vouches for were left for the plugin: %v", checksum, left)
			}
		}
	})

	t.Run("hashes that do not cover their file are not relied on", func(t *testing.T) {
		dir := newDir()
		os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"), bytes.Repeat([]byte("gpu"), pieceMaxSize+1), 0o644)
		if hashed, gpuFiles, _ := hashedFiles(dir); len(hashed) != 0 || gpuFiles != "" {
			t.Fatalf("hashes of a shorter file were accepted: %v", hashed)
		}
	})
}

func TestVerifyStripesInMemory(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	// Stripes of a piece and a half: every other piece lies across two stripes
	const stripe = pieceMaxSize * 3 / 2
	stripes := fmt.Sprintf(".csxram.%d.1.2", stripe)
	dir := t.TempDir()
	data := make([]byte, 5*pieceMaxSize+100)
	for i := range data {
		data[i] = byte(i / 251)
	}
	os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte("pages"), 0o644)
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"), data, 0o644)
	writePieces(t, dir, "gpu-mem-0-0")
	_, gpuFiles, err := hashedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Sign(dir, "ckpt", key, "sha256:00;files="+gpuFiles); err != nil {
		t.Fatal(err)
	}

	// What the storage adds afterwards: a copy with the even stripes only
	memory := make([]byte, len(data))
	for at := 0; at < len(data); at += 2 * stripe {
		copy(memory[at:min(at+stripe, len(data))], data[at:])
	}
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	for _, gpuChecks := range []bool{false, true} {
		if _, err := Verify(dir, key+".pub", gpuChecks); err != nil {
			t.Fatalf("stripes of a file with hashes must be accepted (gpuChecks %v): %v", gpuChecks, err)
		}
	}

	memory[2*stripe+5] ^= 1
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "stripes kept in memory") {
		t.Fatalf("changed stripes must be refused, got: %v", err)
	}
	memory[2*stripe+5] ^= 1
	memory[stripe+5] ^= 1 // not a stripe that is read from memory
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	if _, err := Verify(dir, key+".pub", false); err != nil {
		t.Fatal(err)
	}

	// Small stripes: a piece that starts and ends in stripes read from the backing store has
	// stripes read from memory in between
	os.Remove(filepath.Join(dir, "gpu-mem-0-0"+stripes))
	small := "gpu-mem-0-0.csxram.4096.2.3"
	layout, _ := parseStripes(small)
	if layout.inMemory(16) || !layout.inMemory(18) || layout.inMemory(31) {
		t.Fatal("the second piece must start and end on the backing store")
	}
	copy(memory, data)
	memory[18*4096+5] ^= 1
	os.WriteFile(filepath.Join(dir, small), memory, 0o600)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "stripes kept in memory") {
		t.Fatalf("a changed stripe inside a piece must be refused, got: %v", err)
	}
	memory[18*4096+5] ^= 1
	memory[16*4096+5] ^= 1 // read from the backing store
	os.WriteFile(filepath.Join(dir, small), memory, 0o600)
	if _, err := Verify(dir, key+".pub", false); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, small), filepath.Join(dir, "gpu-mem-0-0"+stripes))

	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0.csxram.4096.0.1"), memory, 0o600)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "added after it was signed") {
		t.Fatalf("a second set of stripes must be refused, got: %v", err)
	}
	os.Remove(filepath.Join(dir, "gpu-mem-0-0.csxram.4096.0.1"))
	os.WriteFile(filepath.Join(dir, "pages-1.img"+stripes), []byte("pages"), 0o600)
	if _, err := Verify(dir, key+".pub", false); err == nil || !strings.Contains(err.Error(), "added after it was signed") {
		t.Fatalf("stripes of a file without hashes must be refused, got: %v", err)
	}
}

// gpuChain is the GPU plugin's file naming parent, with a header of the given size
func gpuChain(parent string, header int) []byte {
	out := make([]byte, header)
	binary.LittleEndian.PutUint64(out, gpuFileMagic)
	binary.LittleEndian.PutUint16(out[8:], gpuChainType)
	binary.LittleEndian.PutUint16(out[10:], gpuChainVersion)
	binary.LittleEndian.PutUint32(out[12:], uint32(header))
	out = append(out, make([]byte, gpuChainIDLen)...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(parent)))
	return append(out, parent...)
}

func TestGPUParent(t *testing.T) {
	newer := gpuChain("/a", gpuFileHeader)
	newer[10]++
	oversized := gpuChain("/a", gpuFileHeader)
	binary.LittleEndian.PutUint32(oversized[12:], 1<<31)
	for _, c := range []struct {
		name, parent string
		data         []byte
		ok           bool
	}{
		{"no parent", "", gpuChain("", gpuFileHeader), true},
		{"parent", "/a", gpuChain("/a", gpuFileHeader), true},
		{"longer header", "/a", gpuChain("/a", gpuFileHeader+16), true},
		{"relative parent", "", gpuChain("a", gpuFileHeader), false},
		{"newer version", "", newer, false},
		{"header past the end", "", oversized, false},
		{"cut short", "", gpuChain("/a", gpuFileHeader)[:gpuFileHeader+10], false},
		{"trailing bytes", "", append(gpuChain("/a", gpuFileHeader), 'x'), false},
		{"empty", "", nil, false},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, gpuChainFile), c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := GPUParent(dir); (err == nil) != c.ok || got != c.parent {
			t.Errorf("%s: got %q, %v", c.name, got, err)
		}
	}
}

func TestVerifyChain(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	// What the GPU plugin writes in a checkpoint made on top of parent
	chainFile := func(dir, parent string) {
		if err := os.WriteFile(filepath.Join(dir, gpuChainFile), gpuChain(parent, gpuFileHeader), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := func(content, parent string, sign bool) string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"), []byte(content), 0o600)
		chainFile(dir, parent)
		if sign {
			if err := Sign(dir, "ckpt", key, ""); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	base := checkpoint("base", "", true)
	middle := checkpoint("middle", base, true)
	leaf := checkpoint("leaf", middle, true)
	if _, err := VerifyChain(leaf, key+".pub", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(leaf, key+".pub", false, func(dir string) bool { return dir != base }); err == nil || !strings.Contains(err.Error(), "not a directory only root can change") {
		t.Fatalf("a parent that others can change must be refused, got: %v", err)
	}

	os.WriteFile(filepath.Join(base, "gpu-mem-0-0"), []byte("BASE"), 0o600)
	if _, err := VerifyChain(leaf, key+".pub", false, nil); err == nil || !strings.Contains(err.Error(), "modified after it was signed") {
		t.Fatalf("a changed parent must be refused, got: %v", err)
	}
	// Signed again by the same key, it is still not the checkpoint that middle was made on
	os.Remove(filepath.Join(base, MANIFEST_FILE))
	os.Remove(filepath.Join(base, SIGNATURE_FILE))
	if err := Sign(base, "ckpt", key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(base, key+".pub", false); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(leaf, key+".pub", false, nil); err == nil || !strings.Contains(err.Error(), "not the one this checkpoint was made on top of") {
		t.Fatalf("another checkpoint in a parent's place must be refused, got: %v", err)
	}

	unsigned := checkpoint("unsigned", "", false)
	onUnsigned := checkpoint("leaf", unsigned, true)
	if _, err := VerifyChain(onUnsigned, key+".pub", false, nil); err == nil || !strings.Contains(err.Error(), "has no signature") {
		t.Fatalf("an unsigned parent must be refused, got: %v", err)
	}

	loop := checkpoint("loop", "", true)
	chainFile(loop, loop)
	os.Remove(filepath.Join(loop, MANIFEST_FILE))
	os.Remove(filepath.Join(loop, SIGNATURE_FILE))
	if err := Sign(loop, "ckpt", key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(loop, key+".pub", false, nil); err == nil || !strings.Contains(err.Error(), "does not end") {
		t.Fatalf("a checkpoint that is its own parent must be refused, got: %v", err)
	}
}

// A parent's files that the GPU plugin hashed are left to the plugin only when the caller
// will see the plugin report its checks: a checkpoint with no such files of its own gives
// nothing to wait for, so its parents are then checked in full.
func TestVerifyChainChecksParentsWithoutProof(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	os.WriteFile(filepath.Join(parent, "gpu-mem-0-0"), bytes.Repeat([]byte("gpu"), pieceMaxSize), 0o644)
	writePieces(t, parent, "gpu-mem-0-0")
	_, gpuFiles, err := hashedFiles(parent)
	if err != nil || gpuFiles == "" {
		t.Fatalf("hashedFiles: %q, %v", gpuFiles, err)
	}
	if err := Sign(parent, "parent", key, "sha256:00;files="+gpuFiles); err != nil {
		t.Fatal(err)
	}

	// On top of it, a checkpoint whose own files the plugin did not hash
	leaf := t.TempDir()
	os.WriteFile(filepath.Join(leaf, "pages-1.img"), []byte("pages"), 0o644)
	os.WriteFile(filepath.Join(leaf, gpuChainFile), gpuChain(parent, gpuFileHeader), 0o600)
	if err := Sign(leaf, "leaf", key, ""); err != nil {
		t.Fatal(err)
	}

	signed, err := VerifyChain(leaf, key+".pub", true, nil)
	if err != nil || signed.GPUFiles != "" {
		t.Fatalf("VerifyChain: %v, GPU files %q", err, signed.GPUFiles)
	}
	file, _ := os.OpenFile(filepath.Join(parent, "gpu-mem-0-0"), os.O_WRONLY, 0)
	file.WriteAt([]byte("X"), 2*pieceMaxSize+7)
	file.Close()
	if _, err := VerifyChain(leaf, key+".pub", true, nil); err == nil || !strings.Contains(err.Error(), "modified after it was signed") {
		t.Fatalf("a changed file of a parent must be refused when no plugin report is expected, got: %v", err)
	}
}

// checkpoint.trusted_keys may be a directory of public keys, whatever its name
func TestTrustedKeysDirectory(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys[1]")
	os.Mkdir(keys, 0o755)
	key := filepath.Join(keys, "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKey(filepath.Join(keys, "other")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
	if err := Sign(dir, "ckpt", key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(dir, keys, false); err != nil {
		t.Fatalf("a checkpoint signed by a key in the directory must verify: %v", err)
	}
	if _, err := Verify(dir, t.TempDir(), false); err == nil || !strings.Contains(err.Error(), "no trusted checkpoint keys") {
		t.Fatalf("a directory with no keys must be refused, got: %v", err)
	}
}
