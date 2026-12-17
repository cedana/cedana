package streamer

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/pkg/manifest"
)

// A streamed checkpoint written through signedStorage is read back through verify, and is
// refused once anything in it is changed
func TestSignedStreams(t *testing.T) {
	ctx := context.Background()
	storage := &filesystem.Storage{}
	keys := t.TempDir()
	key := filepath.Join(keys, "key")
	if _, err := manifest.GenerateKey(key); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	signer, err := manifest.NewStreamSigner("streamed", key)
	if err != nil {
		t.Fatal(err)
	}
	shards := map[string][]byte{
		"img-0.lz4": bytes.Repeat([]byte("first shard "), 1<<19), // more than a chunk
		"img-1.lz4": []byte("second shard"),
	}
	for name, content := range shards {
		file, err := signedStorage{storage, signer}.Create(ctx, dir+"/"+name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeSignature(ctx, storage, dir, signer); err != nil {
		t.Fatal(err)
	}
	if streams, err := IsStreamable(ctx, storage, dir); err != nil || streams != 2 {
		t.Fatalf("the signature changed what is seen as streams: %d, %v", streams, err)
	}
	if _, err := manifest.Verify(dir, key+".pub", false); err != nil {
		t.Errorf("cedana checkpoint verify would refuse it: %v", err)
	}

	read := func() (err error) {
		verified, err := verify(ctx, storage, dir, key+".pub")
		if err != nil {
			return err
		}
		for name, content := range shards {
			file, err := verified.Open(ctx, dir+"/"+name)
			if err != nil {
				return err
			}
			got, err := io.ReadAll(file)
			file.Close()
			if err != nil {
				return err
			}
			if !bytes.Equal(got, content) {
				t.Fatalf("%s: read %d bytes of %d", name, len(got), len(content))
			}
		}
		return verified.verifier.Complete()
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "img-0.lz4")
	flipped := bytes.Clone(shards["img-0.lz4"])
	flipped[len(flipped)-1] ^= 1
	os.WriteFile(path, flipped, 0o600)
	if err := read(); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Errorf("a changed shard: %v", err)
	}
	os.WriteFile(path, shards["img-0.lz4"], 0o600)

	os.WriteFile(filepath.Join(dir, "img-2.lz4"), []byte("added"), 0o600)
	if err := read(); err == nil || !strings.Contains(err.Error(), "added") {
		t.Errorf("an added shard: %v", err)
	}
	os.Remove(filepath.Join(dir, "img-2.lz4"))

	os.Remove(filepath.Join(dir, "img-1.lz4"))
	if err := read(); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("a removed shard: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "img-1.lz4"), shards["img-1.lz4"], 0o600)
	if err := read(); err != nil {
		t.Fatalf("put back as it was: %v", err)
	}

	os.Remove(filepath.Join(dir, manifest.SIGNATURE_FILE))
	if err := read(); err == nil || !strings.Contains(err.Error(), "no signature") {
		t.Errorf("no signature: %v", err)
	}
}
