package profiling

import (
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cedana/cedana/pkg/keys"
)

// TestStreamsShareTheTree: each stream of a checkpoint adds itself to the request's data at once.
func TestStreamsShareTheTree(t *testing.T) {
	const streams = 64
	data := &Data{}
	ctx := context.WithValue(t.Context(), keys.PROFILING_CONTEXT_KEY, data)
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() {
			r := IOParallelCategory(ctx, io.NopCloser(strings.NewReader("data")), "storage", strconv.Itoa(i))
			_, _ = io.ReadAll(r)
			_, end := StartTimingCategory(ctx, "storage", strconv.Itoa(i))
			end()
			AddIO(ctx, 4)
		})
	}
	wg.Wait()
	if len(data.Components) != 1 || len(data.Components[0].Components) != 2*streams || data.IO != 4*streams {
		t.Errorf("%d categories, %d components, %d bytes", len(data.Components), len(data.Components[0].Components), data.IO)
	}
}
