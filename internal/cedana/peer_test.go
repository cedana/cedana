package cedana

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func from(uid, gid uint32) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: caller{uid: uid, gid: gid}})
}

func TestAccess(t *testing.T) {
	group := uint32(500)
	groupsOf := func(uid uint32) []uint32 {
		if uid == 1001 {
			return []uint32{1001, 500}
		}
		return []uint32{uid}
	}
	rootOnly := &access{groupsOf: groupsOf}
	withGroup := &access{group: &group, groupsOf: groupsOf}

	for _, tc := range []struct {
		name    string
		access  *access
		ctx     context.Context
		allowed bool
		limited bool // to the caller's own user
	}{
		{"root", rootOnly, from(0, 0), true, false},
		{"a user, no group set", rootOnly, from(1001, 1001), false, false},
		{"a user in group 0, no group set", rootOnly, from(1001, 0), false, false},
		{"root, group set", withGroup, from(0, 0), true, false},
		{"primary group", withGroup, from(1002, 500), true, true},
		{"supplementary group", withGroup, from(1001, 1001), true, true},
		{"not in the group", withGroup, from(1002, 1002), false, false},
		{"not on the unix socket", rootOnly, peer.NewContext(context.Background(), &peer.Peer{}), true, false},
	} {
		c, err := tc.access.check(tc.ctx)
		if (err == nil) != tc.allowed || (c != nil) != tc.limited {
			t.Errorf("%s: caller %v, err %v", tc.name, c, err)
		}
		if err != nil && status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: code %v", tc.name, status.Code(err))
		}
	}

	// A member of the group runs and restores as itself, whatever it asks for
	run := &daemon.RunReq{UID: 0, GID: 0, Groups: []uint32{0}}
	restore := &daemon.RestoreReq{UID: 0, GID: 0, Groups: []uint32{0}}
	for _, req := range []any{run, restore} {
		if _, err := withGroup.unary()(from(1001, 1001), req, nil, func(context.Context, any) (any, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if run.UID != 1001 || run.GID != 1001 || len(run.Groups) != 2 || run.Groups[1] != 500 {
		t.Errorf("run as %d:%d %v", run.UID, run.GID, run.Groups)
	}
	if restore.UID != 1001 || restore.GID != 1001 || len(restore.Groups) != 2 {
		t.Errorf("restore as %d:%d %v", restore.UID, restore.GID, restore.Groups)
	}
	// Root's request is left as it is
	asRoot := &daemon.RunReq{UID: 1234}
	if _, err := withGroup.unary()(from(0, 0), asRoot, nil, func(context.Context, any) (any, error) { return nil, nil }); err != nil || asRoot.UID != 1234 {
		t.Errorf("root's request: UID %d, err %v", asRoot.UID, err)
	}
}

// The caller of a connection on the unix socket is this process, as the kernel reports it,
// and a client with plain insecure credentials still connects.
func TestPeerCredentials(t *testing.T) {
	address := filepath.Join(t.TempDir(), "test.sock")
	listener, err := net.Listen("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	var seen *caller
	server := grpc.NewServer(grpc.Creds(peerCredentials{}), grpc.UnaryInterceptor(
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if p, ok := peer.FromContext(ctx); ok {
				if c, ok := p.AuthInfo.(caller); ok {
					seen = &c
				}
			}
			return handler(ctx, req)
		}))
	grpc_health_v1.RegisterHealthServer(server, health.NewServer())
	go server.Serve(listener)
	defer server.Stop()

	conn, err := grpc.NewClient("unix://"+address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.uid != uint32(os.Getuid()) || seen.gid != uint32(os.Getgid()) {
		t.Fatalf("caller %v, want %d:%d", seen, os.Getuid(), os.Getgid())
	}
}

func TestSocketMode(t *testing.T) {
	address := filepath.Join(t.TempDir(), "test.sock")
	listener, err := listenUnix(address, 0)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(address)
	listener.Close()
	if info.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %o, want 600", info.Mode().Perm())
	}

	// A group this process may give the socket to: any as root, else its own
	gid := os.Getgid()
	if os.Getuid() == 0 {
		gid = 12345
	}
	if listener, err = listenUnix(address, gid); err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	info, _ = os.Stat(address)
	if info.Mode().Perm() != 0o660 || int(info.Sys().(*syscall.Stat_t).Gid) != gid {
		t.Errorf("socket mode with a group %o, group %d", info.Mode().Perm(), info.Sys().(*syscall.Stat_t).Gid)
	}
}
