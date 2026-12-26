package io

import (
	"context"
	"io"
	"maps"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type Storage interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	Create(ctx context.Context, path string) (io.WriteCloser, error)
	Delete(ctx context.Context, path string) error

	IsDir(ctx context.Context, path string) (bool, error)
	ReadDir(ctx context.Context, path string) ([]string, error)

	IsRemote() bool

	CreatePath(ctx context.Context, dir, name string) (string, func(cancel bool) error, error)
	ReadPath(ctx context.Context, path string) (string, func() error, error)
}

// DeleteFailed deletes what a dump that failed has at path, also when it failed as its caller went away.
func DeleteFailed(ctx context.Context, storage Storage, path string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := storage.Delete(ctx, path); err != nil {
		log.Ctx(ctx).Warn().Err(err).Str("path", path).Msg("what is left of a failed dump could not be deleted")
	}
}

// STORAGE_CHECK is the part of a machine's health check that is of its checkpoint storage, and
// DIRECTORY_CHECK the check in it whose value names a local directory: machines that share it tell the same.
const (
	STORAGE_CHECK   = "storage"
	DIRECTORY_CHECK = "directory"
)

// Tiers of checkpoint storage, lowest to highest. A storage plugin declares its own as its
// StorageTier. Memory and local disk are on the machine that wrote a dump alone; NFS stands for
// every filesystem that machines share.
const (
	TierMemory    = "memory"
	TierLocalDisk = "local_disk"
	TierNFS       = "nfs"
	TierObject    = "object"
)

// Storage metrics every storage reports, by name. A storage plugin's own are prefixed with its
// name, such as "<plugin>.failed_writes".
const (
	MetricBytesWritten  = "bytes_written"
	MetricUploadSeconds = "upload_seconds"
)

// Metered is storage that reports metrics of its own, once a dump is stored.
type Metered interface {
	Metrics(ctx context.Context) map[string]float64
}

// Moved is how much was written to or read from storage so far, 0 if it is not measured.
func Moved(s Storage) int64 {
	m, ok := s.(*Measured)
	if !ok {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytes + m.read
}

// Measure wraps storage to measure what a dump writes, or a restore reads, through it.
func Measure(s Storage) *Measured {
	return &Measured{Storage: s}
}

type Measured struct {
	Storage

	mu          sync.Mutex
	bytes       int64
	read        int64
	first, last time.Time // the first file created and the last one closed
}

func (m *Measured) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	r, err := m.Storage.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	return &measuredSource{r, m}, nil
}

func (m *Measured) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	w, err := m.Storage.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.first.IsZero() {
		m.first = time.Now()
	}
	m.mu.Unlock()
	return &measuredFile{w, m}, nil
}

// Report returns the common metrics and the storage's own. stored is the size of a dump written
// in place rather than through Create, as a local one is.
func (m *Measured) Report(ctx context.Context, stored int64) map[string]float64 {
	out := map[string]float64{}
	if own, ok := m.Storage.(Metered); ok {
		maps.Copy(out, own.Metrics(ctx))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.first.IsZero() {
		out[MetricBytesWritten] = float64(stored)
		return out
	}
	out[MetricBytesWritten] = float64(m.bytes)
	out[MetricUploadSeconds] = m.last.Sub(m.first).Seconds()
	return out
}

type measuredSource struct {
	io.ReadCloser
	m *Measured
}

func (f *measuredSource) Read(p []byte) (int, error) {
	n, err := f.ReadCloser.Read(p)
	f.m.mu.Lock()
	f.m.read += int64(n)
	f.m.mu.Unlock()
	return n, err
}

type measuredFile struct {
	io.WriteCloser
	m *Measured
}

func (f *measuredFile) Write(p []byte) (int, error) {
	n, err := f.WriteCloser.Write(p)
	f.m.mu.Lock()
	f.m.bytes += int64(n)
	f.m.mu.Unlock()
	return n, err
}

// Close is when the data is stored: remote storage finishes its upload on Close.
func (f *measuredFile) Close() error {
	err := f.WriteCloser.Close()
	f.m.mu.Lock()
	f.m.last = time.Now()
	f.m.mu.Unlock()
	return err
}
