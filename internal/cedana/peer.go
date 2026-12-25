package cedana

// Who is calling the daemon, as the kernel says it.

import (
	"context"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// peerCredentials finds out who is at the other end of each connection to the daemon's Unix socket.
// Nothing is exchanged for it, so clients connect without credentials.
type peerCredentials struct {
	credentials.TransportCredentials
}

// peerUser is the user at the other end
type peerUser struct {
	credentials.CommonAuthInfo
	syscall.Credential
}

func (peerUser) AuthType() string { return "unix" }

func (peerCredentials) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return conn, nil, nil // vsock: the host of the virtual machine
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	user := peerUser{}
	var failed error
	err = raw.Control(func(fd uintptr) {
		var cred *unix.Ucred
		if cred, failed = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); failed != nil {
			return
		}
		user.Uid, user.Gid = cred.Uid, cred.Gid
		user.Groups, failed = peerGroups(int(fd))
	})
	if err == nil {
		err = failed
	}
	if err != nil {
		return nil, nil, err
	}
	return conn, user, nil
}

func (peerCredentials) Info() credentials.ProtocolInfo { return credentials.ProtocolInfo{} }

func (c peerCredentials) Clone() credentials.TransportCredentials { return c }

// callerOf is the user who isn't root at the other end, nil if it is root
func callerOf(ctx context.Context) *syscall.Credential {
	if p, ok := peer.FromContext(ctx); ok {
		if user, ok := p.AuthInfo.(peerUser); ok && user.Uid != 0 {
			return &user.Credential
		}
	}
	return nil
}

// peerGroups are the supplementary groups of who is at the other end of the socket
func peerGroups(fd int) ([]uint32, error) {
	groups := make([]uint32, 64)
	for {
		size := uint32(len(groups) * 4)
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.SOL_SOCKET, unix.SO_PEERGROUPS,
			uintptr(unsafe.Pointer(&groups[0])), uintptr(unsafe.Pointer(&size)), 0)
		switch errno {
		case 0:
			return groups[:size/4], nil
		case unix.ERANGE:
			groups = make([]uint32, size/4)
		default:
			return nil, errno
		}
	}
}
