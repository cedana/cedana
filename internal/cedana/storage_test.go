package cedana

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/manifest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckLocalCheckpoint(t *testing.T) {
	root := t.TempDir()
	write := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tarball := write("ckpt.tar.lz4")
	plain := write("notes.txt")
	write("criu/inventory.img")
	write("streamed/img-0")
	write("streamed-lz4/img-0.lz4")
	write("ckpt[1]/img-0.gz")
	write("other/file")

	link := filepath.Join(root, "link.tar")
	if err := os.Symlink(plain, link); err != nil {
		t.Fatal(err)
	}

	// The kernel would resolve this to the directory above root, not to the dump directory
	hop := filepath.Join(root, "criu", "hop")
	if err := os.Symlink(filepath.Dir(root), hop); err != nil {
		t.Fatal(err)
	}
	if got, err := checkLocalCheckpoint(hop + "/.."); err != nil || got != filepath.Join(root, "criu") {
		t.Fatalf("a path through a link and back is used as %q (%v), not as the directory that was checked", got, err)
	}

	cases := []struct {
		name string
		path string
		code codes.Code
	}{
		{"tarball", tarball, codes.OK},
		{"criu dump dir", filepath.Join(root, "criu"), codes.OK},
		{"streamed dump dir", filepath.Join(root, "streamed"), codes.OK},
		{"compressed streamed dump dir", filepath.Join(root, "streamed-lz4"), codes.OK},
		{"dump dir with glob characters in its name", filepath.Join(root, "ckpt[1]"), codes.OK},
		{"plain file", plain, codes.InvalidArgument},
		{"link named like a tarball", link, codes.InvalidArgument},
		{"unrelated dir", filepath.Join(root, "other"), codes.InvalidArgument},
		{"root", "/", codes.InvalidArgument},
		{"relative", "ckpt.tar", codes.InvalidArgument},
		{"missing", filepath.Join(root, "gone.tar"), codes.NotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := checkLocalCheckpoint(tc.path)
			if got := status.Code(err); got != tc.code {
				t.Fatalf("checkLocalCheckpoint(%q) = %v, want code %v", tc.path, err, tc.code)
			}
		})
	}
}

type readPathStream struct {
	grpc.ServerStream
	data []byte
}

func (s *readPathStream) Context() context.Context { return context.Background() }
func (s *readPathStream) Send(resp *daemon.ReadPathResp) error {
	s.data = append(s.data, resp.Data...)
	return nil
}

func TestReadAndListPathStayInsideCheckpoint(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "secret")
	dump := filepath.Join(root, "dump")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dump, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dump, "inventory.img"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dump, "link")); err != nil {
		t.Fatal(err)
	}
	s := &Server{}

	read := func(path, entry string) (string, error) {
		stream := &readPathStream{}
		err := s.ReadPath(&daemon.ReadPathReq{Path: path, Entry: entry}, stream)
		return string(stream.data), err
	}
	if got, err := read(dump, "inventory.img"); err != nil || got != "image" {
		t.Fatalf("read of a dump file = %q, %v", got, err)
	}
	if got, err := read(dump, "link"); err == nil {
		t.Fatalf("read through a symlink out of the dump returned %q", got)
	}
	if got, err := read(secret, ""); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("read of a non-checkpoint file = %q, %v", got, err)
	}
	if resp, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: root}); err != nil || len(resp.Entries) != 0 {
		t.Fatalf("list of a dir without manifests = %v, %v", resp, err)
	}
	if _, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: secret}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("list of a non-checkpoint file = %v", err)
	}
	if resp, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: dump}); err != nil || len(resp.Entries) != 2 {
		t.Fatalf("list of a dump dir = %v, %v", resp, err)
	}
}

// A node's helper finds the checkpoints of a directory by the manifests in it.
func TestReadAndListManifestsOfDirectory(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "secret")
	written := filepath.Join(root, "dump.tar.manifest.json")
	for _, path := range []string{secret, written} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(root, "link.manifest.json")); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "checkpoints")
	if err := os.Symlink(root, linked); err != nil {
		t.Fatal(err)
	}
	s := &Server{}

	for _, dir := range []string{root, linked} {
		resp, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: dir})
		if err != nil || len(resp.Entries) != 1 || resp.Entries[0].Name != filepath.Base(written) {
			t.Fatalf("list of %s = %v, %v", dir, resp, err)
		}
	}
	if _, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: filepath.Join(root, "none")}); status.Code(err) != codes.NotFound {
		t.Fatalf("list of a missing dir = %v", err)
	}

	stream := &readPathStream{}
	if err := s.ReadPath(&daemon.ReadPathReq{Path: written}, stream); err != nil || string(stream.data) != filepath.Base(written) {
		t.Fatalf("read of a manifest = %q, %v", stream.data, err)
	}
	if err := s.ReadPath(&daemon.ReadPathReq{Path: filepath.Join(root, "link.manifest.json")}, &readPathStream{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("read of a link named like a manifest = %v", err)
	}
}

// Deleting a dump with its manifest kept removes the data and marks the manifest.
func TestDeletePathKeepsManifest(t *testing.T) {
	ctx := context.Background()
	dump := filepath.Join(t.TempDir(), "c1")
	if err := os.MkdirAll(dump, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dump, "inventory.img"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	storage, err := storageForPath(ctx, dump)
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Write(ctx, storage, &daemon.Manifest{Name: "sim", Path: dump, Size: 1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	if _, err := s.DeletePath(ctx, &daemon.DeletePathReq{Path: dump, KeepManifest: true}); err != nil {
		t.Fatal(err)
	}
	// Asked again, it is done; and an empty directory a restore left behind goes with it.
	if err := os.MkdirAll(dump, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeletePath(ctx, &daemon.DeletePathReq{Path: dump, KeepManifest: true}); err != nil {
		t.Fatalf("deleting it again = %v", err)
	}
	if _, err := os.Stat(dump); !os.IsNotExist(err) {
		t.Errorf("the dump is still there: %v", err)
	}
	m, err := manifest.Read(ctx, storage, dump)
	if err != nil || m.GetDeletedAt() == 0 || m.GetName() != "sim" {
		t.Fatalf("manifest %v, %v", m, err)
	}
}

// A checkpoint is deleted with its manifest, also when only that is left of it.
func TestDeletePath(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.tar", "a.tar.manifest.json", "gone.tar.manifest.json", "notes.txt", "notes.txt.manifest.json"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{}
	for _, c := range []struct {
		name string
		code codes.Code
	}{
		{"a.tar", codes.OK}, {"a.tar", codes.NotFound}, {"gone.tar", codes.NotFound}, {"notes.txt", codes.InvalidArgument},
	} {
		if _, err := s.DeletePath(t.Context(), &daemon.DeletePathReq{Path: filepath.Join(root, c.name)}); status.Code(err) != c.code {
			t.Errorf("delete %s: %v, want %s", c.name, err, c.code)
		}
	}
	if left, _ := os.ReadDir(root); len(left) != 2 {
		t.Errorf("left: %v", left)
	}
}
