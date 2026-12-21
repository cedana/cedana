package propagator

import (
	"context"
	"errors"
	"net/http"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/types"
)

func CheckConfig() types.Check {
	return func(ctx context.Context) []*daemon.HealthCheckComponent {
		components := []*daemon.HealthCheckComponent{}

		if config.Global.Connection.URL == "" {
			components = append(components, &daemon.HealthCheckComponent{
				Name:   "URL",
				Data:   "not set",
				Errors: []string{"Cedana URL is not set in the configuration"},
			})
		} else {
			components = append(components, &daemon.HealthCheckComponent{
				Name: "URL",
				Data: config.Global.Connection.URL,
			})
		}

		// Any route tells whether the token is accepted
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.Global.Connection.URL+"/v1/storage/files?path=/", nil)
		if err == nil {
			err = (&Storage{config.Global.Connection}).do(req, nil)
		}
		switch {
		case err == nil:
			components = append(components, &daemon.HealthCheckComponent{
				Name: "auth token",
				Data: "valid",
			})
		case errors.As(err, new(transient)):
			// Storage did not answer, so the token was not checked
			components = append(components, &daemon.HealthCheckComponent{
				Name:   "auth token",
				Data:   "unchecked",
				Errors: []string{"storage is unreachable: " + err.Error()},
			})
		default:
			components = append(components, &daemon.HealthCheckComponent{
				Name:   "auth token",
				Data:   "invalid",
				Errors: []string{err.Error()},
			})
		}

		return components
	}
}
