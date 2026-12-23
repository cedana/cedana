package client

import (
	"encoding/json"

	"github.com/cedana/cedana/pkg/config"
)

// shimConfig is the config JSON handed to cedana-oci-runtime in the container's annotations,
// which containerd keeps and shows to whoever inspects the container. Credentials are left out
// (not blanked: cedana merges this over the host's config, so a missing key keeps the host's
// value).
func shimConfig() ([]byte, error) {
	cfg := config.Global
	// NOTE: inner cedana shares the container's stdio, so would print profiling data into it, and
	// would write the daemon's profiling JSON over the daemon's own
	cfg.Profiling.Enabled, cfg.Profiling.Path = false, ""

	full, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(full, &fields); err != nil {
		return nil, err
	}
	if aws, ok := fields["aws"].(map[string]any); ok {
		delete(aws, "access_key_id")
		delete(aws, "secret_access_key")
	}
	return json.Marshal(fields)
}
