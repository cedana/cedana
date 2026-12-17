package manifest

import (
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type buffer struct{ bytes.Buffer }

func (*buffer) Close() error { return nil }

func TestStreams(t *testing.T) {
	keys := t.TempDir()
	key := filepath.Join(keys, "key")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(keys, "other")
	if _, err := GenerateKey(other); err != nil {
		t.Fatal(err)
	}

	// Streams of no bytes, less than a chunk, whole chunks, and chunks and a part
	sizes := map[string]int{"img-0": 0, "img-1": 1000, "img-2": 2 * STREAM_CHUNK_SIZE, "img-3": STREAM_CHUNK_SIZE + 12345}
	content := map[string][]byte{}
	signer, err := NewStreamSigner("streamed", key)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for name, size := range sizes {
		names = append(names, name)
		content[name] = make([]byte, size)
		rand.Read(content[name])
		stored := &buffer{}
		w := signer.Writer(name, stored)
		if _, _, err := signer.Sign(); err == nil {
			t.Fatal("signed with a stream still open")
		}
		// In writes that do not line up with chunks
		for rest := content[name]; len(rest) > 0; {
			n := min(len(rest), 1<<20+7)
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := w.Close(); err != nil || !bytes.Equal(stored.Bytes(), content[name]) {
			t.Fatalf("%s: stored %d of %d bytes, err %v", name, stored.Len(), size, err)
		}
	}
	data, sigData, err := signer.Sign()
	if err != nil {
		t.Fatal(err)
	}

	read := func(v *StreamVerifier, name string, stored []byte) ([]byte, error) {
		r, err := v.Reader(name, io.NopCloser(bytes.NewReader(stored)))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	}

	v, err := VerifyStreams(data, sigData, key+".pub", names)
	if err != nil {
		t.Fatal(err)
	}
	if v.Manifest.Name != "streamed" {
		t.Errorf("name %q", v.Manifest.Name)
	}
	for name := range sizes {
		if v.Complete() == nil {
			t.Fatal("complete before every stream was read")
		}
		got, err := read(v, name, content[name])
		if err != nil || !bytes.Equal(got, content[name]) {
			t.Fatalf("%s: read %d bytes, err %v", name, len(got), err)
		}
	}
	if err := v.Complete(); err != nil {
		t.Fatal(err)
	}

	// The same streams are a signed checkpoint when they are files in a directory
	dir := t.TempDir()
	for name, bytes := range content {
		os.WriteFile(filepath.Join(dir, name), bytes, 0o600)
	}
	os.WriteFile(filepath.Join(dir, MANIFEST_FILE), data, 0o600)
	os.WriteFile(filepath.Join(dir, SIGNATURE_FILE), sigData, 0o600)
	if _, err := Verify(dir, key+".pub", false); err != nil {
		t.Errorf("as a directory: %v", err)
	}

	// What must be refused
	big := content["img-3"]
	flipped := bytes.Clone(big)
	flipped[STREAM_CHUNK_SIZE+5] ^= 1
	for what, stored := range map[string][]byte{
		"a changed byte": flipped,
		"a cut stream":   big[:len(big)-1],
		"a cut chunk":    big[:STREAM_CHUNK_SIZE],
		"a longer one":   append(bytes.Clone(big), 0),
		"another stream": content["img-1"],
	} {
		v, _ := VerifyStreams(data, sigData, key+".pub", names)
		got, err := read(v, "img-3", stored)
		if err == nil || !strings.Contains(err.Error(), "modified") {
			t.Errorf("%s: err %v", what, err)
		}
		// Only chunks that were signed were given out
		if len(got) > len(big) || !bytes.Equal(got, big[:len(got)]) || what != "a longer one" && len(got) > STREAM_CHUNK_SIZE {
			t.Errorf("%s: %d bytes were given out", what, len(got))
		}
		if v.Complete() == nil {
			t.Errorf("%s: complete", what)
		}
	}
	if got, err := read(v, "img-9", nil); err == nil {
		t.Errorf("a stream that was not signed: %d bytes", len(got))
	}
	for what, names := range map[string][]string{
		"a stream missing": names[1:],
		"a stream added":   append([]string{"img-9"}, names...),
		"a stream twice":   append([]string{names[0]}, names...),
	} {
		if _, err := VerifyStreams(data, sigData, key+".pub", names); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	if _, err := VerifyStreams(data, sigData, other+".pub", names); err == nil {
		t.Error("accepted with a key that did not sign it")
	}
	changed := bytes.Replace(data, []byte("streamed"), []byte("streamex"), 1)
	if _, err := VerifyStreams(changed, sigData, key+".pub", names); err == nil {
		t.Error("accepted a changed manifest")
	}

	// A stream that storage failed to write is not signed for
	failing := signer.Writer("img-4", failWriter{})
	failing.Write([]byte("x"))
	failing.Close()
	if signed, _, _ := signer.Sign(); bytes.Contains(signed, []byte("img-4")) {
		t.Error("a failed stream is in the manifest")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }
func (failWriter) Close() error              { return nil }
