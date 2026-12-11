package apptainer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteHolderRecord(t *testing.T) {
	dir := t.TempDir()
	rec := launchRecord{Version: 1, JobID: "7", StarterPID: 300, OverlayStageDir: "/stage"}

	p := filepath.Join(dir, "cedana-apptainer-7-300.json")
	if err := writeHolderRecord(p, rec); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var got launchRecord
	if err := json.Unmarshal(raw, &got); err != nil || got.OverlayStageDir != "/stage" || got.StarterPID != 300 {
		t.Fatalf("record = %+v, err = %v", got, err)
	}

	// The directory is world-writable: a file or symlink already at the path is refused,
	// and neither it nor its target is changed.
	if err := writeHolderRecord(p, launchRecord{JobID: "other"}); err == nil {
		t.Fatal("overwrote an existing record")
	}
	if after, _ := os.ReadFile(p); string(after) != string(raw) {
		t.Fatal("existing record was changed")
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "cedana-apptainer-7-301.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeHolderRecord(link, rec); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatalf("symlink target changed: %q", b)
	}
}
