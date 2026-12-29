package streamer

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/spf13/afero"
)

func TestLongSocketDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("a", 120))
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, name := range []string{CAPTURE_SOCK, SERVE_SOCK} {
		addr := filepath.Join(socketDir(dir), name)
		l, err := net.Listen("unix", addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(path, name)); err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("unix", addr)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		l.Close()
	}
}

func TestGlob(t *testing.T) {
	streamerBinary := "/usr/local/bin/cedana-image-streamer"
	if _, err := os.Stat(streamerBinary); os.IsNotExist(err) {
		t.Skipf("streamer binary not found at %s, skipping integration test", streamerBinary)
	}

	tmpDir := t.TempDir()
	captureDir := filepath.Join(tmpDir, "capture")
	serveDir := filepath.Join(tmpDir, "serve")
	shardDir := filepath.Join(tmpDir, "shards")

	for _, dir := range []string{captureDir, serveDir, shardDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("failed to create dir %s: %v", dir, err)
		}
	}

	ctx := context.Background()
	storage := &filesystem.Storage{}
	images := imgPaths(shardDir, []string{"img-0", "img-1"})

	t.Log("Phase 1: Capture - writing files to streamer")
	dumpFs, waitDump, err := NewStreamingFs(
		ctx,
		streamerBinary,
		captureDir,
		storage,
		images,
		WRITE_ONLY,
	)
	if err != nil {
		t.Fatalf("failed to create streaming fs for dump: %v", err)
	}

	testFiles := map[string]string{
		"gpu-hostmem-0":    "hostmem data 0",
		"gpu-hostmem-1":    "hostmem data 1",
		"gpu-hostmem-2":    "hostmem data 2",
		"other-file.img":   "other data",
		"gpu-checkpoint-0": "checkpoint 0",
	}

	for filename, content := range testFiles {
		file, err := dumpFs.Create(filename)
		if err != nil {
			t.Fatalf("failed to create file %s: %v", filename, err)
		}
		if _, err := file.Write([]byte(content)); err != nil {
			file.Close()
			t.Fatalf("failed to write file %s: %v", filename, err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("failed to close file %s: %v", filename, err)
		}
	}

	if err := waitDump(); err != nil {
		t.Fatalf("dump wait failed: %v", err)
	}

	shardFiles, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatalf("failed to read shard dir: %v", err)
	}
	t.Logf("Created %d shard files", len(shardFiles))
	totalBytes := 0
	for _, f := range shardFiles {
		info, _ := f.Info()
		totalBytes += int(info.Size())
		t.Logf("  - %s (%d bytes)", f.Name(), info.Size())
	}
	t.Logf("Total shard data: %d bytes", totalBytes)

	if totalBytes == 0 {
		t.Fatal("No data written to shards! Dump may have failed.")
	}
	if n := dumpFs.written.Load(); n != int64(totalBytes) {
		t.Errorf("the dump is said to be %d bytes, and is %d", n, totalBytes)
	}

	t.Log("Phase 2: Serve - reading files from shards and testing afero.Glob")
	restoreFs, waitRestore, err := NewStreamingFs(
		ctx,
		streamerBinary,
		serveDir,
		storage,
		images,
		READ_ONLY,
	)
	if err != nil {
		t.Fatalf("failed to create streaming fs for restore: %v", err)
	}
	defer waitRestore()

	sockPath := filepath.Join(serveDir, "streamer-serve.sock")
	for i := range 50 {
		if _, err := os.Stat(sockPath); err == nil {
			t.Logf("Streamer socket ready after %d ms", i*10)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("Streamer socket never appeared: %v", err)
	}

	t.Log("Testing afero.Glob patterns...")

	tests := []struct {
		pattern       string
		description   string
		expectedFiles []string
	}{
		{
			pattern:       "*",
			description:   "all files",
			expectedFiles: []string{"gpu-hostmem-0", "gpu-hostmem-1", "gpu-hostmem-2", "other-file.img", "gpu-checkpoint-0"},
		},
		{
			pattern:       "gpu-hostmem-*",
			description:   "gpu-hostmem files",
			expectedFiles: []string{"gpu-hostmem-0", "gpu-hostmem-1", "gpu-hostmem-2"},
		},
		{
			pattern:       "*.img",
			description:   "img files",
			expectedFiles: []string{"other-file.img"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			t.Logf("Testing afero.Glob pattern: %s", tt.pattern)
			matches, err := afero.Glob(restoreFs, tt.pattern)
			if err != nil {
				t.Fatalf("afero.Glob(%q) failed: %v", tt.pattern, err)
			}

			t.Logf("Got matches: %v", matches)

			if len(matches) == 0 && len(tt.expectedFiles) > 0 {
				t.Errorf("afero.Glob(%q) returned empty results, expected %d files: %v",
					tt.pattern, len(tt.expectedFiles), tt.expectedFiles)
				return
			}

			if len(matches) != len(tt.expectedFiles) {
				t.Errorf("afero.Glob(%q) = %d matches, want %d. Got: %v",
					tt.pattern, len(matches), len(tt.expectedFiles), matches)
			}

			matchMap := make(map[string]bool)
			for _, match := range matches {
				matchMap[match] = true
			}

			for _, expected := range tt.expectedFiles {
				if !matchMap[expected] {
					t.Errorf("afero.Glob(%q) missing expected file %q. Got: %v",
						tt.pattern, expected, matches)
				}
			}
		})
	}

	t.Log("Testing file content retrieval for all matched files...")
	allMatches, err := restoreFs.glob("*")
	if err != nil {
		t.Fatalf("Failed to glob all files: %v", err)
	}

	for _, filename := range allMatches {
		file, err := restoreFs.Open(filename)
		if err != nil {
			t.Errorf("failed to open %s: %v", filename, err)
			continue
		}

		expectedContent := testFiles[filename]
		buf := make([]byte, len(expectedContent))
		n, err := file.Read(buf)
		file.Close()

		if err != nil {
			t.Errorf("failed to read %s: %v", filename, err)
			continue
		}

		if n != len(expectedContent) {
			t.Errorf("%s: read %d bytes, expected %d", filename, n, len(expectedContent))
			continue
		}

		if string(buf) != expectedContent {
			t.Errorf("%s: content = %q, expected %q", filename, string(buf), expectedContent)
		} else {
			t.Logf("%s: content verified", filename)
		}
	}
}

// unlisted is storage whose user may not list it
type unlisted struct{ filesystem.Storage }

func (*unlisted) IsDir(context.Context, string) (bool, error) {
	return false, errors.New("may not list")
}

// A dump's images are the ones its manifest names, or in one without, those storage lists.
func TestStreamedImages(t *testing.T) {
	dir := t.TempDir()
	names, err := imgNames(2, "lz4")
	if err != nil || !slices.Equal(names, []string{"img-0.lz4", "img-1.lz4"}) {
		t.Fatalf("names %v, %v", names, err)
	}
	for _, name := range append(names, "other") {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	streamed := &daemon.Manifest{Labels: map[string]string{manifest.LabelStreams: strings.Join(names, ",")}}
	for _, c := range []struct {
		what    string
		storage cedana_io.Storage
		path    string
		m       *daemon.Manifest
		want    []string
	}{
		{"named, not listed", &unlisted{}, "cedana://ci/c1", streamed, names},
		{"named like a tarball", &unlisted{}, "cedana://ci/c1.tar.lz4", streamed, names},
		{"a tarball, not listed", &unlisted{}, "cedana://ci/c1.tar.lz4", &daemon.Manifest{}, nil},
		{"not named", &filesystem.Storage{}, dir, &daemon.Manifest{}, names},
		{"names of files elsewhere", &unlisted{}, "cedana://ci/c1", &daemon.Manifest{Labels: map[string]string{manifest.LabelStreams: "../img-0,../../x"}}, []string{"img-0"}},
	} {
		got, err := StreamedImages(context.Background(), c.storage, c.path, c.m)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v", c.what, got, err)
		}
	}
	if _, err := StreamedImages(context.Background(), &unlisted{}, "cedana://ci/c1", &daemon.Manifest{}); err == nil {
		t.Error("a dump that names none was read without being listed")
	}
}
