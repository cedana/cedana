package profiling

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Step is a part of an operation its user knows (the freeze, the upload), with when it really
// began and how long it really took. The steps are the operation's trace, its stages and part of
// its log. Steps can overlap: a plugin may dump its state while CRIU dumps the processes. The components of
// Data are finer, and are for whoever profiles cedana itself: every adapter the request went through.
type Step struct {
	Name     string    `json:"name"`
	Start    time.Time `json:"start"`
	Duration int64     `json:"duration"`
	IO       int64     `json:"io,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// The steps around the named ones: finding the container or process and reading its state, and
// what is left to do after the last.
const (
	STEP_PREPARE = "prepare"
	STEP_FINISH  = "finish"

	// Less than this after the last step is not worth a step of its own.
	STEP_FINISH_MIN = 10 * time.Millisecond
)

type recorderKey struct{}

// recorder puts the steps in the data of the operation they are of, until it ends: a step that
// ends later (an async upload) is only traced and logged.
type recorder struct {
	mu    sync.Mutex
	data  *Data
	ended bool
}

func (r *recorder) add(step Step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended {
		r.data.Steps = append(r.data.Steps, step)
	}
}

// AddStep records the step that began at start and ends now, having read or written io bytes
// (0 when not known). err is why it failed, nil if it did not.
func AddStep(ctx context.Context, name string, start time.Time, io int64, err error) {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return
	}
	r.mu.Lock()
	first := !r.ended && len(r.data.Steps) == 0
	r.mu.Unlock()
	if first {
		prepare := Step{Name: STEP_PREPARE, Start: r.data.Start, Duration: start.Sub(r.data.Start).Nanoseconds()}
		r.add(prepare)
		prepare.export(ctx, own())
	}
	step := Step{Name: name, Start: start, Duration: time.Since(start).Nanoseconds(), IO: io}
	if err != nil {
		step.Error = err.Error()
	}
	r.add(step)
	step.export(ctx, own())
}

// end closes the operation's steps, in the order they began.
func (r *recorder) end(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return
	}
	r.ended = true
	if len(r.data.Steps) == 0 {
		return
	}
	last := lastEnd(r.data.Steps)
	if left := time.Since(last); left > STEP_FINISH_MIN {
		finish := Step{Name: STEP_FINISH, Start: last, Duration: left.Nanoseconds()}
		r.data.Steps = append(r.data.Steps, finish)
		finish.export(ctx, own())
	}
	slices.SortStableFunc(r.data.Steps, func(a, b Step) int { return a.Start.Compare(b.Start) })
}

func lastEnd(steps []Step) (last time.Time) {
	for _, s := range steps {
		if end := s.Start.Add(time.Duration(s.Duration)); end.After(last) {
			last = end
		}
	}
	return last
}

func own() trace.Tracer { return otel.Tracer(metrics.TRACER_NAME) }

// export sends the step to the operation's trace and log.
func (s Step) export(ctx context.Context, tracer trace.Tracer) {
	took := time.Duration(s.Duration)
	_, span := tracer.Start(ctx, s.Name, trace.WithTimestamp(s.Start))
	event, what := log.Ctx(ctx).Info(), fmt.Sprintf("%s took %s", s.Name, took.Round(10*time.Microsecond))
	if s.IO > 0 {
		span.SetAttributes(attribute.Int64("bytes", s.IO))
		what += ", " + utils.SizeStr(s.IO)
	}
	if s.Error != "" {
		span.SetStatus(codes.Error, s.Error)
		event, what = log.Ctx(ctx).Warn().Str("error", s.Error), fmt.Sprintf("%s failed after %s", s.Name, took.Round(10*time.Microsecond))
	}
	span.End(trace.WithTimestamp(s.Start.Add(took)))
	event.Str("step", s.Name).Msg(what)
}

// Export sends the trace and the log of an operation from its data, as the service that ran it, for a
// process that had nowhere to send them (cedana inside a job).
func Export(ctx context.Context, service string, data *Data, attributes ...attribute.KeyValue) {
	tracer := metrics.ServiceTracer(service)
	ctx = log.Ctx(ctx).With().Str(logging.SERVICE_FIELD, service).Logger().WithContext(ctx)
	ctx, span := tracer.Start(ctx, data.Name, trace.WithTimestamp(data.Start), trace.WithAttributes(attributes...))
	for _, step := range data.Steps {
		step.export(ctx, tracer)
	}
	span.End(trace.WithTimestamp(lastEnd(data.Steps)))
}
