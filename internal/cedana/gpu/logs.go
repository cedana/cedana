package gpu

// Tails the log files written by the GPU controller, its workers and the interceptor/tracer
// in the workload, or reads the controller's stderr, and logs every line through the daemon's
// logger, so they reach the same writers (the spoke's telemetry) with the same context as the daemon's
// own logs.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

const (
	LOG_TAIL_INTERVAL  = 500 * time.Millisecond
	GPU_SERVICE        = "cedana-gpu"
	MAX_LOG_LINE_SIZE  = 64 * 1024 // Longer lines are cut
	MAX_LOG_FILES      = 64        // Tailed at once per controller
	LOG_DIR_BATCH_SIZE = 256       // Directory entries read at a time

	// What of a controller's logs is shipped at most: of each operation, and of each hour outside
	// of one. A debug build writes gigabytes, and the spoke keeps the logs of the whole cluster in
	// a few. Past it only warnings and errors are, up to as much again. The files have it all.
	MAX_OPERATION_LOG_SIZE = 8 * utils.MEBIBYTE
	MAX_HOURLY_LOG_SIZE    = 1 * utils.MEBIBYTE
	MAX_LOG_TAIL_SIZE      = 512 * utils.KIBIBYTE // Of a file each LOG_TAIL_INTERVAL: the rest waits there
)

// Matches the time, then the rest, of the spdlog pattern "[%Y-%m-%d %H:%M:%S.%f] [pid %P: tid %t] [%s:%!:%#] [%l] %v" of log files
var logLineRegex = regexp.MustCompile(`^\[([^\]]+)\] \[pid (\d+): tid (\d+)\] \[(.*?)\] \[(trace|debug|info|warning|error|critical)\] (.*)$`)

// Matches the spdlog pattern "[%l] %v" the controller uses when logging to stderr
var stderrLineRegex = regexp.MustCompile(`^\[(trace|debug|info|warning|error|critical)\] (.*)$`)

var spdlogLevels = map[string]zerolog.Level{
	"trace":    zerolog.TraceLevel,
	"debug":    zerolog.DebugLevel,
	"info":     zerolog.InfoLevel,
	"warning":  zerolog.WarnLevel,
	"error":    zerolog.ErrorLevel,
	"critical": zerolog.FatalLevel, // WithLevel does not exit
}

// Logs GPU log lines with their own level, continuation lines with the level of the line before
type lineLogger struct {
	logger    zerolog.Logger
	level     zerolog.Level // Of the last line, for continuation lines
	at        time.Time     // Likewise; zero for a line without a time
	operation *operation    // The last the controller worked for, nil for none
	budget    *logBudget    // Shared by the controller's files; nil for no limit
}

// logBudget is what may still be shipped of a controller's logs, see MAX_OPERATION_LOG_SIZE
type logBudget struct {
	dir   string // Where the logs are
	of    string // The operation, or "" outside of one
	since time.Time
	left  int
	said  bool
}

// allows takes a line of the operation from the budget. exhausted is true once, when the first line
// is left out.
func (b *logBudget) allows(operation string, level zerolog.Level, size int) (ok, exhausted bool) {
	if operation != b.of || b.since.IsZero() || (operation == "" && time.Since(b.since) > time.Hour) {
		*b = logBudget{dir: b.dir, of: operation, since: time.Now(), left: MAX_HOURLY_LOG_SIZE}
		if operation != "" {
			b.left = MAX_OPERATION_LOG_SIZE
		}
	}
	limit := 0
	if level >= zerolog.WarnLevel { // As much again
		limit = -MAX_HOURLY_LOG_SIZE
		if operation != "" {
			limit = -MAX_OPERATION_LOG_SIZE
		}
	}
	if b.left > limit {
		b.left -= size
		return true, false
	}
	exhausted, b.said = !b.said, true
	return false, exhausted
}

// An operation (a dump or restore the spoke asked for) a controller worked for. Whatever runs it (the
// daemon, or a restore without it) keeps it in a file, by which the daemon, which ships the logs,
// gives the lines of that time the operation's id.
type operation struct {
	ID    string    `json:"id"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end,omitzero"` // Zero while it goes on
}

// Root's alone, unlike the log directory: a workload must not pass its lines off as an operation's
var operationDir = "/run/cedana/gpu"

func operationFile(id string) string {
	return filepath.Join(operationDir, id+".json")
}

func readOperation(id string) *operation {
	data, err := os.ReadFile(operationFile(id))
	if err != nil {
		return nil
	}
	op := &operation{}
	if json.Unmarshal(data, op) != nil {
		return nil
	}
	return op
}

func (op *operation) write(id string) {
	data, _ := json.Marshal(op)
	err := os.MkdirAll(filepath.Dir(operationDir), 0o755) // others' sockets are in it
	if err == nil {
		err = os.MkdirAll(operationDir, 0o700)
	}
	if err == nil {
		err = os.WriteFile(operationFile(id), data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Str("ID", id).Msg("the GPU controller's logs will not name their operation")
	}
}

func beginOperation(ctx context.Context, id string, start time.Time) {
	if op := metrics.Operation(ctx); op != "" {
		(&operation{ID: op, Start: start}).write(id)
	}
}

func endOperation(id string) {
	if op := readOperation(id); op != nil {
		op.End = time.Now()
		op.write(id)
	}
}

// Whether the operation was going on at the time
func (op *operation) at(t time.Time) bool {
	return op != nil && !t.Before(op.Start) && (op.End.IsZero() || !t.After(op.End))
}

// Puts lines together from the chunks they come in, and logs them. Lines longer than
// MAX_LOG_LINE_SIZE are cut, so that a line without an end can't use up our memory.
type lineSplitter struct {
	lineLogger
	rest     []byte // Incomplete last line
	dropping bool   // Dropping the rest of a line that was too long
}

type logFile struct {
	lineSplitter
	file   *os.File
	reader *bufio.Reader
}

// Logs the controller's stderr written to it line by line
type logWriter struct {
	lineSplitter
}

// Returns the logger for GPU logs, which go out as their own service whatever the daemon's level
func gpuLogger(id string) zerolog.Logger {
	return logging.Unfiltered(log.With().
		Str(logging.SERVICE_FIELD, GPU_SERVICE).
		Str("plugin", "gpu").
		Str("ID", id).
		Ctx(logging.WithCaller(context.Background())).
		Logger())
}

func newLogWriter(id string) *logWriter {
	return &logWriter{lineSplitter{lineLogger: lineLogger{logger: gpuLogger(id), level: zerolog.InfoLevel}}}
}

func (w *logWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.feed(p, false)
			return n, nil
		}
		w.feed(p[:i], true)
		p = p[i+1:]
	}
}

// Takes the next chunk of a line, without the newline if it ends the line
func (s *lineSplitter) feed(chunk []byte, ends bool) {
	switch {
	case s.dropping:
	case len(s.rest)+len(chunk) > MAX_LOG_LINE_SIZE:
		s.rest = append(s.rest, chunk[:MAX_LOG_LINE_SIZE-len(s.rest)]...)
		s.log(string(s.rest) + " (truncated)")
		s.rest = s.rest[:0]
		s.dropping = true
	case ends:
		s.log(string(append(s.rest, chunk...)))
		s.rest = s.rest[:0]
	default:
		s.rest = append(s.rest, chunk...)
	}
	if ends {
		s.dropping = false
	}
}

// Tails all log files in dir until done is closed, then drains them one last time.
// With resume, files already in dir are read from their end, as an earlier daemon logged them.
func tailLogs(dir string, id string, done <-chan int, resume bool) {
	logger := gpuLogger(id)
	budget := &logBudget{dir: dir}
	files := map[string]*logFile{}
	var dirFile *os.File
	warned := false

	defer func() {
		for _, f := range files {
			f.file.Close()
		}
		if dirFile != nil {
			dirFile.Close()
		}
	}()

	for {
		finished := false
		select {
		case <-done:
			finished = true
		case <-time.After(LOG_TAIL_INTERVAL):
		}

		if dirFile == nil {
			dirFile, _ = openLogDir(dir)
		}
		if dirFile != nil {
			operation := readOperation(id)
			dirFile.Seek(0, io.SeekStart)
			present := make(map[string]bool, len(files)) // Of the files we tail
			for {
				names, err := dirFile.Readdirnames(LOG_DIR_BATCH_SIZE) // The workload may fill the directory
				for _, name := range names {
					if filepath.Ext(name) != ".log" {
						continue
					}
					f, ok := files[name]
					if !ok {
						if len(files) >= MAX_LOG_FILES {
							if !warned {
								log.Warn().Str("ID", id).Int("max", MAX_LOG_FILES).Msg("too many GPU log files, not tailing the rest")
								warned = true
							}
							continue
						}
						file, err := openLogFile(dirFile, name)
						if err != nil {
							continue
						}
						if resume {
							file.Seek(0, io.SeekEnd)
						}
						f = &logFile{
							lineSplitter: lineSplitter{lineLogger: lineLogger{
								logger: logger.With().Str("component", logComponent(name)).Logger(),
								level:  zerolog.InfoLevel,
								budget: budget,
							}},
							file:   file,
							reader: bufio.NewReader(file),
						}
						files[name] = f
					}
					present[name] = true
					f.operation = operation
					f.tail(finished)
				}
				if err != nil {
					break
				}
			}
			for name, f := range files {
				if !present[name] { // Removed, so done once read to the end
					f.tail(true)
					f.file.Close()
					delete(files, name)
				}
			}
			resume = false // Files that show up later are new
		}

		if finished {
			return
		}
	}
}

// The workload owns its log directory, so we don't follow a link put in its place
func openLogDir(dir string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir), nil
}

// Opens a log file in the workload's log directory, if it is a regular file and not a link
// to e.g. a file only we can read
func openLogFile(dir *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%s is not a regular file", file.Name())
	}
	return file, nil
}

// Logs the complete lines written since the last call: all of them, or MAX_LOG_TAIL_SIZE at most
func (f *logFile) tail(all bool) {
	for read := 0; all || read < MAX_LOG_TAIL_SIZE; {
		chunk, err := f.reader.ReadSlice('\n')
		read += len(chunk)
		switch err {
		case nil:
			f.feed(chunk[:len(chunk)-1], true)
		case bufio.ErrBufferFull:
			f.feed(chunk, false)
		default: // Wait for the rest of the line to be written
			f.feed(chunk, false)
			return
		}
	}
}

func (l *lineLogger) log(line string) {
	msg := line // A continuation of a multi-line message, unless it matches below
	var pid, tid, caller string
	if matches := logLineRegex.FindStringSubmatch(line); matches != nil {
		l.level = spdlogLevels[matches[5]]
		l.at = lineTime(matches[1], time.Now())
		pid, tid, caller, msg = matches[2], matches[3], matches[4], matches[6]
	} else if matches := stderrLineRegex.FindStringSubmatch(line); matches != nil {
		l.level = spdlogLevels[matches[1]]
		msg = matches[2]
	}

	level := min(l.level, zerolog.DebugLevel) // Info is a detail to us
	if l.level >= zerolog.WarnLevel {
		level = l.level
	}

	operation := ""
	if !l.at.IsZero() && l.operation.at(l.at) {
		operation = l.operation.ID
	}
	stamped := func(event *zerolog.Event) *zerolog.Event {
		if !l.at.IsZero() {
			event = event.Str(logging.TIME_FIELD, l.at.Format(time.RFC3339Nano))
		}
		if operation != "" {
			event = event.Str(metrics.OPERATION_ATTRIBUTE, operation)
		}
		return event
	}
	if l.budget != nil {
		ok, exhausted := l.budget.allows(operation, level, len(line))
		if exhausted {
			stamped(l.logger.Warn()).Str("dir", l.budget.dir).Msgf("too many GPU logs: the rest is only on the node, in %s", l.budget.dir)
		}
		if !ok {
			return
		}
	}

	event := stamped(l.logger.WithLevel(level))
	if pid != "" {
		event = event.Str("PID", pid).Str("TID", tid).Str(zerolog.CallerFieldName, caller)
	}
	event.Msg(msg)
}

// When a line was written, by its own time. That is in the time zone of the process that wrote it,
// which in a container may not be ours: a line is read soon after it is written, so what is off by
// whole quarters of an hour is the zone. Zero if it has no time.
func lineTime(text string, now time.Time) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05.999999999", text, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t.Add(now.Sub(t).Round(15 * time.Minute))
}

// Returns the component that wrote the log file, e.g. controller for cedana-gpu-controller-<pid>.log
func logComponent(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".log")
	name = strings.TrimPrefix(name, "cedana-")
	if i := strings.LastIndex(name, "-"); i >= 0 {
		name = name[:i] // Drop the PID
	}
	switch name {
	case "so":
		return "interceptor"
	default:
		return strings.TrimPrefix(name, "gpu-")
	}
}
