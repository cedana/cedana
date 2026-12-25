package cedana

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/types"
)

// DIRECTORY_FILE is left in a local checkpoint directory. It names it, so that machines can tell whether
// they have the same one.
const DIRECTORY_FILE = ".cedana-storage"

var directoryNames = regexp.MustCompile(`^[A-Z2-7]{8}$`) // as rand.Text makes them

// STORAGE_ANSWERS_IN is how long a checkpoint directory's check may take.
var STORAGE_ANSWERS_IN = 30 * time.Second

// checkingStorage lets one check go on at a time: of a mount that hangs, it never ends.
var checkingStorage = make(chan struct{}, 1)

// checkStorage checks that this machine can keep checkpoints in dir and get them back.
func checkStorage(dir string) types.Checks {
	return types.Checks{Name: cedana_io.STORAGE_CHECK, List: []types.Check{func(ctx context.Context) []*daemon.HealthCheckComponent {
		ctx, cancel := context.WithTimeout(ctx, STORAGE_ANSWERS_IN)
		defer cancel()
		hangs := []*daemon.HealthCheckComponent{{Name: "write", Data: dir, Errors: []string{fmt.Sprintf("it doesn't answer within %s", STORAGE_ANSWERS_IN)}}}
		select {
		case checkingStorage <- struct{}{}:
		case <-ctx.Done():
			return hangs
		}
		found := make(chan []*daemon.HealthCheckComponent, 1)
		go func() {
			defer func() { <-checkingStorage }()
			var components []*daemon.HealthCheckComponent
			if !strings.Contains(dir, "://") {
				components = append(components, checkDirectory(dir))
			}
			found <- append(components, checkRoundTrip(ctx, dir))
		}()
		select {
		case components := <-found:
			return components
		case <-ctx.Done():
			return hangs
		}
	}}}
}

// checkDirectory tells the name in a local directory's DIRECTORY_FILE, which it makes if there is none.
func checkDirectory(dir string) *daemon.HealthCheckComponent {
	c := &daemon.HealthCheckComponent{Name: cedana_io.DIRECTORY_CHECK}
	if info, err := os.Stat(dir); err != nil {
		c.Errors = []string{err.Error()}
	} else if !info.IsDir() {
		c.Errors = []string{dir + " is not a directory"}
	} else if name, err := directoryName(dir); err != nil {
		c.Warnings = []string{"it can't be told whether the other nodes have the same directory: " + err.Error()}
	} else {
		c.Data = name
	}
	return c
}

func directoryName(dir string) (string, error) {
	path := filepath.Join(dir, DIRECTORY_FILE)
	name, err := readName(path)
	if !errors.Is(err, os.ErrNotExist) {
		return name, err
	}
	// Named whole or not at all, and by the first machine that does
	name = rand.Text()[:8]
	own := path + "-" + name
	// SECURITY: users may write in the directory: a link they put there is not followed
	file, err := os.OpenFile(own, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	defer os.Remove(own)
	_, err = file.WriteString(name)
	if err := errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	if err := os.Link(own, path); err != nil && !errors.Is(err, os.ErrExist) {
		if err := os.Rename(own, path); err != nil { // a filesystem without hard links
			return "", err
		}
	}
	return readName(path)
}

func readName(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	name := make([]byte, 8)
	if _, err := io.ReadFull(file, name); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if !directoryNames.Match(name) { // a user may have written it
		return "", fmt.Errorf("%s has no name that Cedana gave", path)
	}
	return string(name), nil
}

// checkRoundTrip writes a small file in dir, reads it back and deletes it.
func checkRoundTrip(ctx context.Context, dir string) *daemon.HealthCheckComponent {
	c := &daemon.HealthCheckComponent{Name: "write", Data: dir}
	left, err := roundTrip(ctx, dir)
	if err != nil {
		c.Errors = []string{err.Error()}
	} else if left != nil {
		c.Warnings = []string{fmt.Sprintf("checkpoints can't be deleted: %v", left)}
	}
	return c
}

func roundTrip(ctx context.Context, dir string) (left, err error) {
	storage, err := storageForPath(ctx, dir)
	if err != nil {
		return nil, err
	}
	text := []byte(rand.Text())
	if !strings.HasSuffix(dir, "://") {
		dir = strings.TrimRight(dir, "/")
	}
	path := dir + "/.cedana-check-" + string(text[:12])
	file, err := storage.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { left = storage.Delete(ctx, path) }()
	_, err = file.Write(text)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	back, err := storage.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer back.Close()
	got, err := io.ReadAll(back)
	if err != nil {
		return nil, fmt.Errorf("read %s back: %w", path, err)
	}
	if !bytes.Equal(got, text) {
		return nil, fmt.Errorf("%s doesn't read back as it was written", path)
	}
	return nil, nil
}
