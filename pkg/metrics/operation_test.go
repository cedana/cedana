package metrics

import (
	"bytes"
	"context"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/metadata"
)

// A call made for an operation names it, and the daemon's spans for the call carry it.
func TestOperationMetadata(t *testing.T) {
	out, _ := metadata.FromOutgoingContext(WithOperation(context.Background(), "op-1"))
	got := OperationOf(metadata.NewIncomingContext(context.Background(), out))
	if len(got) != 1 || string(got[0].Key) != OPERATION_ATTRIBUTE || got[0].Value.AsString() != "op-1" {
		t.Errorf("attributes = %v", got)
	}
	if _, named := metadata.FromOutgoingContext(WithOperation(context.Background(), "")); named {
		t.Error("an empty operation is named")
	}
	if got := OperationOf(context.Background()); got != nil {
		t.Errorf("a call without one: %v", got)
	}
	// A process run for an operation names it without being told per call.
	t.Setenv(OPERATION_ENV, "op-2")
	if got := OperationOf(context.Background()); len(got) != 1 || got[0].Value.AsString() != "op-2" {
		t.Errorf("from the environment: %v", got)
	}
}

// What a call that names its operation logs names it too, as long as it uses the context's logger;
// another call's lines at the same time do not.
func TestUnaryOperation(t *testing.T) {
	var out bytes.Buffer
	defer func(l zerolog.Logger) { log.Logger = l }(log.Logger)
	log.Logger = zerolog.New(&out)
	call := func(ctx context.Context) {
		UnaryOperation()(ctx, nil, nil, func(ctx context.Context, _ any) (any, error) {
			log.Ctx(ctx).Info().Msg("dumping")
			return nil, nil
		})
	}
	call(metadata.NewIncomingContext(context.Background(), metadata.Pairs(OPERATION_KEY, "op-1", TASK_KEY, "uid/main")))
	call(context.Background())
	if want := `{"level":"info","operation_id":"op-1","task":"uid/main","message":"dumping"}` + "\n" + `{"level":"info","message":"dumping"}` + "\n"; out.String() != want {
		t.Errorf("logged %s, want %s", out.String(), want)
	}
}
