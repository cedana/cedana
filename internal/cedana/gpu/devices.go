package gpu

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
)

// Devices lists the GPUs nvidia-smi shows; none on a node without it.
func Devices(ctx context.Context) ([]*apiv1.Gpu, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total,uuid", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	return parseGPUs(string(out)), nil
}

// parseGPUs reads nvidia-smi's "name, MiB, uuid" lines. One without a memory size is left out: the
// spoke then counts the node as unmetered instead of metering it as nothing.
func parseGPUs(out string) (gpus []*apiv1.Gpu) {
	for line := range strings.Lines(out) {
		f := strings.Split(line, ",")
		if len(f) != 3 {
			continue
		}
		mib, err := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64)
		if err != nil || mib <= 0 {
			continue
		}
		gpus = append(gpus, apiv1.Gpu_builder{Model: strings.TrimSpace(f[0]), MemoryBytes: mib << 20, Uuid: strings.TrimSpace(f[2])}.Build())
	}
	return gpus
}
