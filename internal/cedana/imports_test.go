package cedana

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The files that put a request's adapters, or a node's helper, together
var composing = []string{
	"cmd/machine.go",
	"internal/cedana/cedana.go",
	"internal/cedana/dump.go",
	"internal/cedana/freeze.go",
	"internal/cedana/manage.go",
	"internal/cedana/restore.go",
	"internal/cedana/run.go",
	"internal/cedana/server.go",
	"internal/cedana/unfreeze.go",
}

// The base never imports a plugin (see AGENTS.md).
func TestBaseImportsNoPlugin(t *testing.T) {
	const module, root = "github.com/cedana/cedana/", "../.."
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			file, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if file == "internal/cedana/gpu" {
				return filepath.SkipDir
			}
			if !strings.HasSuffix(file, ".go") {
				return nil
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, i := range parsed.Imports {
				name, _ := strconv.Unquote(i.Path.Value)
				gpu := strings.HasPrefix(name, module+"internal/cedana/gpu")
				if strings.HasPrefix(name, module+"plugins/") || gpu && !slices.Contains(composing, file) {
					t.Errorf("%s imports %s", file, name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
