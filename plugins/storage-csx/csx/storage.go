package csx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/grpc/go/plugins/csx/csxgrpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/csx"
	"github.com/rs/zerolog/log"

	"github.com/cedana/cedana/pkg/config"
	cedana_io "github.com/cedana/cedana/pkg/io"
)

const PATH_PREFIX = "csx://"

type Storage struct {
	sockAddr string
}

func (s *Storage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		log.Err(err).Msg("could not establish connection to CSX")
		return nil, err
	}

	objectID := filepath.Base(strings.TrimPrefix(path, PATH_PREFIX))
	resp, err := csxClient.GetPath(ctx, &csx.GetPathReq{
		ID:   objectID,
		Mode: csx.Mode_READ_ONLY,
	})
	if err != nil {
		conn.Close()
		log.Err(err).Msg("could not open file with CSX")
		return nil, err
	}

	log.Debug().Str("path", resp.GetPath()).Str("readID", resp.GetActionID()).Msg("got path from csx")
	return NewFile(ctx, objectID, resp.GetActionID(), resp.GetPath(), conn, csxClient), nil
}

func (s *Storage) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		log.Err(err).Msg("could not establish connection to CSX")
		return nil, err
	}

	objectID := filepath.Base(strings.TrimPrefix(path, PATH_PREFIX))
	resp, err := csxClient.GetPath(ctx, &csx.GetPathReq{
		ID:   objectID,
		Mode: csx.Mode_WRITE_ONLY,
	})
	if err != nil {
		conn.Close()
		log.Err(err).Msg("could not create file with CSX")
		return nil, err
	}

	return NewFile(ctx, objectID, resp.GetActionID(), resp.GetPath(), conn, csxClient), nil
}

func (s *Storage) Delete(ctx context.Context, path string) error {
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		log.Err(err).Msg("could not establish connection to CSX")
		return err
	}
	defer conn.Close()

	objectID := filepath.Base(strings.TrimPrefix(path, PATH_PREFIX))
	log.Debug().Str("ObjectID", objectID).Msg("sending delete request to CSX")
	_, err = csxClient.Delete(ctx, &csx.DeleteReq{
		ID: objectID,
	})
	if err != nil {
		log.Err(err).Str("objectID", objectID).Msg("failed to delete object")
		return err
	}
	return nil
}

func (s *Storage) IsDir(ctx context.Context, path string) (bool, error) {
	return false, nil
}

func (s *Storage) ReadDir(ctx context.Context, path string) ([]string, error) {
	return nil, fmt.Errorf("CSX does not support reading from dir")
}

func (s *Storage) IsRemote() bool {
	return false
}

func (s *Storage) CreatePath(ctx context.Context, dir, name string) (path string, cleanup func(cancel bool) error, err error) {
	// Strip out csx://
	if dir != PATH_PREFIX {
		return "", nil, fmt.Errorf("invalid dir for CSX")
	}
	objectID := filepath.Base(name)
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		log.Err(err).Msg("could not establish connection to CSX")
		return "", nil, err
	}
	resp, err := csxClient.GetPath(ctx, &csx.GetPathReq{
		ID:   objectID,
		Mode: csx.Mode_WRITE_ONLY,
	})
	if err != nil {
		conn.Close()
		log.Err(err).Str("name", name).Str("objectID", objectID).Msg("could not get path from CSX")
		return "", nil, err
	}

	cleanup = func(cancel bool) error {
		bgContext, cancelCtx := context.WithTimeout(context.Background(), time.Minute)
		defer cancelCtx()
		_, closePathErr := csxClient.ClosePath(bgContext, &csx.ClosePathReq{
			ActionID: resp.GetActionID(),
			ID:       objectID,
			Cancel:   cancel,
		})
		return errors.Join(closePathErr, conn.Close())
	}
	log.Debug().Str("Path", resp.GetPath()).Msg("Got Path from CSX")
	return resp.GetPath(), cleanup, nil
}

// A base-relative GPU checkpoint names, in this file, the checkpoints it was taken against, one
// per line, and reads chunks from them (cedana-gpu, dedup.h). All are objects of the same store.
const gpuDedupBaseFile = "gpu-dedup-base"

// How long a restore waits for a base to appear beside its checkpoint, and how often it looks.
const (
	baseWait  = 2 * time.Minute
	baseRetry = 500 * time.Millisecond
)

// basesOf returns the objects that the checkpoint at dir was taken against.
func basesOf(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, gpuDedupBaseFile))
	if err != nil {
		return nil
	}
	var bases []string
	for _, name := range strings.Fields(string(data)) {
		if name == "." || name == ".." || strings.ContainsRune(name, '/') {
			return nil // not a file the GPU controller wrote
		}
		bases = append(bases, name)
	}
	return bases
}

func (s *Storage) ReadPath(ctx context.Context, path string) (string, func() error, error) {
	if !strings.HasPrefix(path, PATH_PREFIX) {
		return "", nil, fmt.Errorf("Invalid Prefix for CSX")
	}
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		log.Err(err).Msg("could not establish connection to CSX")
		return "", nil, err
	}

	path = filepath.Base(strings.TrimPrefix(path, PATH_PREFIX))
	resp, err := csxClient.GetPath(ctx, &csx.GetPathReq{
		ID:   path,
		Mode: csx.Mode_READ_ONLY,
	})
	if err != nil {
		conn.Close()
		log.Err(err).Str("objectID", path).Msg("could not get path from CSX")
		return "", nil, err
	}
	closePath := func(objectID, actionID string) error {
		bgContext, cancelCtx := context.WithTimeout(context.Background(), time.Minute)
		defer cancelCtx()
		_, err := csxClient.ClosePath(bgContext, &csx.ClosePathReq{
			ActionID: actionID,
			ID:       objectID,
		})
		return err
	}

	// A checkpoint taken against others is restored from all of them: open those as well,
	// which brings them to this node and keeps them here for as long as the checkpoint is
	// being read. Where they land is the store's business; the reader looks for them next to
	// the checkpoint.
	opened := map[string]string{path: resp.GetActionID()} // object -> action
	closeAll := func() error {
		var errs []error
		for object, action := range opened {
			errs = append(errs, closePath(object, action))
		}
		return errors.Join(append(errs, conn.Close())...)
	}
	for _, base := range basesOf(resp.GetPath()) {
		if _, done := opened[base]; done {
			continue
		}
		action, err := openBeside(ctx, csxClient, base, filepath.Dir(resp.GetPath()), closePath)
		if err != nil {
			log.Err(err).Str("objectID", path).Str("base", base).Msg("could not get path of the checkpoint's base from CSX")
			return "", nil, errors.Join(fmt.Errorf("checkpoint %s needs its base %s: %w", path, base, err), closeAll())
		}
		opened[base] = action
	}
	return resp.GetPath(), closeAll, nil
}

// openBeside opens the object base for reading so that it is found in dir, beside the
// checkpoint that needs it, and returns the action to close.
//
// The store reads an object from its cache or from behind it. A base read from behind the
// cache is not beside a checkpoint read from the cache; closing the read makes the store cache
// it, so this asks again until it is read from there, for as long as baseWait. One that is in
// dir before that (both behind the cache) is whole.
func openBeside(ctx context.Context, client csxgrpc.CSXClient, base, dir string, closePath func(objectID, actionID string) error) (string, error) {
	beside := filepath.Join(dir, base)
	_, statErr := os.Stat(beside)
	for deadline := time.Now().Add(baseWait); ; time.Sleep(baseRetry) {
		resp, err := client.GetPath(ctx, &csx.GetPathReq{ID: base, Mode: csx.Mode_READ_ONLY})
		if err != nil {
			return "", err
		}
		if resp.GetPath() == beside || statErr == nil || time.Now().After(deadline) || ctx.Err() != nil {
			log.Debug().Str("base", base).Str("path", resp.GetPath()).Msg("opened a checkpoint's base")
			return resp.GetActionID(), nil
		}
		if err := closePath(base, resp.GetActionID()); err != nil {
			log.Warn().Err(err).Str("base", base).Msg("could not close the read of a base")
		}
	}
}

func NewStorage(ctx context.Context) (cedana_io.Storage, error) {
	return &Storage{
		sockAddr: config.Global.CSX.SockAddr,
	}, nil
}
