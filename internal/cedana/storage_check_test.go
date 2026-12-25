package cedana

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	cedana_io "github.com/cedana/cedana/pkg/io"
)

func TestCheckStorage(t *testing.T) {
	check := func(dir string) map[string]*daemon.HealthCheckComponent {
		checks := checkStorage(dir)
		by := map[string]*daemon.HealthCheckComponent{}
		for _, c := range checks.Run(t.Context()).GetComponents() {
			by[c.GetName()] = c
		}
		return by
	}
	shared, other := t.TempDir(), t.TempDir()
	first, second := check(shared), check(shared+"/")
	for _, c := range []*daemon.HealthCheckComponent{first["directory"], first["write"], second["directory"], second["write"]} {
		if len(c.GetErrors())+len(c.GetWarnings()) != 0 {
			t.Errorf("a directory that works: %v", c)
		}
	}
	if left, _ := os.ReadDir(shared); len(left) != 1 || left[0].Name() != DIRECTORY_FILE {
		t.Errorf("left in the directory: %v", left)
	}
	name := first[cedana_io.DIRECTORY_CHECK].GetData()
	if name == "" || name != second[cedana_io.DIRECTORY_CHECK].GetData() || name == check(other)[cedana_io.DIRECTORY_CHECK].GetData() {
		t.Errorf("machines with the same directory don't tell the same, or those with another do: %q", name)
	}

	gone := check(filepath.Join(shared, "gone"))
	if len(gone["directory"].GetErrors()) != 1 || len(gone["write"].GetErrors()) != 1 {
		t.Errorf("a directory that is not there: %v", gone)
	}

	// A user of a directory they may write in can't have another file read as its name
	secret := filepath.Join(other, "secret")
	if err := os.WriteFile(secret, []byte("password"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := t.TempDir()
	if err := os.Symlink(secret, filepath.Join(linked, DIRECTORY_FILE)); err != nil {
		t.Fatal(err)
	}
	if c := check(linked)["directory"]; c.GetData() != "" || len(c.GetWarnings()) != 1 {
		t.Errorf("a link: %v", c)
	}

	// One that hangs is told as such, also when asked again
	checkingStorage <- struct{}{}
	defer func(d time.Duration) { STORAGE_ANSWERS_IN = d; <-checkingStorage }(STORAGE_ANSWERS_IN)
	STORAGE_ANSWERS_IN = 10 * time.Millisecond
	if c := check(shared)["write"]; len(c.GetErrors()) != 1 {
		t.Errorf("a directory that hangs: %v", c)
	}
}
