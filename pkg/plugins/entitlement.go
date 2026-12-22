package plugins

// Plugins that Cedana Cloud's registry refuses an organization that is not entitled to them. An
// install leaves out those it can do without, the GPU plugin's, and goes on; the machine keeps note
// of them, so that its node can say why it lacks them.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cedana/cedana/pkg/utils"
)

// Kept until an install finds the plugin offered, or it is no longer asked for
var notEntitledPath = "/var/lib/cedana/plugins-not-entitled"

// NotEntitledError is why a plugin was not installed
type NotEntitledError struct{ Plugin string }

func (e *NotEntitledError) Error() string {
	return fmt.Sprintf("Plugin %s is left out: your organization is not entitled to it. "+
		"Ask Cedana (contact@cedana.ai) to enable it; the next install or upgrade then adds it.", e.Plugin)
}

// Optional is whether an install of other plugins is whole without this one
func (e *NotEntitledError) Optional() bool {
	return e.Plugin == "gpu" || e.Plugin == "gpu/tracer"
}

// NotEntitled returns the plugins the last install on this machine left out
func NotEntitled() []string {
	data, err := os.ReadFile(notEntitledPath)
	if err != nil {
		return nil
	}
	return strings.Fields(string(data))
}

// noteNotEntitled notes which of the names asked for were refused
func noteNotEntitled(asked []string, refused map[string]bool) {
	before := NotEntitled()
	var names []string
	for _, name := range before {
		if !slices.Contains(asked, name) {
			names = append(names, name)
		}
	}
	for _, name := range asked {
		if refused[name] {
			names = append(names, name)
		}
	}
	if slices.Equal(names, before) {
		return
	}
	if len(names) == 0 {
		os.Remove(notEntitledPath)
		return
	}
	err := os.MkdirAll(filepath.Dir(notEntitledPath), 0o755)
	if err == nil {
		err = os.WriteFile(notEntitledPath, []byte(strings.Join(names, "\n")+"\n"), 0o644)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: the plugins left out are not noted: %v\n", err)
	}
}

// registryError is an answer of the registry other than a 200
type registryError struct {
	status string
	body   []byte
}

func (e *registryError) Error() string {
	return utils.HTTPErrorMessage(e.status, e.body)
}

// notEntitled returns the files the registry refused because the organization is not entitled to
// them; none if it refused for any other reason.
func (e *registryError) notEntitled() []string {
	var refusal struct {
		Details []struct {
			Reason   string            `json:"reason"`
			Metadata map[string]string `json:"metadata"`
		} `json:"details"`
	}
	if json.Unmarshal(e.body, &refusal) != nil {
		return nil
	}
	for _, detail := range refusal.Details {
		if detail.Reason == "NOT_ENTITLED" {
			return strings.Split(detail.Metadata["names"], ",")
		}
	}
	return nil
}
