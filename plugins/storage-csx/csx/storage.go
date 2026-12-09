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

// A base-relative GPU checkpoint names, in this file, the checkpoint it was taken against and
// reads chunks from it (cedana-gpu, dedup.h). Both are objects of the same store.
const gpuDedupBaseFile = "gpu-dedup-base"

// baseOf returns the object that the checkpoint at dir was taken against, or "" if none.
func baseOf(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, gpuDedupBaseFile))
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(string(data), "\n")
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return ""
	}
	return name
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

	// A checkpoint taken against another is restored from both: open the base as well, which
	// brings it to this node and keeps it here for as long as the checkpoint is being read.
	// Where it lands is the store's business; the reader looks for it next to the checkpoint.
	base := baseOf(resp.GetPath())
	var baseAction string
	if base != "" && base != path {
		baseResp, err := csxClient.GetPath(ctx, &csx.GetPathReq{
			ID:   base,
			Mode: csx.Mode_READ_ONLY,
		})
		if err != nil {
			log.Err(err).Str("objectID", path).Str("base", base).Msg("could not get path of the checkpoint's base from CSX")
			err = fmt.Errorf("checkpoint %s needs its base %s: %w", path, base, err)
			return "", nil, errors.Join(err, closePath(path, resp.GetActionID()), conn.Close())
		}
		baseAction = baseResp.GetActionID()
		log.Debug().Str("objectID", path).Str("base", base).Str("path", baseResp.GetPath()).Msg("opened the checkpoint's base")
	}

	cleanup := func() error {
		var baseErr error
		if baseAction != "" {
			baseErr = closePath(base, baseAction)
		}
		return errors.Join(closePath(path, resp.GetActionID()), baseErr, conn.Close())
	}
	return resp.GetPath(), cleanup, nil
}

func NewStorage(ctx context.Context) (cedana_io.Storage, error) {
	return &Storage{
		sockAddr: config.Global.CSX.SockAddr,
	}, nil
}
