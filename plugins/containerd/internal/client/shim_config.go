package client

import (
	"encoding/json"

	"github.com/cedana/cedana/pkg/config"
)

// shimConfig is the config JSON handed to the shim in the container's environment,
// which the workload can read and a later checkpoint captures. Credentials are left
// out (not blanked: the shim merges this over the host's config, so a missing key
// keeps the host's value).
func shimConfig() ([]byte, error) {
	full, err := json.Marshal(config.Global)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(full, &fields); err != nil {
		return nil, err
	}
	if connection, ok := fields["connection"].(map[string]any); ok {
		delete(connection, "auth_token")
	}
	if aws, ok := fields["aws"].(map[string]any); ok {
		delete(aws, "access_key_id")
		delete(aws, "secret_access_key")
	}
	return json.Marshal(fields)
}
