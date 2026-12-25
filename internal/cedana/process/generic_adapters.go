package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/signal"
	"syscall"

	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/user"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	OUT_FILE_PERMS os.FileMode = 0o644
	OUT_FILE_FLAGS int         = os.O_CREATE | os.O_WRONLY | os.O_APPEND | os.O_TRUNC

	// Large enough buffer so we don't miss signals while forwarding a burst of them.
	SIGNAL_BUFFER_SIZE = 2048
)

// Sets up the IO files for the handlers to simply pick up and plug in
func SetupIO[REQ, RESP any](next types.Handler[REQ, RESP]) types.Handler[REQ, RESP] {
	return func(ctx context.Context, opts types.Opts, resp *RESP, req *REQ) (code func() <-chan int, err error) {
		var stdin io.Reader
		var stdout, stderr io.Writer

		id := rand.Uint32()

		if opts.Serverless {
			stdin = os.Stdin
			stdout = os.Stdout
			stderr = os.Stderr
		} else if types.Attachable(req) {
			stdin, stdout, stderr = cedana_io.NewStreamIOSlave(opts.Lifetime, opts.WG, id, types.WaitFirstMaster(req))
			defer func() {
				if err == nil {
					cedana_io.SetIOSlaveExitCode(id, code())
					cedana_io.SetIOSlavePID(id, types.PID(resp)) // Since PID should be available at this point
				}
			}()
		} else if types.Log(req) != "" {
			outFile, openErr := user.OpenFile(credentialOf(req), types.Log(req), OUT_FILE_FLAGS, OUT_FILE_PERMS)
			if openErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to open log file: %v", openErr)
			}
			// Closed once the job exits, as a runtime that copies its output
			// writes to it until then
			defer func() {
				if err != nil {
					outFile.Close()
					return
				}
				exited := code()
				opts.WG.Go(func() {
					<-exited
					outFile.Close()
				})
			}()
			stdout, stderr = outFile, outFile
		}

		opts.IO.Stdin = stdin
		opts.IO.Stdout = stdout
		opts.IO.Stderr = stderr

		return next(ctx, opts, resp, req)
	}
}

// credentialOf is the user that the request is for, whose files it names
func credentialOf[REQ any](req *REQ) *syscall.Credential {
	return &syscall.Credential{Uid: types.UID(req), Gid: types.GID(req), Groups: types.Groups(req)}
}

func writePIDFile(as *syscall.Credential, path string, pid uint32) error {
	file, err := user.OpenFile(as, path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(file, "%d", pid)
	return errors.Join(err, file.Close())
}

// Sets up signal forwarding to the actual process for serverless mode
func ForwardSignals[REQ, RESP any](next types.Handler[REQ, RESP]) types.Handler[REQ, RESP] {
	return func(ctx context.Context, opts types.Opts, resp *RESP, req *REQ) (code func() <-chan int, err error) {
		// Only forward signals in serverless mode, as the process is running as the only child of the current process.
		if !opts.Serverless {
			log.Ctx(ctx).Debug().Str("type", types.Type(req)).Msg("signal forwarding skipped because not in serverless mode")
			return next(ctx, opts, resp, req)
		}

		code, err = next(ctx, opts, resp, req)
		if err != nil {
			return nil, err
		}

		pid := int(types.PID(resp))
		if pid == 0 {
			log.Ctx(ctx).Debug().Str("type", types.Type(req)).Msg("signal forwarding skipped because no PID available")
			return code, nil
		}

		// signal.Notify with no signals listed catches everything we're allowed to catch,
		// so the child sees the same signals we do.
		signals := make(chan os.Signal, SIGNAL_BUFFER_SIZE)
		signal.Notify(signals)

		exited := code()

		log.Ctx(ctx).Debug().Int("PID", pid).Msg("signal forwarding starting")

		opts.WG.Go(func() {
			defer signal.Stop(signals)
			for {
				select {
				case <-exited: // stop forwarding once the exit code channel is closed
					log.Ctx(ctx).Debug().Int("PID", pid).Msg("signal forwarding stopped")
					return
				case s := <-signals:
					sig, ok := s.(syscall.Signal)
					if !ok {
						continue
					}
					switch sig {
					case syscall.SIGWINCH:
						// SIGWINCH is used to notify the process of terminal resize events,
						// this is expected to be handled by the plugin of the job type
						// so we don't forward it to the process
						continue
					case syscall.SIGCHLD:
						// We reap the child ourselves in the run/restore handlers (or some plugins do it themselves),
						// so forwarding SIGCHLD would just be noise for the process.
						continue
					case syscall.SIGURG:
						// Used by the Go runtime for async preemption, never meant for the process.
						continue
					}
					log.Ctx(ctx).Debug().Int("PID", pid).Stringer("signal", sig).Msg("forwarding signal")
					if err := syscall.Kill(pid, sig); err != nil {
						log.Ctx(ctx).Trace().Err(err).Int("PID", pid).Stringer("signal", sig).Msg("failed to forward signal")
					}
				}
			}
		})

		return code, nil
	}
}
