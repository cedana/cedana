package plugins

// A workload holds the files of some plugins (Plugin.Held) for as long as it runs, and restoring its
// checkpoints takes the very same files. So each build of such a plugin has a directory of its own,
// which stays when another is installed. The usual paths are links to the installed build's files,
// for whatever knows no builds; workloads are given the paths in the build's directory.
//
// A build is named by its files, not its version: two builds of a branch can have the same one.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/door"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/cedana/cedana/pkg/version"
	"golang.org/x/sys/unix"
)

const (
	BUILDS_DIR = "cedana" // in LibDir
	NEW_BUILD  = ".new-"  // start of the name of a build's directory until it is whole

	// Locked for reading by whoever uses the build, and for writing to delete it. Its modification
	// time is when the build stopped being the installed one. A build without it is never deleted:
	// it was installed before builds were kept, and what runs with it holds no lock.
	BUILD_LOCK = ".lock"

	// How long a replaced build stays when nothing runs with it, for the checkpoints that need it.
	// After that, a restore downloads it.
	BUILD_KEPT = 30 * 24 * time.Hour

	BUILD_DOWNLOAD_TIMEOUT = 5 * time.Minute
)

func (p *Plugin) files() []Binary { return slices.Concat(p.Libraries, p.Binaries) }
func (p *Plugin) paths() []string { return slices.Concat(p.LibraryPaths(), p.BinaryPaths()) }

// Build is the name of the build the plugin's files are, "" if they are not all there.
func (p *Plugin) Build() string {
	for _, file := range p.files() {
		if file.Checksum == "" {
			return ""
		}
	}
	return buildName(p.Checksum())
}

// buildName makes the name of a directory of the joined checksums of a plugin's files (base64).
func buildName(checksum string) string {
	return strings.NewReplacer("/", "_", "+", "-", "=", "").Replace(checksum)
}

func (p *Plugin) buildDir(build string) string {
	return filepath.Join(LibDir, BUILDS_DIR, p.Name, build)
}

// at returns the plugin with its files in dir.
func (p Plugin) at(dir string) *Plugin {
	p = p.clone()
	for i := range p.Libraries {
		p.Libraries[i].InstallDir = dir
	}
	for i := range p.Binaries {
		p.Binaries[i].InstallDir = dir
	}
	return &p
}

// inBuild returns the installed plugin with the paths of its files in its build's directory, and
// whether they are linked to there. If not, it is p.
func (p *Plugin) inBuild() (*Plugin, bool) {
	build := p.Build()
	if !p.Held || build == "" {
		return p, false
	}
	in := p.at(p.buildDir(build))
	linked := in.paths()
	for i, path := range p.paths() {
		if !sameFile(path, linked[i]) {
			return p, false
		}
	}
	return in, true
}

func sameFile(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return errX == nil && errY == nil && os.SameFile(x, y)
}

// buildDirs are the names of the directories of the plugin's builds: each build's name, and one
// with a suffix for files moved there that the build had already (see keepInstalled).
func (p *Plugin) buildDirs() (names []string) {
	entries, _ := os.ReadDir(p.buildDir(""))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			names = append(names, entry.Name())
		}
	}
	return names
}

// Builds are the names of the plugin's builds on this machine, the installed one's too.
func (p *Plugin) Builds() []string {
	var builds []string
	if installed := p.Build(); installed != "" {
		builds = append(builds, installed)
	}
	for _, name := range p.buildDirs() {
		build, _, _ := strings.Cut(name, ".")
		builds = append(builds, build)
	}
	slices.Sort(builds)
	return slices.Compact(builds)
}

// Kept returns a plugin's build that has a directory on this machine, nil if there is none or it
// isn't whole.
func Kept(name, build string) *Plugin {
	i := slices.IndexFunc(Registry, func(p Plugin) bool { return p.Name == name && p.Held })
	if i < 0 || build == "" || strings.HasPrefix(build, ".") || strings.Contains(build, "/") {
		return nil
	}
	p := Registry[i].at(Registry[i].buildDir(build))
	if p.SyncInstalled(); p.Build() != build {
		return nil
	}
	return p
}

// BuildOf returns the build that the program at path (/proc/<pid>/exe) is of: p, the installed
// one, or one kept. nil if this machine doesn't have it anymore.
func (p *Plugin) BuildOf(path string) *Plugin {
	// By the file, as its path is another one once it was moved to a build's directory
	of := func(p *Plugin) bool {
		return slices.ContainsFunc(p.BinaryPaths(), func(binary string) bool { return sameFile(binary, path) })
	}
	if of(p) {
		return p
	}
	for _, name := range p.buildDirs() {
		if build := p.at(p.buildDir(name)); of(build) {
			build.SyncInstalled()
			return build
		}
	}
	return nil
}

// Use returns the build a checkpoint names, or one of its version for a checkpoint from before
// builds were named. p is the installed one. A build this machine doesn't have is downloaded. It
// isn't deleted until release is called.
func (p *Plugin) Use(version, build string) (used *Plugin, release func(), err error) {
	if (build != "" && build == p.Build()) || (build == "" && (version == "" || version == p.Version)) {
		return p, func() {}, nil
	}
	kept := func() bool {
		builds := []string{build}
		if build == "" {
			builds = p.Builds()
		}
		for _, name := range builds {
			held := HoldBuild(p.buildDir(name))
			if used = Kept(p.Name, name); used != nil && (build != "" || used.Version == version) {
				release = func() { held.Close() }
				return true
			}
			held.Close()
		}
		return false
	}
	if kept() {
		return used, release, nil
	}
	err = p.download(version, build)
	if err == nil && !kept() {
		err = errors.New("it is gone right after its download")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("needs the %s plugin %s (build %s), which this machine doesn't have and can't download: %w", p.Name, version, build, err)
	}
	return used, release, nil
}

// HoldBuild keeps the build in dir from being deleted for as long as the file it returns is open,
// also in a process that inherits it. nil for a build that is never deleted.
func HoldBuild(dir string) *os.File {
	file, err := os.Open(filepath.Join(dir, BUILD_LOCK))
	if err != nil {
		return nil
	}
	if err := lockBuild(file, unix.F_RDLCK, unix.F_OFD_SETLKW); err != nil {
		file.Close()
		return nil // no locks on this filesystem, and deleting takes one
	}
	return file
}

// lockBuild takes a lock that lives with the open file, whoever has it.
func lockBuild(file *os.File, kind int16, wait int) error {
	for {
		err := unix.FcntlFlock(file.Fd(), wait, &unix.Flock_t{Type: kind})
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// installBuild makes the build whose files are in srcDir the installed one, and deletes those
// nothing needs anymore.
func (p *Plugin) installBuild(srcDir string) error {
	if err := p.keepInstalled(); err != nil {
		return err
	}
	dir, err := p.newBuild()
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for i, file := range p.files() {
		path := filepath.Join(dir, file.Name)
		if err := utils.CopyFile(filepath.Join(srcDir, file.Name), path); err != nil {
			return err
		}
		// The same wherever a build comes from: CRIU restores a file only with the mode it had
		perms := os.FileMode(LIBRARY_PERMS)
		if i >= len(p.Libraries) {
			perms = BINARY_PERMS
		}
		if err := os.Chmod(path, perms); err != nil {
			return err
		}
	}
	build, err := p.keep(dir)
	if err != nil {
		return err
	}
	if err := p.link(build); err != nil {
		return err
	}
	for _, old := range p.buildDirs() {
		info, err := os.Stat(filepath.Join(p.buildDir(old), BUILD_LOCK))
		if old != build && err == nil && time.Since(info.ModTime()) > BUILD_KEPT {
			deleteBuild(p.buildDir(old)) // fails for one in use: a later install deletes it
		}
	}
	return nil
}

// keepInstalled gives the installed files their build's directory, if they have none. They are
// moved into it: containers that run with them have them mounted, and a mount follows its file.
func (p *Plugin) keepInstalled() error {
	installed := p.clone()
	installed.SyncInstalled()
	build := installed.Build()
	if build == "" {
		return nil
	}
	if _, has := installed.inBuild(); has {
		now := time.Now() // it is installed until now, at least
		err := os.Chtimes(filepath.Join(p.buildDir(build), BUILD_LOCK), now, now)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	dir, err := p.newBuild()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, BUILD_LOCK)); err != nil {
		return err
	}
	// Whatever fails from here on, dir stays: workloads may run with what is in it
	for _, path := range installed.paths() {
		to := filepath.Join(dir, filepath.Base(path))
		err := os.Rename(path, to)
		if errors.Is(err, unix.EXDEV) {
			err = utils.CopyFile(path, to)
		}
		if err != nil {
			return err
		}
	}
	placed, err := p.place(dir, build)
	if err == nil && !placed {
		// They came by other means than an install by this cedana, an older one's after a rollback for
		// example, and are not the files of the build's directory. Workloads may run with either.
		err = os.Rename(dir, p.buildDir(build)+"."+strings.TrimPrefix(filepath.Base(dir), NEW_BUILD))
	}
	if err != nil {
		return err
	}
	return p.link(build)
}

// newBuild makes a directory to put a build's files in, for keep.
func (p *Plugin) newBuild() (string, error) {
	if err := os.MkdirAll(p.buildDir(""), 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(p.buildDir(""), NEW_BUILD)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(dir, BUILD_LOCK), nil, 0o644); err == nil {
		err = os.Chmod(dir, 0o755)
	}
	if err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	return dir, nil
}

// keep gives the files in dir the directory of the build they are, and returns its name.
func (p *Plugin) keep(dir string) (string, error) {
	in := p.at(dir)
	in.syncChecksums()
	build := in.Build()
	if build == "" {
		return "", fmt.Errorf("not every file of the %s plugin is in %s", p.Name, dir)
	}
	_, err := p.place(dir, build)
	return build, err
}

// place moves dir to the build's directory, unless there is one already.
func (p *Plugin) place(dir, build string) (placed bool, err error) {
	to := p.buildDir(build)
	err = os.Rename(dir, to)
	if errors.Is(err, fs.ErrExist) {
		if Kept(p.Name, build) != nil {
			return false, nil
		}
		// Damaged, by a machine that went down while it was written
		if err = os.RemoveAll(to); err == nil {
			err = os.Rename(dir, to)
		}
	}
	return err == nil, err
}

// link makes the build the installed one.
func (p *Plugin) link(build string) error {
	from := p.at(p.buildDir(build)).paths()
	for i, path := range p.paths() {
		tmp := path + ".new"
		os.Remove(tmp)
		if os.Link(from[i], tmp) != nil { // on another filesystem, or one without hard links
			if err := os.Symlink(from[i], tmp); err != nil {
				return err
			}
		}
		err := os.Rename(tmp, path)
		os.Remove(tmp) // still there when both were the same file already
		if err != nil {
			return err
		}
	}
	return nil
}

func deleteBuild(dir string) error {
	file, err := os.OpenFile(filepath.Join(dir, BUILD_LOCK), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := lockBuild(file, unix.F_WRLCK, unix.F_OFD_SETLK); err != nil {
		return err
	}
	// Gone at once: whoever waits for the lock then finds no build, rather than half of one
	gone := filepath.Join(filepath.Dir(dir), ".old-"+filepath.Base(dir))
	if err := os.Rename(dir, gone); err != nil {
		return err
	}
	return os.RemoveAll(gone)
}

// download gets the build from the registry, or, when build is "", the one of the version.
func (p *Plugin) download(of, build string) error {
	dir, err := p.newBuild()
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	m := &RegistryManager{
		client:      &http.Client{Transport: door.Transport, Timeout: BUILD_DOWNLOAD_TIMEOUT},
		release:     version.GetVersion(),
		builds:      config.Global.Plugins.Builds,
		arch:        runtime.GOARCH,
		downloadDir: dir,
	}
	offered, err := m.offered(p, of)
	switch {
	case err != nil:
		return reason(err)
	case offered == "":
		return errors.New("the registry doesn't have it")
	case build != "" && offered != build:
		return fmt.Errorf("the registry has another build of that version (%s)", offered)
	}
	for _, file := range p.Libraries {
		if err := m.downloadBinary(file.Name, LIBRARY_PERMS); err != nil {
			return err
		}
	}
	for _, file := range p.Binaries {
		if err := m.downloadBinary(file.Name, BINARY_PERMS); err != nil {
			return err
		}
	}
	_, err = p.keep(dir)
	return err
}

// offered returns the build the registry has of the plugin at a version, "" for none.
func (m *RegistryManager) offered(p *Plugin, version string) (string, error) {
	query := url.Values{"release": {m.release}, "arch": {m.arch}, "build": {m.builds}}
	for _, file := range p.files() {
		query.Add("names", file.Name+"@"+version)
	}
	resp, err := m.get("/v1/registry/binaries?" + query.Encode())
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Binaries []registryBinary `json:"binaries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	m.files = make(map[string]registryBinary)
	for _, file := range res.Binaries {
		m.files[file.Name] = file
	}
	var checksum strings.Builder
	for _, file := range p.files() {
		if m.files[file.Name].Checksum == "" {
			return "", nil
		}
		checksum.WriteString(m.files[file.Name].Checksum)
	}
	return buildName(checksum.String()), nil
}
