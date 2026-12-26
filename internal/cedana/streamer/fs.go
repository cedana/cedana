package streamer

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana-image-streamer/protocolbuffers/go/img_streamer"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

type Mode int

// Image streamer can only be in one of these modes, never both
const (
	READ_ONLY Mode = iota
	WRITE_ONLY
)

const (
	CAPTURE_SOCK       = "streamer-capture.sock"
	SERVE_SOCK         = "streamer-serve.sock"
	INIT_PROGRESS_MSG  = "socket-init"
	STOP_LISTENER_MSG  = "stop-listener"
	SERVICE            = "cedana-streamer"
	ERROR_MSG_PREFIX   = "cedana-image-streamer Error:"
	IMG_FILE_FORMATTER = "img-%d"
	CONNECTION_TIMEOUT = 5 * time.Minute
	PIPE_SIZE          = 4 * utils.MEBIBYTE
	RETRY_INTERVAL     = 25 * time.Millisecond
)

var IMG_FILE_PATTERN = regexp.MustCompile(`^img-\d+`)

// Implementation of the afero.Fs filesystem interface that uses streaming as the backend
// using the streamer plugin.
type Fs struct {
	mode      Mode
	conn      *net.UnixConn
	dir       string
	globCache map[string][]string // Cache glob results since streamer state is consumed
	globMutex sync.Mutex
	written   atomic.Int64 // bytes of the dump, before compression; final once waited for
}

// The capture socket name must fit in sockaddr_un, including the terminating NUL.
// For long paths, use the same open directory as CRIU through its short procfs name.
// Both adapters hold dir open until the streamer exits. Shard paths stay unchanged.
func socketDir(dir *os.File) string {
	if len(filepath.Join(dir.Name(), CAPTURE_SOCK)) < len(unix.RawSockaddrUnix{}.Path) {
		return dir.Name()
	}
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), dir.Fd())
}

// The compression of each image, one a stream, is that of its path's extension.
// Returns a wait function that *must* be called to tell the streamer to shutdown,
// and wait for it to finish streaming and exit gracefully. The wait function returns
// any IO errors that occurred during the streaming process.
func NewStreamingFs(
	ctx context.Context,
	streamerBinary string,
	imagesDir string,
	storage cedana_io.Storage,
	paths []string,
	mode Mode,
) (fs *Fs, wait func() error, err error) {
	_, end := profiling.StartTimingCategory(ctx, "streamer", NewStreamingFs, "startup")
	defer end()

	start := time.Now()
	streams := int32(len(paths))
	if streams < 2 {
		return nil, nil, fmt.Errorf("invalid number of streams: %d", streams)
	}

	fs = &Fs{mode: mode, dir: imagesDir, globCache: make(map[string][]string)}
	written := &fs.written // fs is nil in the goroutines below once this has failed

	log := log.Ctx(ctx).With().Str("plugin", "streamer").Str("path", filepath.Dir(paths[0])).Int32("streams", streams).Str("mode", mode.String()).Logger()

	// Create pipes for reading and writing data to/from the streamer to dir
	var readFds, writeFds []*os.File
	var shardFds []string
	for i := range streams {
		r, w, err := os.Pipe()
		unix.FcntlInt(r.Fd(), unix.F_SETPIPE_SZ, PIPE_SIZE) // ignore if fails
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create pipe: %w", err)
		}
		readFds = append(readFds, r)
		writeFds = append(writeFds, w)
		shardFds = append(shardFds, fmt.Sprintf("%d", 3+i))
	}

	// Start IO on the pipes from the dir
	wg := &sync.WaitGroup{}
	io := &sync.WaitGroup{}
	io.Add(int(streams))
	ioErr := make(chan error, 2*streams) // a stream's failure, and its file's: read only once all have ended
	for i := range streams {
		compression, err := cedana_io.CompressionFromExt(paths[i])
		if err != nil {
			return nil, nil, err
		}
		switch mode {
		case READ_ONLY:
			defer readFds[i].Close()
			file, err := storage.Open(ctx, paths[i])
			if err != nil {
				return nil, nil, err
			}
			go func() {
				defer io.Done()
				defer func() {
					ioErr <- file.Close()
				}()

				file = profiling.IOParallelCategory(
					ctx,
					file,
					"storage",
					cedana_io.ReadFrom,
					fmt.Sprintf("shard-%d", i),
					compression,
				)
				_, err := cedana_io.ReadFrom(file, writeFds[i], compression)
				writeFds[i].Close()
				if err != nil {
					ioErr <- err
				}
			}()
		case WRITE_ONLY:
			defer writeFds[i].Close()
			file, err := storage.Create(ctx, paths[i])
			if err != nil {
				return nil, nil, err
			}
			go func() {
				defer io.Done()
				defer func() {
					ioErr <- file.Close()
				}()

				file = profiling.IOParallelCategory(
					ctx,
					file,
					"storage",
					cedana_io.WriteTo,
					fmt.Sprintf("shard-%d", i),
					compression,
				)
				n, err := cedana_io.WriteTo(readFds[i], file, compression)
				written.Add(n)
				readFds[i].Close()
				if err != nil {
					ioErr <- err
				}
			}()
		}
	}

	args := []string{"--images-dir", imagesDir}
	var extraFiles []*os.File
	var lastMsg string
	memoryLimit := strconv.FormatUint(config.Global.Checkpoint.StreamMemoryLimit, 10)

	switch mode {
	case READ_ONLY:
		log.Debug().Str("streamer memory limit", memoryLimit)
		args = append(args, "--memory-limit", memoryLimit, "--shard-fds", strings.Join(shardFds, ","), "serve")
		extraFiles = readFds
	case WRITE_ONLY:
		args = append(args, "--shard-fds", strings.Join(shardFds, ","), "capture")
		extraFiles = writeFds
	default:
		return nil, nil, fmt.Errorf("invalid mode: %d", mode)
	}

	cmd := exec.CommandContext(ctx, streamerBinary, args...)
	cmd.ExtraFiles = extraFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGTERM,
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // AVOID SIGKILL
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get stderr pipe: %w", err)
	}

	ready := make(chan bool, 1)
	exited := make(chan bool, 1)

	// Mark ready when we read init progress message on stderr
	wg.Go(func() {
		streamerLog := logging.Unfiltered(log.With().Str(logging.SERVICE_FIELD, SERVICE).Logger())
		scanner := bufio.NewScanner(stderrPipe)
		for {
			if !scanner.Scan() || ctx.Err() != nil {
				break
			}
			lastMsg = scanner.Text()
			if lastMsg == INIT_PROGRESS_MSG {
				select {
				case ready <- true:
				default:
				}
			}
			// The streamer has no log levels, it only marks the error it exits with. The rest
			// are details to us, so trace.
			level := zerolog.TraceLevel
			if strings.HasPrefix(lastMsg, ERROR_MSG_PREFIX) {
				level = zerolog.ErrorLevel
			}
			streamerLog.WithLevel(level).Msg(lastMsg)
		}
	})

	err = cmd.Start()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to start streamer: %w", err)
	}

	// Clean up on exit
	wg.Go(func() {
		defer close(exited)

		err := cmd.Wait()
		if err != nil {
			log.Trace().Err(err).Msg("streamer Wait()")
		}
		log.Debug().Int("code", cmd.ProcessState.ExitCode()).Msg("streamer exited")

		// FIXME: Remove socket files. Should be cleaned up by the streamer itself
		matches, err := filepath.Glob(filepath.Join(imagesDir, "*.sock"))
		if err == nil {
			for _, match := range matches {
				os.Remove(match)
			}
		}
	})

	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-time.After(CONNECTION_TIMEOUT):
		return nil, nil, fmt.Errorf("timed out waiting for streamer to start: %s", lastMsg)
	case <-ready:
	case <-exited:
	}

	// Connect to the streamer
	var conn net.Conn
	switch mode {
	case READ_ONLY:
		conn, err = net.Dial("unix", filepath.Join(imagesDir, SERVE_SOCK))
	case WRITE_ONLY:
		conn, err = net.Dial("unix", filepath.Join(imagesDir, CAPTURE_SOCK))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect to streamer: %w: %s", err, lastMsg)
	}
	fs.conn = conn.(*net.UnixConn)
	log.Debug().Msg("streamer connected")

	wait = func() error {
		// Stop the listener, and wait for all IO to finish
		// NOTE: The order of below operations is important.
		fs.stopListener()
		fs.conn.Close()
		io.Wait()
		close(ioErr)
		cmd.Process.Signal(syscall.SIGTERM)
		wg.Wait()
		var err error
		for e := range ioErr {
			err = errors.Join(err, e)
		}
		step := "storage read"
		if mode == WRITE_ONLY {
			step = "storage write"
		}
		profiling.AddStep(ctx, step, start, cedana_io.Moved(storage), err)
		return err
	}

	return fs, wait, nil
}

func (fs *Fs) Create(name string) (afero.File, error) {
	if fs.mode != WRITE_ONLY {
		return nil, fmt.Errorf("create failed: streaming filesystem not open for writing")
	}
	fd, err := fs.openFd(name)
	if err != nil {
		return nil, err
	}
	return &File{name: name, mode: fs.mode, pipe: fd, fs: fs}, nil
}

func (fs *Fs) Open(name string) (afero.File, error) {
	// Special case: opening root directory for listing
	if (name == "." || name == "/" || name == "") && fs.mode == READ_ONLY {
		// Return a virtual directory file that supports Readdirnames
		return &File{name: name, mode: fs.mode, pipe: -1, fs: fs}, nil
	}

	fd, err := fs.openFd(name)
	if err != nil {
		return nil, err
	}
	return &File{name: name, mode: fs.mode, pipe: fd, fs: fs}, nil
}

func (fs *Fs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	return nil, fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Remove(name string) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) RemoveAll(path string) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Rename(oldname, newname string) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Mkdir(name string, perm os.FileMode) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) MkdirAll(path string, perm os.FileMode) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Stat(name string) (os.FileInfo, error) {
	if (name == "." || name == "/" || name == "") && fs.mode == READ_ONLY {
		return &dirInfo{name: name}, nil
	}
	return nil, fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Chown(name string, uid, gid int) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Chmod(name string, mode os.FileMode) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Chtimes(name string, atime, mtime time.Time) error {
	return fmt.Errorf("not implemented for streaming")
}

func (fs *Fs) Name() string {
	return fs.dir
}

func (fs *Fs) glob(pattern string) ([]string, error) {
	if fs.mode != READ_ONLY {
		return nil, fmt.Errorf("glob failed: streaming filesystem not open for reading")
	}

	// Check cache first
	fs.globMutex.Lock()
	if cached, ok := fs.globCache[pattern]; ok {
		fs.globMutex.Unlock()
		return cached, nil
	}
	fs.globMutex.Unlock()

	req := &img_streamer.ImgStreamerRequestEntry{Filename: pattern}
	data, err := proto.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal glob request: %w", err)
	}

	size := len(data)
	var sizeBuf [4]byte
	binary.LittleEndian.PutUint32(sizeBuf[:], uint32(size))
	_, err = fs.conn.Write(sizeBuf[:])
	if err != nil {
		return nil, fmt.Errorf("failed to write size to glob request: %w", err)
	}
	_, err = fs.conn.Write(data)
	if err != nil {
		return nil, fmt.Errorf("failed to write data to glob request: %w", err)
	}

	resp := &img_streamer.ImgStreamerListReplyEntry{}
	var respSizeBuf [4]byte
	_, err = fs.conn.Read(respSizeBuf[:])
	if err != nil {
		return nil, fmt.Errorf("failed to read size from glob response: %w", err)
	}
	respSize := binary.LittleEndian.Uint32(respSizeBuf[:])
	respData := make([]byte, respSize)
	n, err := io.ReadFull(fs.conn, respData)
	if err != nil {
		return nil, fmt.Errorf("failed to read data from glob response: %w", err)
	}
	if n != int(respSize) {
		return nil, fmt.Errorf("failed to read data from glob response: expected %d bytes, got %d", respSize, n)
	}
	err = proto.Unmarshal(respData, resp)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal glob response: %w", err)
	}

	// cache the result
	fs.globMutex.Lock()
	fs.globCache[pattern] = resp.Filenames
	fs.globMutex.Unlock()

	return resp.Filenames, nil
}

////////////////////
// Helper Methods //
////////////////////

func (m Mode) String() string {
	switch m {
	case READ_ONLY:
		return "read-only"
	case WRITE_ONLY:
		return "write-only"
	default:
		return "unknown"
	}
}

// readFileReply reads the streamer's answer to a file request: whether the file is ready to read.
// Not ready, the request must be sent again (the streamer answers each request once).
func (fs *Fs) readFileReply(name string) (ready bool, err error) {
	resp := &img_streamer.ImgStreamerReplyEntry{}
	var sizeBuf [4]byte
	_, err = fs.conn.Read(sizeBuf[:])
	if err != nil {
		return false, fmt.Errorf("failed to read size from file response: %w", err)
	}
	size := binary.LittleEndian.Uint32(sizeBuf[:])
	data := make([]byte, size)
	n, err := fs.conn.Read(data)
	if err != nil {
		return false, fmt.Errorf("failed to read data from file response: %w", err)
	}
	if n != int(size) {
		return false, fmt.Errorf("failed to read data from file response: expected %d bytes, got %d", size, n)
	}
	err = proto.Unmarshal(data, resp)
	if err != nil {
		return false, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	if !resp.HasStatus() {
		if !resp.Exists {
			return false, fmt.Errorf("%w: %s", os.ErrNotExist, name)
		}
		return true, nil
	}
	switch resp.GetStatus() {
	case img_streamer.FileStatus_DOES_NOT_EXIST:
		return false, fmt.Errorf("%w: %s", os.ErrNotExist, name)
	case img_streamer.FileStatus_NOT_READY:
		return false, nil
	case img_streamer.FileStatus_READY:
		return true, nil
	default:
		return false, fmt.Errorf("recieved invalid file status from streamer")
	}
}

// Opens a pair of file descriptors for reading and writing through the streamer
func (fs *Fs) openFd(name string) (int, error) {
	fds := make([]int, 2)
	err := syscall.Pipe(fds)
	if err != nil {
		return 0, err
	}
	rFd, wFd := fds[0], fds[1]

	var streamerFd, ourFd int

	switch fs.mode {
	case READ_ONLY:
		streamerFd = wFd // streamer should be able to write to this fd
		ourFd = rFd      // we should be able to read from this fd
	case WRITE_ONLY:
		streamerFd = rFd // streamer should be able to read from this fd
		ourFd = wFd      // we should be able to write to this fd
	default:
		return 0, fmt.Errorf("invalid mode: %d", fs.mode)
	}
	defer syscall.Close(streamerFd) // close it after sending it to streamer
	defer func() {
		if err != nil {
			syscall.Close(ourFd)
		}
	}()

	// Send file request to streamer; read-only, until the streamer has the file
	req := &img_streamer.ImgStreamerRequestEntry{Filename: name}
	data, err := proto.Marshal(req)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal request: %w", err)
	}
	size := len(data)
	var sizeBuf [4]byte
	binary.LittleEndian.PutUint32(sizeBuf[:], uint32(size))
	for {
		_, err = fs.conn.Write(sizeBuf[:])
		if err != nil {
			return 0, fmt.Errorf("failed to write size to file request: %w", err)
		}
		_, err = fs.conn.Write(data)
		if err != nil {
			return 0, fmt.Errorf("failed to write data to file request: %w", err)
		}
		if fs.mode != READ_ONLY {
			break
		}
		var ready bool
		ready, err = fs.readFileReply(name)
		if err != nil {
			return 0, err
		}
		if ready {
			break
		}
		time.Sleep(RETRY_INTERVAL)
	}

	sock, err := fs.conn.File()
	if err != nil {
		return 0, fmt.Errorf("failed to get file from connection: %w", err)
	}
	defer sock.Close()
	rights := syscall.UnixRights(streamerFd)
	err = syscall.Sendmsg(int(sock.Fd()), nil, rights, nil, 0)
	if err != nil {
		return 0, fmt.Errorf("failed to send streamer fd: %w", err)
	}

	return ourFd, nil
}

// Tells the streamer to stop listening for new connections
func (fs *Fs) stopListener() error {
	// Send file request to streamer
	req := &img_streamer.ImgStreamerRequestEntry{Filename: STOP_LISTENER_MSG}
	data, err := proto.Marshal(req)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}
	size := len(data)
	buf := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(buf, uint32(size))
	copy(buf[4:], data)
	_, err = fs.conn.Write(buf)
	if err != nil {
		return fmt.Errorf("failed to write data to file request: %w", err)
	}

	return nil
}

// imgNames are the images a dump of that many streams is stored in.
func imgNames(streams int32, compression string) ([]string, error) {
	ext, err := cedana_io.ExtForCompression(compression)
	if err != nil {
		return nil, err
	}
	names := make([]string, streams)
	for i := range streams {
		names[i] = fmt.Sprintf(IMG_FILE_FORMATTER, i) + ext
	}
	return names, nil
}

// imgPaths are the paths of the images in dir. filepath.Join would remove a slash of a remote one.
func imgPaths(dir string, names []string) []string {
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = dir + "/" + name
	}
	return paths
}

// StreamedImages are the images of the dump at path if it was streamed, and none otherwise. The
// manifest names them; storage is listed only for a dump whose manifest does not, as whoever
// restores a dump may not be let list its storage.
func StreamedImages(ctx context.Context, storage cedana_io.Storage, path string, m *daemon.Manifest) (names []string, err error) {
	if streams := m.GetLabels()[manifest.LabelStreams]; streams != "" {
		names = strings.Split(streams, ",")
	} else if _, tarball := cedana_io.TarCompressionFromPath(path); tarball {
		return nil, nil
	} else {
		isDir, err := storage.IsDir(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("failed to check if path is a directory: %w", err)
		}
		if !isDir {
			return nil, nil
		}
		names, err = storage.ReadDir(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("failed to read dir: %w", err)
		}
	}
	images := make([]string, 0, len(names))
	for _, name := range names {
		if name = filepath.Base(name); IMG_FILE_PATTERN.MatchString(name) {
			images = append(images, name)
		}
	}
	return images, nil
}
