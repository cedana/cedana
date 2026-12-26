package restorereport

import (
	"os"
	"testing"
	"time"
)

func TestWriteRead(t *testing.T) {
	dir := t.TempDir() + "/restores"
	if err := Write(dir, Report{Task: "uid/main"}); err == nil {
		t.Error("a report without its operation was written")
	}
	r := Report{Operation: "op-1", Task: "uid/main", Outcome: StartedFresh, Error: "criu: no", StartedAt: time.Unix(10, 0).UTC(), DurationMs: 1500, Bytes: 42}
	if err := Write(dir, r); err != nil {
		t.Fatal(err)
	}
	files, err := Pending(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("pending: %v %v", files, err)
	}
	if got, err := Read(files[0]); err != nil || got != r {
		t.Errorf("read %+v, %v; want %+v", got, err, r)
	}
	// Nothing half-written is left beside it.
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("dir holds %v", entries)
	}
	// A second run of the restore (a restarted container) keeps the first's report.
	again := r
	again.StartedAt = r.StartedAt.Add(time.Minute)
	if err := Write(dir, again); err != nil {
		t.Fatal(err)
	}
	if files, _ := Pending(dir); len(files) != 2 {
		t.Errorf("after a second run: %v", files)
	}
}
