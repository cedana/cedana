// Package restorereport is how what restores on a node tells the node's helper how each
// restore it ran went: one JSON file per restored container in Dir, which the helper removes when
// the spoke acknowledges it. The runtime (cedana-oci-runtime) writes the same format.
package restorereport

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/profiling"
)

// Dir is where reports wait on the node, until the spoke acknowledges them.
const Dir = "/run/cedana/restores"

// What became of a restore.
const (
	Restored     = "restored"
	Failed       = "failed"        // the container did not start
	StartedFresh = "started-fresh" // the restore failed and the runtime started the container fresh (cold-start fallback)
)

type Report struct {
	Operation  string    `json:"operation"` // the restore's id, from the container's CEDANA_OPERATION
	Task       string    `json:"task"`      // "<pod uid>/<container name>"
	Outcome    string    `json:"outcome"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs"`
	Bytes      int64     `json:"bytes,omitempty"` // read from the dump
	// The operation (propagator.v1.Operation, JSON), of a restore this node started without the spoke
	Started string `json:"started,omitempty"`
	// What ran the restore, as its log's service
	Service string          `json:"service,omitempty"`
	Profile *profiling.Data `json:"profile,omitempty"` // cedana's of the restore (--profiling-path)
}

// Write puts r in dir, whole or not at all.
func Write(dir string, r Report) error {
	if r.Operation == "" {
		return fmt.Errorf("a report needs its operation")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".report-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// One file per run of the restore: a container restarted in a restored pod restores again under
	// the same operation, and its report must not replace the first before the spoke has it.
	name := fmt.Sprintf("%s.%s.%d.json", r.Operation, strings.ReplaceAll(r.Task, "/", "_"), r.StartedAt.UnixNano())
	return os.Rename(tmp.Name(), filepath.Join(dir, filepath.Base(name)))
}

// Pending lists the reports waiting in dir.
func Pending(dir string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, "*.json"))
}

// Read reads the report in file.
func Read(file string) (Report, error) {
	var r Report
	b, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err == nil && r.Operation == "" {
		err = fmt.Errorf("%s names no operation", file)
	}
	return r, err
}
