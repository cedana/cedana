// Package manifest describes a dump to whoever restores it. The manifest is written beside the dump
// only once its data is stored, so a dump without one is incomplete.
package manifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/plugins"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protojson"
)

// Suffix of a dump's manifest; the manifest's own layout is part of cedana's Format (see parts.go).
const Suffix = ".manifest.json"

// Path of the manifest of the dump at the given path.
func Path(dump string) string {
	return strings.TrimRight(dump, "/") + Suffix
}

// New describes a finished dump. parts are what plugins released on their own wrote of it, by
// plugin, each with what it reports of its part.
func New(req *daemon.DumpReq, resp *daemon.DumpResp, path string, size int64, parts map[string]map[string]string, installed []plugins.Plugin) *daemon.Manifest {
	return &daemon.Manifest{
		Name:        req.GetName(),
		Path:        path,
		Type:        req.GetType(),
		CreatedAt:   time.Now().Unix(),
		Size:        size,
		Parts:       written(req, path, parts, installed),
		Labels:      req.GetLabels(),
		StorageTier: resp.GetStorageTier(),
	}
}

func Write(ctx context.Context, storage cedana_io.Storage, m *daemon.Manifest) (err error) {
	data, err := protojson.MarshalOptions{Multiline: true}.Marshal(m)
	if err != nil {
		return err
	}
	path := Path(m.GetPath())
	to := path
	if !strings.Contains(path, "://") { // the local filesystem
		// Beside it first: a write that fails (a full disk) must not leave half a manifest
		// where a whole one was. Other storage replaces an object only once it has all of it,
		// and names its files itself, so it can't be renamed with os.Rename.
		to += ".tmp"
	}
	file, err := storage.Create(ctx, to)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	// Remote storage finishes the upload on Close, so its error is the write's.
	err = errors.Join(err, file.Close())
	if to == path {
		return err
	}
	if err != nil {
		return errors.Join(err, os.Remove(to))
	}
	return os.Rename(to, path)
}

// Read the manifest of the dump at the given path.
func Read(ctx context.Context, storage cedana_io.Storage, dump string) (*daemon.Manifest, error) {
	file, err := storage.Open(ctx, Path(dump))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest %s: %w", Path(dump), err)
	}
	return m, nil
}

func Parse(data []byte) (*daemon.Manifest, error) {
	m := &daemon.Manifest{}
	// A newer release may have added fields; the version decides whether that matters.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, m); err != nil {
		return nil, err
	}
	return m, nil
}

// Deprecate marks the dump at the given path as deprecated, in its manifest. One already marked
// keeps its mark.
func Deprecate(ctx context.Context, storage cedana_io.Storage, dump, by string) error {
	m, err := Read(ctx, storage, dump)
	if err != nil {
		return err
	}
	if m.GetDeprecated() != nil {
		return nil
	}
	m.Deprecated = &daemon.Deprecation{At: time.Now().Unix(), By: by}
	m.Path = dump // where it is now, which is where the manifest is written
	return Write(ctx, storage, m)
}

// MarkDeleted marks the dump at the given path as deleted, in its manifest, which stays as the
// dump's record once its data is gone. One already marked keeps its mark.
func MarkDeleted(ctx context.Context, storage cedana_io.Storage, dump string) error {
	m, err := Read(ctx, storage, dump)
	if err != nil {
		return err
	}
	if m.GetDeletedAt() != 0 {
		return nil
	}
	m.DeletedAt = time.Now().Unix()
	m.Path = dump
	return Write(ctx, storage, m)
}

func kernel() string {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return ""
	}
	return unix.ByteSliceToString(uts.Release[:])
}
