package gpu

import "testing"

func TestParseGPUs(t *testing.T) {
	got := parseGPUs("NVIDIA A10G, 23028, GPU-a\nNVIDIA A10G, [N/A], GPU-b\nNo devices were found\n")
	if len(got) != 1 || got[0].GetModel() != "NVIDIA A10G" || got[0].GetMemoryBytes() != 23028<<20 || got[0].GetUuid() != "GPU-a" {
		t.Errorf("parseGPUs = %v", got)
	}
}
