package cedana

// Who is calling the daemon. Every RPC acts as root, so a caller on the unix socket is
// identified by the kernel (SO_PEERCRED) and must be root, or in the socket's group.

import (
	"context"
	"fmt"
	"net"
	"os/user"
	"slices"
	"strconv"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// caller is the process at the other end of a unix socket connection, as the kernel
// reported it when the connection was made
type caller struct {
	credentials.CommonAuthInfo
	uid, gid uint32
}

func (caller) AuthType() string { return "peercred" }

// peerCredentials records the caller of each connection. Nothing is exchanged on the wire,
// so clients connect as before (insecure credentials).
type peerCredentials struct{}

func (peerCredentials) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return conn, nil, nil // a vsock connection (from a VM's host) has no caller to identify
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, nil, err
	}
	if credErr != nil {
		return nil, nil, fmt.Errorf("failed to identify the caller: %w", credErr)
	}
	return conn, caller{uid: cred.Uid, gid: cred.Gid}, nil
}

func (peerCredentials) ClientHandshake(_ context.Context, _ string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return conn, nil, nil
}

func (peerCredentials) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "peercred"}
}
func (c peerCredentials) Clone() credentials.TransportCredentials { return c }
func (peerCredentials) OverrideServerName(string) error           { return nil }

// access decides who may call the daemon on its unix socket: root, and the members of
// group (a GID) if there is one.
type access struct {
	group *uint32
	// groupsOf returns the supplementary groups of a user
	groupsOf func(uid uint32) []uint32
}

// newAccess takes the name or GID of the group that may use the socket besides root ("" for
// none), and returns the GID to give the socket.
func newAccess(group string) (*access, int, error) {
	a := &access{groupsOf: supplementaryGroups}
	if group == "" {
		return a, 0, nil
	}
	gid, err := strconv.ParseUint(group, 10, 32)
	if err != nil {
		found, lookupErr := user.LookupGroup(group)
		if lookupErr != nil {
			return nil, 0, fmt.Errorf("socket group: %w", lookupErr)
		}
		if gid, err = strconv.ParseUint(found.Gid, 10, 32); err != nil {
			return nil, 0, fmt.Errorf("socket group %s: %w", group, err)
		}
	}
	id := uint32(gid)
	a.group = &id
	return a, int(gid), nil
}

func supplementaryGroups(uid uint32) (groups []uint32) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return nil
	}
	ids, _ := u.GroupIds()
	for _, id := range ids {
		if gid, err := strconv.ParseUint(id, 10, 32); err == nil {
			groups = append(groups, uint32(gid))
		}
	}
	return groups
}

// check returns the caller when it is one whose requests must be limited to its own user:
// a member of the socket's group. For root, and for a connection that is not on the unix
// socket, it returns nil. Anyone else is refused.
func (a *access) check(ctx context.Context) (*caller, error) {
	p, _ := peer.FromContext(ctx)
	if p == nil {
		return nil, nil
	}
	c, ok := p.AuthInfo.(caller)
	if !ok || c.uid == 0 {
		return nil, nil
	}
	if a.group != nil && (c.gid == *a.group || slices.Contains(a.groupsOf(c.uid), *a.group)) {
		return &c, nil
	}
	return nil, status.Errorf(codes.PermissionDenied, "user %d may not use the cedana daemon", c.uid)
}

// asCaller makes a request from a caller who is not root act as that caller: the user and
// groups a process is run or restored as are the caller's own, whatever the request says.
func (a *access) asCaller(c *caller, req any) {
	groups := a.groupsOf(c.uid)
	switch r := req.(type) {
	case *daemon.RunReq:
		r.UID, r.GID, r.Groups = c.uid, c.gid, groups
	case *daemon.RestoreReq:
		r.UID, r.GID, r.Groups = c.uid, c.gid, groups
	}
}

func (a *access) unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		c, err := a.check(ctx)
		if err != nil {
			return nil, err
		}
		if c != nil {
			a.asCaller(c, req)
		}
		return handler(ctx, req)
	}
}

func (a *access) stream() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if _, err := a.check(stream.Context()); err != nil {
			return err
		}
		return handler(srv, stream)
	}
}
