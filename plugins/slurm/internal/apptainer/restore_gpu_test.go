package apptainer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
)

func TestResolveRestoreGPUFromContext(t *testing.T) {
	t.Setenv("CEDANA_GPU_ID", "")
	t.Setenv("CEDANA_GPU_LOG_DIR", "")

	tmp := t.TempDir()
	origLogDir := config.Global.GPU.LogDir
	config.Global.GPU.LogDir = tmp
	t.Cleanup(func() { config.Global.GPU.LogDir = origLogDir })

	ctx := context.WithValue(context.Background(), keys.GPU_ID_CONTEXT_KEY, "new-gpu-id")
	cfg := resolveRestoreGPU(ctx, nil)
	if cfg.ID != "new-gpu-id" {
		t.Fatalf("ID = %q, want new-gpu-id", cfg.ID)
	}
	wantDir := filepath.Join(tmp, "cedana-gpu.new-gpu-id")
	if cfg.LogDir != wantDir {
		t.Fatalf("LogDir = %q, want %q", cfg.LogDir, wantDir)
	}

	explicitDir := filepath.Join(tmp, "explicit-dir")
	ctx = context.WithValue(ctx, keys.GPU_LOG_DIR_CONTEXT_KEY, explicitDir)
	cfg = resolveRestoreGPU(ctx, nil)
	if cfg.LogDir != explicitDir {
		t.Fatalf("LogDir with explicit ctx = %q, want %q", cfg.LogDir, explicitDir)
	}
}

func TestAppendRestoreGPUBindsAndSanitizeEnv(t *testing.T) {
	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "cedana-gpu.new-id")
	pluginDir := filepath.Join(tmp, "plugins")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	libPath := filepath.Join(pluginDir, "libcedana-gpu.so")
	if err := os.WriteFile(libPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := restoreGPUConfig{
		ID:            "new-id",
		LogDir:        logDir,
		PluginLibPath: libPath,
	}

	args := appendRestoreGPUBinds([]string{"--nv", "--contain"}, cfg, true)
	if !slices.Contains(args, logDir+":"+logDir) {
		t.Fatalf("missing logDir bind in %v", args)
	}
	if !slices.Contains(args, pluginDir+":"+pluginDir+":ro") {
		t.Fatalf("missing pluginDir :ro bind in %v", args)
	}
	if !slices.Contains(args, "/dev/shm:/cedana-host-shm") {
		t.Fatalf("missing --contain /dev/shm bind in %v", args)
	}
	if target, err := os.Readlink(filepath.Join(logDir, "libcuda.so.1")); err != nil || target != libPath {
		t.Fatalf("libcuda.so.1 symlink = (%q, %v), want %q", target, err, libPath)
	}

	// Ensure pluginDir :ro bind is still emitted even if logDir does not exist yet.
	argsNoLog := appendRestoreGPUBinds([]string{"--nv"}, restoreGPUConfig{PluginLibPath: libPath}, false)
	if !slices.Contains(argsNoLog, pluginDir+":"+pluginDir+":ro") {
		t.Fatalf("missing pluginDir :ro bind without logDir: %v", argsNoLog)
	}
	if slices.Contains(argsNoLog, "/dev/shm:/cedana-host-shm") {
		t.Fatalf("unexpected /dev/shm bind without --contain: %v", argsNoLog)
	}

	savedEnv := []string{
		"PATH=/usr/bin",
		"LD_PRELOAD=/usr/libexec/cedana/libcedana-apptainer.so",
		"CEDANA_GPU_ID=old-id",
		"CEDANA_GPU_LOG_DIR=/tmp/cedana-gpu.old-id",
		"APPTAINERENV_CEDANA_GPU_ID=old-id",
		"APPTAINERENV_CEDANA_GPU_LOG_DIR=/tmp/cedana-gpu.old-id",
		"APPTAINERENV_LD_PRELOAD=/tmp/cedana-gpu.old-id/libcuda.so.1",
	}
	env := sanitizeHolderEnv(savedEnv, true, cfg, true)
	for _, want := range []string{
		"PATH=/usr/bin",
		"CEDANA_GPU_ID=new-id",
		"APPTAINERENV_CEDANA_GPU_ID=new-id",
		"CEDANA_GPU_LOG_DIR=" + logDir,
		"APPTAINERENV_CEDANA_GPU_LOG_DIR=" + logDir,
		"APPTAINERENV_LD_PRELOAD=" + filepath.Join(logDir, "libcuda.so.1"),
		"APPTAINERENV_CEDANA_GPU_SHM_DIR=/cedana-host-shm",
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("missing %q in sanitized env %v", want, env)
		}
	}
	for _, unwanted := range []string{
		"CEDANA_GPU_ID=old-id",
		"APPTAINERENV_CEDANA_GPU_ID=old-id",
		"LD_PRELOAD=/usr/libexec/cedana/libcedana-apptainer.so",
	} {
		if slices.Contains(env, unwanted) {
			t.Fatalf("unexpected %q in sanitized env %v", unwanted, env)
		}
	}
}

func TestHasContainFlag(t *testing.T) {
	cases := []struct {
		args []string
		env  []string
		want bool
	}{
		{[]string{"--nv"}, nil, false},
		{[]string{"--nv", "--contain"}, nil, true},
		{[]string{"--nv", "--containall"}, nil, true},
		{[]string{"--nv", "-c"}, nil, true},
		{[]string{"--nv", "-C"}, nil, true},
		{[]string{"--nv", "-pc"}, nil, true},
		{[]string{"--nv", "-B/tmp/c:/c"}, nil, false},
		{[]string{"--contain=true"}, nil, true},
		{[]string{"--containall=1"}, nil, true},
		{[]string{"--contain=false"}, nil, false},
		{nil, []string{"APPTAINER_CONTAIN=1"}, true},
		{nil, []string{"SINGULARITY_CONTAINALL=true"}, true},
		{nil, []string{"APPTAINER_CONTAIN=0"}, false},
		{[]string{"--contain=false"}, []string{"APPTAINER_CONTAIN=1"}, false},
		{[]string{"--contain=false"}, []string{"APPTAINER_CONTAINALL=1"}, true},
	}
	for _, tc := range cases {
		if got := hasContainFlag(tc.args, tc.env); got != tc.want {
			t.Errorf("hasContainFlag(%v, %v) = %v, want %v", tc.args, tc.env, got, tc.want)
		}
	}
}
