package utils

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/afero"
)

// OWN_TEMP_DIR_PREFIX starts the name of the directory UseOwnTempDir makes
const OWN_TEMP_DIR_PREFIX = ".cedana-"

// UseOwnTempDir makes a directory in the temporary directory and points TMPDIR at it, so the
// temporary files this process and its children make (os.TempDir, os.CreateTemp) are kept apart
// from everything else there. For a process doing one thing, like a CLI command: TMPDIR is
// process-wide. The directory gets mode perm. The returned func restores TMPDIR and removes the
// directory.
func UseOwnTempDir(perm os.FileMode) (func(), error) {
	dir, err := os.MkdirTemp("", OWN_TEMP_DIR_PREFIX)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, perm); err != nil {
		os.Remove(dir)
		return nil, err
	}
	prev, had := os.LookupEnv("TMPDIR")
	os.Setenv("TMPDIR", dir)
	return func() {
		if had {
			os.Setenv("TMPDIR", prev)
		} else {
			os.Unsetenv("TMPDIR")
		}
		os.RemoveAll(dir)
	}, nil
}

func SaveScriptToDump(script *os.File, fn string, fs ...afero.Fs) error {
	var filesystem afero.Fs

	if len(fs) > 0 {
		filesystem = fs[0]
	} else {
		filesystem = afero.NewOsFs()
	}

	contents, err := io.ReadAll(script)
	if err != nil {
		return fmt.Errorf("error reading file: %v", err)
	}

	file, err := filesystem.Create(fn)
	if err != nil {
		return fmt.Errorf("error creating file: %v", err)
	}
	defer file.Close()

	_, err = file.Write(contents)
	if err != nil {
		return fmt.Errorf("error writing script data: %v", err)
	}

	return nil
}

func LoadScriptFromDump(fn string, fs ...afero.Fs) ([]byte, error) {
	var err error
	var file afero.File

	// Open the file to read the script contents
	if len(fs) > 0 {
		file, err = fs[0].Open(fn)
	} else {
		file, err = os.Open(fn)
	}
	if err != nil {
		return nil, fmt.Errorf("error opening file: %v", err)
	}
	defer file.Close()

	// Read all contents
	contents, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("error reading script contents: %v", err)
	}

	return contents, nil
}
