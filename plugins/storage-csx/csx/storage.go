package csx

import (
	"context"
	"errors"
	"fmt"
	"io"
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

	log.Ctx(ctx).Debug().Str("path", resp.GetPath()).Str("readID", resp.GetActionID()).Msg("got path from csx")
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
	log.Ctx(ctx).Debug().Str("ObjectID", objectID).Msg("sending delete request to CSX")
	_, err = csxClient.Delete(ctx, &csx.DeleteReq{
		ID: objectID,
	})
	if err != nil {
		log.Err(err).Str("objectID", objectID).Msg("failed to delete object")
		return err
	}
	return nil
}

// IsDir says csx:// itself is a directory, so that listing it fails in ReadDir: CSX cannot list
// its objects, and an empty list would read as none being there.
func (s *Storage) IsDir(ctx context.Context, path string) (bool, error) {
	return strings.Trim(strings.TrimPrefix(path, PATH_PREFIX), "/") == "", nil
}

func (s *Storage) ReadDir(ctx context.Context, path string) ([]string, error) {
	return nil, fmt.Errorf("CSX cannot list its objects: %w", errors.ErrUnsupported)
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
	log.Ctx(ctx).Debug().Str("Path", resp.GetPath()).Msg("Got Path from CSX")
	return resp.GetPath(), cleanup, nil
}

func (s *Storage) ReadPath(ctx context.Context, path string) (string, func() error, error) {
	if !strings.HasPrefix(path, PATH_PREFIX) {
		return "", nil, fmt.Errorf("invalid prefix for CSX")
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
	cleanup := func() error {
		bgContext, cancelCtx := context.WithTimeout(context.Background(), time.Minute)
		defer cancelCtx()
		_, closePathErr := csxClient.ClosePath(bgContext, &csx.ClosePathReq{
			ActionID: resp.GetActionID(),
			ID:       path,
		})
		return errors.Join(closePathErr, conn.Close())
	}
	return resp.GetPath(), cleanup, nil
}

// Metrics are CSX's own, of all it stores, as it reports them once a dump is stored.
func (s *Storage) Metrics(ctx context.Context) map[string]float64 {
	conn, csxClient, err := s.newCSXClient()
	if err != nil {
		return nil
	}
	defer conn.Close()
	m, err := csxClient.GetMetrics(ctx, &csx.GetMetricsReq{})
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Msg("could not get metrics from CSX")
		return nil
	}
	return map[string]float64{
		"csx.mem_cache_hit_ratio":       m.GetMemCacheHitRatio(),
		"csx.disk_cache_hit_ratio":      m.GetDiskCacheHitRatio(),
		"csx.failed_reads":              float64(m.GetFailedReads()),
		"csx.failed_writes":             float64(m.GetFailedWrites()),
		"csx.median_cache_time":         m.GetMedianCacheTime(),
		"csx.median_write_persist_time": m.GetMedianWritePersistTime(),
	}
}

func NewStorage(ctx context.Context) (cedana_io.Storage, error) {
	return &Storage{
		sockAddr: config.Global.CSX.SockAddr,
	}, nil
}
