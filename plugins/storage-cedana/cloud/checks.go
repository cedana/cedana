package cloud

import (
	"context"
	"errors"
	"net/http"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/door"
	"github.com/cedana/cedana/pkg/types"
)

func CheckConfig() types.Check {
	return func(ctx context.Context) []*daemon.HealthCheckComponent {
		// Any route tells whether storage answers this node
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, door.URL+"/v1/storage/files?path=/", nil)
		if err == nil {
			err = (&Storage{}).do(req, nil)
		}
		component := &daemon.HealthCheckComponent{Name: "access", Data: "ok"}
		switch {
		case err == nil:
		case errors.As(err, new(transient)):
			component.Data, component.Errors = "unreachable", []string{"storage is not reached through this node's helper: " + err.Error()}
		default:
			component.Data, component.Errors = "refused", []string{err.Error()}
		}
		return []*daemon.HealthCheckComponent{component}
	}
}
