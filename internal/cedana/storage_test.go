package cedana

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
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
	if _, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: root}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("list of a non-checkpoint dir = %v", err)
	}
	if resp, err := s.ListPath(context.Background(), &daemon.ListPathReq{Path: dump}); err != nil || len(resp.Entries) != 2 {
		t.Fatalf("list of a dump dir = %v, %v", resp, err)
	}
}
