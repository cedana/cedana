package profiling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// The steps are the trace: no span for a component or a read, each step in its real time, and what
// came before the first and after the last. They are in the data and the log as well.
func TestSteps(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := otel.GetTracerProvider()
	defer otel.SetTracerProvider(provider)
	otel.SetTracerProvider(trace.NewTracerProvider(trace.WithSpanProcessor(spans)))
	var out bytes.Buffer
	logger := zerolog.New(&out)

	ctx, end := StartTiming(logger.WithContext(context.Background()), "dump")
	component, endComponent := StartTimingComponent(ctx, "pkg.Validate.func1")
	time.Sleep(5 * time.Millisecond)
	freeze := time.Now()
	parallel := time.Now()
	time.Sleep(5 * time.Millisecond)
	AddStep(component, "freeze", freeze, 0, nil)
	AddStep(component, "gpu dump", parallel, 2048, nil)
	write := time.Now()
	AddStep(ctx, "storage write", write, 0, errors.New("no space"))
	endComponent()
	time.Sleep(2 * STEP_FINISH_MIN)
	end()
	end()                                             // once
	AddStep(ctx, "storage write", time.Now(), 0, nil) // an async upload: no longer in the data

	data := ctx.Value(recorderKey{}).(*recorder).data
	var names []string
	for _, s := range data.Steps {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "prepare,freeze,gpu dump,storage write,finish" {
		t.Fatalf("steps = %s", got)
	}
	if p := data.Steps[0]; !p.Start.Equal(data.Start) || p.Start.Add(time.Duration(p.Duration)).Sub(freeze).Abs() > time.Microsecond {
		t.Errorf("prepare is not all that came before the first step: %+v", p)
	}
	if s := data.Steps[2]; s.IO != 2048 || time.Duration(s.Duration) < 5*time.Millisecond {
		t.Errorf("gpu dump = %+v", s)
	}
	if data.Steps[3].Error != "no space" {
		t.Errorf("a failed step does not say why: %+v", data.Steps[3])
	}

	root := ""
	names = nil
	for _, s := range spans.Ended() {
		if s.Name() == "dump" {
			root = s.SpanContext().SpanID().String()
		}
		names = append(names, s.Name())
	}
	if got := strings.Join(names, ","); got != "prepare,freeze,gpu dump,storage write,finish,dump,storage write" {
		t.Errorf("spans = %s", got)
	}
	for _, s := range spans.Ended() {
		if s.Name() != "dump" && s.Parent().SpanID().String() != root {
			t.Errorf("%s is not of the operation's trace", s.Name())
		}
		if s.Name() == "freeze" && !s.StartTime().Equal(freeze) {
			t.Errorf("freeze starts at %s, not %s", s.StartTime(), freeze)
		}
	}
	for _, line := range []string{"freeze took ", "gpu dump took ", "2 KiB", "storage write failed after "} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("the log lacks %q: %s", line, out.String())
		}
	}

	// It survives being sent, and is exported from where it arrives the same way
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	received := &Data{}
	if err := json.Unmarshal(raw, received); err != nil {
		t.Fatal(err)
	}
	before := len(spans.Ended())
	Export(logger.WithContext(context.Background()), "cedana", received)
	if got := len(spans.Ended()) - before; got != 6 {
		t.Errorf("exported %d spans, want the operation and its 5 steps", got)
	}
}

// A call that is no operation has no steps: neither has its profile a "prepare".
func TestNoSteps(t *testing.T) {
	ctx, end := StartTiming(context.Background(), "list")
	end()
	if steps := ctx.Value(recorderKey{}).(*recorder).data.Steps; len(steps) != 0 {
		t.Errorf("steps = %v", steps)
	}
}
