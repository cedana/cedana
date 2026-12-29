package profiling

import (
	"context"
	"io"
	"time"

	"github.com/cedana/cedana/pkg/keys"
	"github.com/rs/zerolog/log"
)

// TODO: Add data to OTel meter as well

// commonWrapper holds common profiling data for all io wrappers.
type commonWrapper struct {
	data  *Data
	start func()
	end   func(n *int)
}

type readWriteCloser struct {
	commonWrapper
	w io.ReadWriteCloser
}

func (sw *readWriteCloser) Write(p []byte) (n int, err error) {
	sw.start()
	defer sw.end(&n)
	return sw.w.Write(p)
}

func (sw *readWriteCloser) Read(p []byte) (n int, err error) {
	sw.start()
	defer sw.end(&n)
	return sw.w.Read(p)
}

func (sw *readWriteCloser) Close() error {
	return sw.w.Close()
}

type readCloser struct {
	commonWrapper
	rc io.ReadCloser
}

func (prc *readCloser) Read(p []byte) (n int, err error) {
	prc.start()
	defer prc.end(&n)
	return prc.rc.Read(p)
}

func (prc *readCloser) Close() error {
	return prc.rc.Close()
}

type writeCloser struct {
	commonWrapper
	wc io.WriteCloser
}

func (pwc *writeCloser) Write(p []byte) (n int, err error) {
	pwc.start()
	defer pwc.end(&n)
	return pwc.wc.Write(p)
}

func (pwc *writeCloser) Close() error {
	return pwc.wc.Close()
}

// IORedundantComponent is same as IOComponent but marks the component as redundant.
// Redundant components are not counted towards their parent's duration or I/O.
func IORedundantComponent[T any](ctx context.Context, w T, f ...any) T {
	var data *Data
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return w
	}

	component := data.add(&Data{Name: getName(f...), Redundant: true})

	var beginning time.Time

	start := func() {
		beginning = time.Now()
	}

	end := func(n *int) {
		tree.Lock()
		defer tree.Unlock()
		component.Duration += time.Since(beginning).Nanoseconds()
		component.IO += int64(*n)
	}

	common := commonWrapper{
		data:  component,
		start: start,
		end:   end,
	}

	switch v := any(w).(type) {
	case io.ReadWriteCloser:
		return any(&readWriteCloser{commonWrapper: common, w: v}).(T)
	case io.ReadCloser:
		return any(&readCloser{commonWrapper: common, rc: v}).(T)
	case io.WriteCloser:
		return any(&writeCloser{commonWrapper: common, wc: v}).(T)
	default:
		log.Trace().Str("in", component.Name).Msgf("unsupported io type %T", w)
		return w
	}
}

// IOCategory wraps an io.ReadCloser, io.WriteCloser, or io.ReadWriteCloser
// to profile its I/O operations under a specific category in the profiling data of the current context.
// The returned type will be the same as the input type.
func IOCategory[T any](ctx context.Context, w T, category string, f ...any) T {
	var data *Data
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return w
	}

	categoryComponent, childComponent := data.addToCategory(category, &Data{Name: getName(f...)})

	var beginning time.Time

	start := func() {
		beginning = time.Now()
	}

	end := func(n *int) {
		duration := time.Since(beginning)
		tree.Lock()
		defer tree.Unlock()
		categoryComponent.Duration += duration.Nanoseconds()
		childComponent.Duration += duration.Nanoseconds()
		childComponent.IO += int64(*n)
	}

	common := commonWrapper{
		data:  childComponent,
		start: start,
		end:   end,
	}

	switch v := any(w).(type) {
	case io.ReadWriteCloser:
		return any(&readWriteCloser{commonWrapper: common, w: v}).(T)
	case io.ReadCloser:
		return any(&readCloser{commonWrapper: common, rc: v}).(T)
	case io.WriteCloser:
		return any(&writeCloser{commonWrapper: common, wc: v}).(T)
	default:
		log.Trace().Str("in", category).Msgf("unsupported io type %T", w)
		return w
	}
}

// IOParallelCategory is same as IOCategory but marks the component as parallel.
// Parallel components' durations are not counted towards their parent's duration.
// However, their I/O is still counted towards total.
func IOParallelCategory[T any](ctx context.Context, w T, category string, f ...any) T {
	var data *Data
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return w
	}

	_, childComponent := data.addToCategory(category, &Data{Name: getName(f...), Parallel: true})

	var beginning time.Time

	start := func() {
		beginning = time.Now()
	}

	end := func(n *int) {
		tree.Lock()
		defer tree.Unlock()
		// Don't count parallel durations towards the category total
		childComponent.Duration = time.Since(beginning).Nanoseconds()
		childComponent.IO += int64(*n)
	}

	common := commonWrapper{
		data:  childComponent,
		start: start,
		end:   end,
	}

	switch v := any(w).(type) {
	case io.ReadWriteCloser:
		return any(&readWriteCloser{commonWrapper: common, w: v}).(T)
	case io.ReadCloser:
		return any(&readCloser{commonWrapper: common, rc: v}).(T)
	case io.WriteCloser:
		return any(&writeCloser{commonWrapper: common, wc: v}).(T)
	default:
		log.Trace().Str("in", category).Msgf("unsupported io type %T", w)
		return w
	}
}

// AddIO adds n bytes to the IO metric in the profiling data stored in the context.
func AddIO(ctx context.Context, n int64) {
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return
	}
	tree.Lock()
	defer tree.Unlock()
	data.IO += n
}

// MarkRedundant marks the current profiling component as display-only for totals.
func MarkRedundant(ctx context.Context) {
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return
	}
	tree.Lock()
	defer tree.Unlock()
	data.Redundant = true
}

// MarkIORedundant marks only the current profiling component's I/O as display-only for totals.
func MarkIORedundant(ctx context.Context) {
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return
	}
	tree.Lock()
	defer tree.Unlock()
	data.IORedundant = true
}
