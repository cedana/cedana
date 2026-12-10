package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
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
		}, keys, "is a link"},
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
	files, err := hashDir(dir, 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := files["f"].Chunks
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcd"), 0o644)
	files, _ = hashDir(dir, 4, nil)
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

// writePieces writes the hashes of dir/name the way the GPU plugin does
func writePieces(t *testing.T, dir, name string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	count := (len(data) + pieceMaxSize - 1) / pieceMaxSize
	binary.Write(out, binary.LittleEndian, piecesHeader{piecesMagic, piecesVersion, uint64(count), uint64(len(data))})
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
