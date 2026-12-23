package gpu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/signing"
)

// A restore from a signed checkpoint stands only if the plugin reports having checked the
// files the daemon left to it.
func TestCheckFiles(t *testing.T) {
	before := config.Global.Checkpoint.Signing
	defer func() { config.Global.Checkpoint.Signing = before }()

	signed := context.WithValue(context.Background(), hasherKey, &hasher{proof: "sha256:aa"})
	cases := []struct {
		name     string
		ctx      context.Context
		mode     string
		checksum string
		fails    bool
	}{
		{"checked", signed, "require", "sha256:00;files=sha256:aa", false},
		{"checked, GPU verify off", signed, "require", "files=sha256:aa", false},
		{"plugin that does not check", signed, "require", "sha256:00", true},
		{"plugin checked other files", signed, "require", "files=sha256:bb", true},
		{"not checked, warn", signed, "warn", "", false},
		{"nothing left to the plugin", context.Background(), "require", "", false},
	}
	for _, c := range cases {
		config.Global.Checkpoint.Signing = c.mode
		err := checkFiles(c.ctx, &gpu.VerifySummary{Checksum: c.checksum})
		if (err != nil) != c.fails {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
}

// signDir signs the checkpoint in dir with the key at path
func signDir(dir, name, path string, hasher signing.Hasher) error {
	key, err := signing.LoadSigningKey(path)
	if err != nil {
		return err
	}
	return key.Sign(dir, name, hasher)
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
	if err := os.WriteFile(filepath.Join(dir, piecesPrefix+name), out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHasher(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := signing.CreateKey(key); err != nil {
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
		_, proof, err := hashedFiles(dir)
		if err != nil || proof == "" {
			t.Fatalf("hashedFiles: %q, %v", proof, err)
		}
		if err := signDir(dir, "ckpt", key, &hasher{checksum: "sha256:00;files=" + proof}); err != nil {
			t.Fatal(err)
		}
		signed, err := signing.Verify(dir, key+".pub", &hasher{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if signed.Proof != proof || signed.Files["gpu-mem-0-0"].HashedBy != piecesPrefix+"gpu-mem-0-0" || len(signed.Files["gpu-mem-0-0"].Chunks) != 0 {
			t.Fatalf("gpu-mem-0-0 was not left to its hashes: %+v", signed.Files["gpu-mem-0-0"])
		}

		flip(dir)
		if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err == nil || !strings.Contains(err.Error(), "gpu-mem-0-0 was modified") {
			t.Fatalf("a modified file passed without the plugin: %v", err)
		}
		// Left to the plugin, which reads the file anyway and proves it
		if signed, err := signing.Verify(dir, key+".pub", &hasher{}, true); err != nil || signed.Proof != proof {
			t.Fatalf("Verify left to the plugin: %v", err)
		}

		// The hashes themselves are signed
		writePieces(t, dir, "gpu-mem-0-0")
		if _, err := signing.Verify(dir, key+".pub", &hasher{}, true); err == nil || !strings.Contains(err.Error(), piecesPrefix+"gpu-mem-0-0 was modified") {
			t.Fatalf("modified hashes passed: %v", err)
		}
	})

	t.Run("hashes the plugin does not vouch for are not relied on", func(t *testing.T) {
		for _, checksum := range []string{"", "sha256:00", "files=sha256:00"} {
			dir := newDir()
			writePieces(t, dir, "pages-1.img") // left by someone else
			if err := signDir(dir, "ckpt", key, &hasher{checksum: checksum}); err != nil {
				t.Fatal(err)
			}
			flip(dir)
			if _, err := signing.Verify(dir, key+".pub", &hasher{}, true); err == nil || !strings.Contains(err.Error(), "gpu-mem-0-0 was modified") {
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
		if hashed, proof, _ := hashedFiles(dir); len(hashed) != 0 || proof != "" {
			t.Fatalf("hashes of a shorter file were accepted: %v", hashed)
		}
	})
}

func TestVerifyStripesInMemory(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := signing.CreateKey(key); err != nil {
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
	_, proof, err := hashedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := signDir(dir, "ckpt", key, &hasher{checksum: "sha256:00;files=" + proof}); err != nil {
		t.Fatal(err)
	}

	// What the storage adds afterwards: a copy with the even stripes only
	memory := make([]byte, len(data))
	for at := 0; at < len(data); at += 2 * stripe {
		copy(memory[at:min(at+stripe, len(data))], data[at:])
	}
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	for _, leave := range []bool{false, true} {
		if _, err := signing.Verify(dir, key+".pub", &hasher{}, leave); err != nil {
			t.Fatalf("stripes of a file with hashes must be accepted (leave %v): %v", leave, err)
		}
	}

	memory[2*stripe+5] ^= 1
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err == nil || !strings.Contains(err.Error(), "stripes kept in memory") {
		t.Fatalf("changed stripes must be refused, got: %v", err)
	}
	memory[2*stripe+5] ^= 1
	memory[stripe+5] ^= 1 // not a stripe that is read from memory
	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0"+stripes), memory, 0o600)
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err != nil {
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
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err == nil || !strings.Contains(err.Error(), "stripes kept in memory") {
		t.Fatalf("a changed stripe inside a piece must be refused, got: %v", err)
	}
	memory[18*4096+5] ^= 1
	memory[16*4096+5] ^= 1 // read from the backing store
	os.WriteFile(filepath.Join(dir, small), memory, 0o600)
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, small), filepath.Join(dir, "gpu-mem-0-0"+stripes))

	os.WriteFile(filepath.Join(dir, "gpu-mem-0-0.csxram.4096.0.1"), memory, 0o600)
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err == nil || !strings.Contains(err.Error(), "added after it was signed") {
		t.Fatalf("a second set of stripes must be refused, got: %v", err)
	}
	os.Remove(filepath.Join(dir, "gpu-mem-0-0.csxram.4096.0.1"))
	os.WriteFile(filepath.Join(dir, "pages-1.img"+stripes), []byte("pages"), 0o600)
	if _, err := signing.Verify(dir, key+".pub", &hasher{}, false); err == nil || !strings.Contains(err.Error(), "added after it was signed") {
		t.Fatalf("stripes of a file without hashes must be refused, got: %v", err)
	}
}

// A parent's files that the plugin hashed are left to it only when it will prove that it checked
// them: a checkpoint with no such files of its own has no proof to wait for, so its parents are
// then checked in full.
func TestVerifyChainChecksParentsWithoutProof(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := signing.CreateKey(key); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	os.WriteFile(filepath.Join(parent, "gpu-mem-0-0"), bytes.Repeat([]byte("gpu"), pieceMaxSize), 0o644)
	writePieces(t, parent, "gpu-mem-0-0")
	_, proof, err := hashedFiles(parent)
	if err != nil || proof == "" {
		t.Fatalf("hashedFiles: %q, %v", proof, err)
	}
	if err := signDir(parent, "parent", key, &hasher{checksum: "sha256:00;files=" + proof}); err != nil {
		t.Fatal(err)
	}

	// On top of it, a checkpoint whose own files the plugin did not hash
	leaf := t.TempDir()
	os.WriteFile(filepath.Join(leaf, "pages-1.img"), []byte("pages"), 0o644)
	if err := signDir(leaf, "leaf", key, &hasher{parent: parent}); err != nil {
		t.Fatal(err)
	}

	signed, err := signing.VerifyChain(leaf, key+".pub", &hasher{}, func(string) bool { return true })
	if err != nil || signed.Proof != "" {
		t.Fatalf("VerifyChain: %v, proof %q", err, signed.Proof)
	}
	file, _ := os.OpenFile(filepath.Join(parent, "gpu-mem-0-0"), os.O_WRONLY, 0)
	file.WriteAt([]byte("X"), 2*pieceMaxSize+7)
	file.Close()
	if _, err := signing.VerifyChain(leaf, key+".pub", &hasher{}, func(string) bool { return true }); err == nil || !strings.Contains(err.Error(), "modified after it was signed") {
		t.Fatalf("a changed file of a parent must be refused when no plugin report is expected, got: %v", err)
	}
}
