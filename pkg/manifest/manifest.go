// Package manifest describes a dump to whoever restores it. The manifest is written beside the dump
// only once its data is stored, so a dump without one is incomplete.
package manifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/version"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// Version of the manifest written. Raise it when a dump changes in a way older releases cannot restore.
	Version = 1
	// OldestVersion is the oldest manifest version this release restores.
	OldestVersion = 1

	Suffix = ".manifest.json"
)

// Path of the manifest of the dump at the given path.
func Path(dump string) string {
	return strings.TrimRight(dump, "/") + Suffix
}

// New describes a finished dump.
func New(req *daemon.DumpReq, resp *daemon.DumpResp, path string, size int64, installed []plugins.Plugin) *daemon.Manifest {
	writer := &daemon.Writer{
		Cedana:  version.GetVersion(),
		Plugins: map[string]string{},
		Kernel:  kernel(),
		Arch:    runtime.GOARCH,
	}
	for _, p := range installed {
		if p.IsInstalled() {
			writer.Plugins[p.Name] = p.Version
		}
	}
	gpu := resp.GetState().GetGPUEnabled()
	if gpu {
		writer.GPUDriver = gpuDriver()
	}
	return &daemon.Manifest{
		Version:   Version,
		Name:      req.GetName(),
		Path:      path,
		Type:      req.GetType(),
		CreatedAt: time.Now().Unix(),
		Size:      size,
		Checksum:  resp.GetChecksum(),
		GPU:       gpu,
		Writer:    writer,
		Labels:    req.GetLabels(),
	}
}

func Write(ctx context.Context, storage cedana_io.Storage, m *daemon.Manifest) (err error) {
	data, err := protojson.MarshalOptions{Multiline: true}.Marshal(m)
	if err != nil {
		return err
	}
	file, err := storage.Create(ctx, Path(m.GetPath()))
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	// Remote storage finishes the upload on Close, so its error is the write's.
	return errors.Join(err, file.Close())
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

// Check returns every reason this release, on this machine, cannot restore the dump. Empty means it can.
func Check(m *daemon.Manifest) (reasons []string) {
	if v := m.GetVersion(); v < OldestVersion || v > Version {
		reasons = append(reasons, fmt.Sprintf(
			"manifest version %d is outside the versions this release restores (%d to %d)", v, OldestVersion, Version,
		))
	}
	if arch := m.GetWriter().GetArch(); arch != "" && arch != runtime.GOARCH {
		reasons = append(reasons, fmt.Sprintf("written on %s, this machine is %s", arch, runtime.GOARCH))
	}
	writer := m.GetWriter().GetCedana()
	if oldest := version.OldestRestorable; older(writer, oldest) {
		reasons = append(reasons, fmt.Sprintf(
			"written by cedana %s, older than %s, the oldest release %s restores from", writer, oldest, version.GetVersion(),
		))
	}
	return reasons
}

var release = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

// older reports whether release a is before release b. Builds that are not releases are never older.
func older(a, b string) bool {
	x, y := release.FindStringSubmatch(a), release.FindStringSubmatch(b)
	if x == nil || y == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return false
}

func kernel() string {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return ""
	}
	return unix.ByteSliceToString(uts.Release[:])
}

var nvidiaModule = regexp.MustCompile(`Kernel Module(?: for \S+)?\s+(\d+(?:\.\d+)+)`)

func gpuDriver() string {
	data, err := os.ReadFile("/proc/driver/nvidia/version")
	if err != nil {
		return ""
	}
	if match := nvidiaModule.FindSubmatch(data); match != nil {
		return string(match[1])
	}
	return ""
}
