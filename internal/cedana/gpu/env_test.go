package gpu

import (
	"slices"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

func TestClientEnv(t *testing.T) {
	saved := config.Global.GPU
	t.Cleanup(func() { config.Global.GPU = saved })

	config.Global.GPU.ImageZeroCopy = true
	config.Global.GPU.ProfilingEnabled = true
	if got := ClientEnv(nil); !slices.Equal(got, []string{"CEDANA_GPU_IMAGE_ZERO_COPY=1", "CEDANA_GPU_PROFILING_ENABLED=1"}) {
		t.Errorf("on: got %v", got)
	}

	config.Global.GPU.ImageZeroCopy = false
	config.Global.GPU.ProfilingEnabled = false
	if got := ClientEnv([]string{"PATH=/bin"}); !slices.Equal(got, []string{"CEDANA_GPU_IMAGE_ZERO_COPY=0", "CEDANA_GPU_PROFILING_ENABLED=0"}) {
		t.Errorf("off: got %v", got)
	}

	// The workload's own value wins
	if got := ClientEnv([]string{"CEDANA_GPU_IMAGE_ZERO_COPY=1"}); !slices.Equal(got, []string{"CEDANA_GPU_PROFILING_ENABLED=0"}) {
		t.Errorf("workload override: got %v", got)
	}
}
