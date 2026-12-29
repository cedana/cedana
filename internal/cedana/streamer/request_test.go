package streamer

import (
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana-image-streamer/protocolbuffers/go/img_streamer"
	"google.golang.org/protobuf/proto"
)

// The streamer answers each file request once: a file it has not loaded yet is NOT_READY, and
// the client asks again until it is READY.
func TestOpenFdAsksAgainUntilReady(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "serve.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	requests := make(chan string, 4)
	go func() {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		defer c.Close()
		for _, status := range []img_streamer.FileStatus{img_streamer.FileStatus_NOT_READY, img_streamer.FileStatus_NOT_READY, img_streamer.FileStatus_READY} {
			var size [4]byte
			if _, err := io.ReadFull(c, size[:]); err != nil {
				return
			}
			buf := make([]byte, binary.LittleEndian.Uint32(size[:]))
			if _, err := io.ReadFull(c, buf); err != nil {
				return
			}
			req := &img_streamer.ImgStreamerRequestEntry{}
			if err := proto.Unmarshal(buf, req); err != nil {
				return
			}
			requests <- req.GetFilename()
			reply, _ := proto.Marshal(&img_streamer.ImgStreamerReplyEntry{Exists: true, Status: status.Enum()})
			binary.LittleEndian.PutUint32(size[:], uint32(len(reply)))
			c.Write(append(size[:], reply...))
		}
		// The pipe's end comes with the ready reply
		oob := make([]byte, syscall.CmsgSpace(4))
		_, oobn, _, _, err := c.ReadMsgUnix(make([]byte, 1), oob)
		if err == nil {
			if msgs, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil && len(msgs) == 1 {
				if fds, err := syscall.ParseUnixRights(&msgs[0]); err == nil {
					for _, fd := range fds {
						syscall.Close(fd)
					}
					requests <- "fd"
				}
			}
		}
	}()

	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fs := &Fs{mode: READ_ONLY, conn: conn}
	fd, err := fs.openFd("gpu-hostmem-metadata-0")
	if err != nil {
		t.Fatalf("openFd: %v", err)
	}
	syscall.Close(fd)

	for i, want := range []string{"gpu-hostmem-metadata-0", "gpu-hostmem-metadata-0", "gpu-hostmem-metadata-0", "fd"} {
		if got := <-requests; got != want {
			t.Fatalf("message %d = %q, want %q", i, got, want)
		}
	}
}
