package gpu

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/google/uuid"
	"github.com/moby/sys/mountinfo"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Adapter that restores GPU support to the request.
func Restore(gpus Manager) types.Adapter[types.Restore] {
	return func(next types.Restore) types.Restore {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
			state := resp.GetState()

			if !state.GPUEnabled {
				return next(ctx, opts, resp, req)
			}

			if !opts.Plugins.IsInstalled("gpu") {
				return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU plugin to restore GPU support")
			}

			err = gpus.Sync(ctx)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to sync GPU manager: %v", err)
			}

			pid := make(chan uint32, 1)
			defer close(pid)

			var id string

			if req.GPUID != "" {
				id = req.GPUID
			} else {
				_, end := profiling.StartTimingCategory(ctx, "gpu", gpus.Attach)
				id, err = gpus.Attach(ctx, pid)
				end()
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to attach GPU: %v", err)
				}
			}

			next = next.With(InheritFilesForRestore, AddMountsForRestore)

			// Import GPU CRIU callbacks
			opts.CRIUCallback.Include(gpus.CRIUCallback(id))

			// Before the job starts (or CRIU restores it) and opens them. A job is restored as
			// the user it ran as, not as whoever asks for the restore: root, now that the
			// daemon's socket is root's.
			uid, gid := req.UID, req.GID
			if uids, gids := state.GetUIDs(), state.GetGIDs(); len(uids) > 0 && len(gids) > 0 {
				uid, gid = uids[0], gids[0]
			}
			if err = ShareWithJob(id, req.GetType(), uid, gid); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to give the GPU controller's shared memory to the job: %v", err)
			}
			ctx = context.WithValue(ctx, keys.GPU_ID_CONTEXT_KEY, id)
			ctx = context.WithValue(ctx, keys.GPU_SHARE_WITH_USER_CONTEXT_KEY, func(uid, gid uint32) error {
				return ShareWithUser(id, uid, gid)
			})

			var checksum string
			ctx = context.WithValue(ctx, keys.GPU_CHECKSUM_CONTEXT_KEY, &checksum)
			ctx = context.WithValue(ctx, keys.GPU_EXPECTED_CHECKSUM_CONTEXT_KEY, req.GetChecksum())

			code, err = next(ctx, opts, resp, req)
			if err != nil {
				return nil, err
			}

			pid <- resp.PID

			// The GPU restore is done by now: CRIU's finalize waited for it
			resp.Checksum = checksum

			log.Info().Uint32("PID", resp.PID).Str("controller", id).Msg("GPU support restored for process")

			return code, nil
		}
	}
}

func InheritFilesForRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			return nil, status.Errorf(codes.InvalidArgument, "missing state. it should have been set by the adapter")
		}

		if req.Criu == nil {
			req.Criu = &criu.CriuOpts{}
		}

		var toClose []*os.File
		var logDir string
		var isContainer bool
		// Anchored, as a process shares the host's mounts, which may include another container's
		// shm bind mount under its rootfs (e.g. /tmp/rootfs/dev/shm/cedana-gpu.container)
		shmFileRegex := regexp.MustCompile("^" + CONTROLLER_SHM_FILE_PATTERN)

		mounts := make(map[uint64]any)
		utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
			// If the shm file is mounted at its own path, it means this restore is for a container
			// (not the controller's directory next to it, which its own tmpfs may have mounted)
			isContainer = isContainer || (shmFileRegex.MatchString(m.MountPoint) && !strings.HasSuffix(m.MountPoint, ".misc"))

			mounts[m.ID] = nil
			return true
		})

		key := strings.TrimPrefix(fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, state.GPUID), "/")
		fd := int32(3 + len(opts.ExtraFiles))

		if _, ok := opts.InheritFdMap[key]; ok {
			return nil, status.Errorf(codes.FailedPrecondition, "controller shm file already inherited")
		}
		opts.InheritFdMap[key] = fd

		id, ok := ctx.Value(keys.GPU_ID_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU ID from context")
		}

		// Open new GPU shm file only if not restoring a container because for container restore we expect the shm file to be
		// bind-mounted from the host at the same path inside the container (CED-2077)
		if !isContainer {
			log.Debug().Str("key", key).Str("path", fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id)).Int32("fd", fd).Msg("opening GPU file for inheriting")
			shmFile, err := os.OpenFile(fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id), os.O_RDWR, 0o644)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to open GPU shm file: %v", err)
			}
			toClose = append(toClose, shmFile)

			log.Debug().Str("key", key).Str("new", fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id)).Int32("fd", fd).Msg("inheriting GPU file")

			opts.ExtraFiles = append(opts.ExtraFiles, shmFile)
			req.Criu.InheritFd = append(req.Criu.InheritFd, &criu.InheritFd{
				Fd:  proto.Int32(fd),
				Key: proto.String(key),
			})
		}

		var hostmemSizes map[int]uint64
		var hostmemFallback uint64

		// Inherit other known GPU files as well, if any
		utils.WalkTree(state, "OpenFiles", "Children", func(file *daemon.File) bool {
			path := file.Path

			var newPath string
			var newFile *os.File
			var pid int

			isPipe := strings.HasPrefix(file.Path, "pipe")
			isSocket := strings.HasPrefix(file.Path, "socket")
			isAnon := strings.HasPrefix(file.Path, "anon_inode")
			isMemfd := strings.HasPrefix(file.Path, "/memfd:")
			_, internal := mounts[file.MountID]

			// sockets, pipes, anon_inodes and memfds are not real filesytem paths, treat them as internal
			external := !(internal || isPipe || isSocket || isAnon || isMemfd)

			hostmemRegex := regexp.MustCompile(CONTROLLER_HOSTMEM_FILE_PATTERN)
			hostregRegex := regexp.MustCompile(CONTROLLER_HOSTREG_FILE_PATTERN)
			interceptorLogRegex := regexp.MustCompile(INTERCEPTOR_LOG_FILE_PATTERN)
			tracerLogRegex := regexp.MustCompile(TRACER_LOG_FILE_PATTERN)

			if matches := hostmemRegex.FindStringSubmatch(path); id != "" && len(matches) == 3 {
				pid, err = strconv.Atoi(matches[2])
				if err != nil {
					err = status.Errorf(codes.Internal, "failed to parse PID from hostmem file path %s: %v", path, err)
					return false
				}
				newPath = fmt.Sprintf(CONTROLLER_HOSTMEM_FILE_FORMATTER, id, pid)

				if hostmemSizes == nil {
					hostmemSizes, hostmemFallback = hostmemSizesByPid(opts.DumpFs, req.GetCriu().GetStream())
				}
				size, ok := hostmemSizes[pid]
				if !ok {
					size = hostmemFallback
				}
				log.Debug().Int("pid", pid).Uint64("size", size).Bool("matched", ok).Msg("hostmem size from checkpoint")

				// Create hostmem file in host path (not using inherit FD)
				hostmemFile, createErr := os.OpenFile(newPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
				if createErr != nil {
					err = status.Errorf(codes.Internal, "failed to create hostmem file %s: %v", newPath, createErr)
					return false
				}
				defer hostmemFile.Close()

				chmodErr := os.Chmod(newPath, 0o666)
				if chmodErr != nil {
					err = status.Errorf(codes.Internal, "failed to chmod hostmem file %s: %v", newPath, chmodErr)
					return false
				}

				// Truncate to the correct size
				if size > 0 {
					truncErr := hostmemFile.Truncate(int64(size))
					if truncErr != nil {
						err = status.Errorf(codes.Internal, "failed to truncate hostmem file %s to size %d: %v", newPath, size, truncErr)
						return false
					}
					log.Debug().Str("path", newPath).Uint64("size", size).Msg("created and truncated hostmem file in host path")
				} else {
					log.Debug().Str("path", newPath).Msg("created hostmem file in host path (no size info)")
				}
			} else if matches := hostregRegex.FindStringSubmatch(path); id != "" && len(matches) == 4 {
				// Registered host memory on a file (CEDANA_GPU_HOSTREG_THP). CRIU maps it from the new
				// controller's directory and checks its size, which is in its name; the GPU controller
				// fills its contents during the GPU restore
				newPath = fmt.Sprintf(CONTROLLER_HOSTREG_FILE_FORMATTER, id, matches[2])
				// 63 bits: the size goes to Truncate as an int64
				size, parseErr := strconv.ParseUint(matches[3], 16, 63)
				if parseErr != nil {
					err = status.Errorf(codes.Internal, "failed to parse size from hostreg file path %s: %v", path, parseErr)
					return false
				}
				// Only CRIU and the controller open it, as root: the application's memory is for no one else
				hostregFile, createErr := os.OpenFile(newPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
				if createErr != nil {
					err = status.Errorf(codes.Internal, "failed to create hostreg file %s: %v", newPath, createErr)
					return false
				}
				defer hostregFile.Close()
				// CRIU checks the mode: the interceptor creates these 0600 (an existing file keeps its own)
				if chmodErr := hostregFile.Chmod(0o600); chmodErr != nil {
					err = status.Errorf(codes.Internal, "failed to chmod hostreg file %s: %v", newPath, chmodErr)
					return false
				}
				if truncErr := hostregFile.Truncate(int64(size)); truncErr != nil {
					err = status.Errorf(codes.Internal, "failed to truncate hostreg file %s to size %d: %v", newPath, size, truncErr)
					return false
				}
				log.Debug().Str("path", newPath).Uint64("size", size).Msg("created hostreg file in host path")
			} else if matches := interceptorLogRegex.FindStringSubmatch(path); len(matches) == 4 {
				oldId := matches[2]
				pid, err = strconv.Atoi(matches[3])
				if err != nil {
					err = status.Errorf(codes.Internal, "failed to parse PID from interceptor log file path %s: %v", path, err)
					return false
				}
				if id == "" {
					id = oldId
				}
				if config.Global.GPU.LogDir != "" {
					logDir, err = EnsureLogDir(id, req.UID, req.GID)
					if err != nil {
						err = status.Errorf(codes.Internal, "failed to recreate log directory %s: %v", logDir, err)
						return false
					}
					newPath = fmt.Sprintf(INTERCEPTOR_LOG_FILE_FORMATTER, config.Global.GPU.LogDir, id, pid)
				} else {
					newPath = os.DevNull
				}
			} else if matches := tracerLogRegex.FindStringSubmatch(path); len(matches) == 4 {
				oldId := matches[2]
				pid, err = strconv.Atoi(matches[3])
				if err != nil {
					err = status.Errorf(codes.Internal, "failed to parse PID from tracer log file path %s: %v", path, err)
					return false
				}
				if id == "" {
					id = oldId
				}
				if config.Global.GPU.LogDir != "" {
					logDir, err = EnsureLogDir(id, req.UID, req.GID)
					if err != nil {
						err = status.Errorf(codes.Internal, "failed to recreate log directory %s: %v", logDir, err)
						return false
					}
					newPath = fmt.Sprintf(TRACER_LOG_FILE_FORMATTER, config.Global.GPU.LogDir, id, pid)
				} else {
					newPath = os.DevNull
				}
			} else {
				return true // not a file we care about
			}

			log.Debug().Str("path", path).Str("newPath", newPath).Msg("opening GPU file for inheriting")
			newFile, err = os.OpenFile(newPath, os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				err = status.Errorf(codes.Internal, "failed to reopen file for inheriting FD %s: %v", newPath, err)
				return false
			}
			toClose = append(toClose, newFile)

			if external {
				key = fmt.Sprintf("file[%x:%x]", file.MountID, file.Inode)
			} else {
				key = strings.TrimPrefix(path, "/")
			}
			fd = int32(3 + len(opts.ExtraFiles))

			if _, ok := opts.InheritFdMap[key]; ok {
				return true // already inherited
			}
			opts.InheritFdMap[key] = fd

			// Open new GPU shm file only if not restoring a container because for container restore we expect the shm file to be
			// bind-mounted from the host at the same path inside the container (CED-2077)
			if !isContainer {
				log.Debug().Str("key", key).Int32("fd", fd).Bool("external", external).Str("old", path).Str("new", newPath).Msgf("inheriting GPU file")

				opts.ExtraFiles = append(opts.ExtraFiles, newFile)
				req.Criu.InheritFd = append(req.Criu.InheritFd, &criu.InheritFd{
					Key: proto.String(key),
					Fd:  proto.Int32(fd),
				})
			}

			return true
		})

		for _, file := range toClose {
			defer file.Close()
		}

		if err != nil {
			return nil, err
		}

		ctx = context.WithValue(ctx, keys.GPU_LOG_DIR_CONTEXT_KEY, logDir)

		return next(ctx, opts, resp, req)
	}
}

// Adapter that tells CRIU about the external GPU mounts.
func AddMountsForRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			return nil, status.Errorf(
				codes.InvalidArgument,
				"missing state. at least PID is required in resp.state",
			)
		}

		resolvedMountSources := resolveExternalMountSources(state)

		utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
			if NVIDIA_MOUNTS_PATTERN.MatchString(m.Root) {
				source := m.Root
				if resolvedSource, ok := resolvedMountSources[m.ID]; ok {
					source = resolvedSource
				}
				log.Trace().Str("root", source).Str("mount_path", m.MountPoint).Msg("marking NVIDIA GPU mount as external")
				req.Criu.External = append(req.Criu.External, fmt.Sprintf("mnt[%s]:%s", m.MountPoint, source))
			}
			return true
		})

		return next(ctx, opts, resp, req)
	}
}

///////////////////////////////////////
//// Interception/Tracing Adapters ////
///////////////////////////////////////

// Adapter that restore GPU interception to the request based on the job type.
// Each plugin must implement its own support for restoring GPU interception.
func InterceptionRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(keys.GPU_ID_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU ID from context")
		}

		plugin := opts.Plugins.Get("gpu")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU plugin for GPU C/R support")
		}

		logDir, err := EnsureLogDir(id, req.UID, req.GID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to ensure GPU log dir: %v", err)
		}

		ctx = context.WithValue(ctx, keys.GPU_LOG_DIR_CONTEXT_KEY, logDir)

		t := req.GetType()
		switch t {
		case "process":
			// Nothing to do
		default:
			// Use plugin-specific handler, if available
			features.GPUInterceptionRestore.IfAvailable(func(
				name string,
				pluginInterception types.Adapter[types.Restore],
			) error {
				next = next.With(pluginInterception)
				return nil
			}, t)
		}

		log.Info().Str("plugin", "gpu").Str("ID", id).Str("type", t).Msg("restoring GPU interception")

		return next(ctx, opts, resp, req)
	}
}

// Adapter that restores GPU tracing to the request based on the job type.
// Each plugin must implement its own support for restoring GPU tracing.
func TracingRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(keys.GPU_ID_CONTEXT_KEY).(string) // Try to use existing ID
		if !ok {
			id = uuid.New().String()
			ctx = context.WithValue(ctx, keys.GPU_ID_CONTEXT_KEY, id)
		}

		plugin := opts.Plugins.Get("gpu/tracer")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU/tracer plugin for GPU tracing support")
		}

		logDir, err := EnsureLogDir(id, req.UID, req.GID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to ensure GPU log dir: %v", err)
		}

		ctx = context.WithValue(ctx, keys.GPU_LOG_DIR_CONTEXT_KEY, logDir)

		t := req.GetType()
		switch t {
		case "process":
			// Nothing to do
		default:
			// Use plugin-specific handler
			features.GPUTracingRestore.IfAvailable(func(
				name string,
				pluginTracing types.Adapter[types.Restore],
			) error {
				next = next.With(pluginTracing)
				return nil
			}, t)
		}

		log.Info().Str("plugin", "gpu/tracer").Str("ID", id).Str("type", t).Msg("restoring GPU tracing")

		return next(ctx, opts, resp, req)
	}
}

//////////////////////////
//// Helper functions ////
///////////////////////////

// resolveExternalMountSources returns host source path overrides for mounts
// whose m.Root must be resolved through a matching host filesystem mount.
func resolveExternalMountSources(state *daemon.ProcessState) map[uint64]string {
	sources := map[uint64]string{}
	hostMounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return sources
	}

	hostMountsByDevice := map[string]*mountinfo.Info{}
	for _, hostMount := range hostMounts {
		key := fmt.Sprintf("%d:%d", hostMount.Major, hostMount.Minor)
		if current := hostMountsByDevice[key]; current == nil || len(hostMount.Root) < len(current.Root) {
			hostMountsByDevice[key] = hostMount
		}
	}

	utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
		if _, err := os.Lstat(m.Root); err == nil {
			return true
		}

		key := fmt.Sprintf("%d:%d", m.Major, m.Minor)
		hostMount := hostMountsByDevice[key]
		if hostMount == nil {
			// As a fallback, check if m.MountPoint exists
			if _, err := os.Lstat(m.MountPoint); err == nil {
				sources[m.ID] = m.MountPoint
			}
			return true
		}

		pathInSourceMount, err := filepath.Rel(hostMount.Root, m.Root)
		if err != nil || pathInSourceMount == ".." || strings.HasPrefix(pathInSourceMount, "../") {
			// As a fallback, check if m.MountPoint exists
			if _, err := os.Lstat(m.MountPoint); err == nil {
				sources[m.ID] = m.MountPoint
			}
			return true
		}

		sources[m.ID] = filepath.Join(hostMount.Mountpoint, pathInSourceMount)
		return true
	})

	return sources
}

// Size in the controller's hostmem dump header: size, base address, then the segment name
const hostmemSegNameSize = 128

var hostmemSegNameRegex = regexp.MustCompile(`^/hostmem-(\d+)\x00`)

// hostmemSizesByPid maps each dumped hostmem segment's PID to its size. A container with several
// GPU processes has one segment per process, each its own size, and CRIU checks each file's size.
// The metadata file names its segment after the size; older dumps don't, so in a directory dump the
// name is read from the segment's header instead. The fallback is the first metadata's size, which
// is right when there's one segment.
func hostmemSizesByPid(fs afero.Fs, stream bool) (sizes map[int]uint64, fallback uint64) {
	sizes = map[int]uint64{}
	metas, _ := afero.Glob(fs, "gpu-hostmem-metadata-*")
	sort.Strings(metas)
	for _, meta := range metas {
		buf, err := afero.ReadFile(fs, meta)
		if err != nil || len(buf) < 8 {
			continue
		}
		size := binary.LittleEndian.Uint64(buf[:8])
		if fallback == 0 {
			fallback = size
		}
		name := buf[8:]
		if len(name) == 0 && !stream {
			if f, err := fs.Open(strings.Replace(meta, "-metadata", "", 1)); err == nil {
				hdr := make([]byte, 16+hostmemSegNameSize)
				if _, err := io.ReadFull(f, hdr); err == nil && binary.LittleEndian.Uint64(hdr[:8]) == size {
					name = hdr[16:]
				}
				f.Close()
			}
		}
		if m := hostmemSegNameRegex.FindSubmatch(append(name, 0)); m != nil {
			if pid, err := strconv.Atoi(string(m[1])); err == nil {
				sizes[pid] = size
			}
		}
	}
	return sizes, fallback
}
