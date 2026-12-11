package apptainer

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/plugins"
)

type restoreGPUConfig struct {
	ID            string
	LogDir        string
	PluginLibPath string
}

func resolveRestoreGPU(ctx context.Context, pm plugins.Manager) restoreGPUConfig {
	var cfg restoreGPUConfig
	if id, ok := ctx.Value(keys.GPU_ID_CONTEXT_KEY).(string); ok && id != "" {
		cfg.ID = id
	} else {
		cfg.ID = os.Getenv("CEDANA_GPU_ID")
	}
	if logDir, ok := ctx.Value(keys.GPU_LOG_DIR_CONTEXT_KEY).(string); ok && logDir != "" {
		cfg.LogDir = logDir
	} else if envDir := os.Getenv("CEDANA_GPU_LOG_DIR"); envDir != "" {
		cfg.LogDir = envDir
	} else if cfg.ID != "" && config.Global.GPU.LogDir != "" {
		cfg.LogDir = filepath.Join(config.Global.GPU.LogDir, "cedana-gpu."+cfg.ID)
	}
	if pm != nil {
		if p := pm.Get("gpu"); p != nil && p.IsInstalled() && len(p.LibraryPaths()) > 0 {
			cfg.PluginLibPath = p.LibraryPaths()[0]
		}
	}
	if cfg.PluginLibPath == "" && cfg.LogDir != "" {
		if resolved, err := filepath.EvalSymlinks(filepath.Join(cfg.LogDir, "libcuda.so.1")); err == nil {
			cfg.PluginLibPath = resolved
		}
	}
	return cfg
}

// hasContainFlag reports whether Apptainer runs the container with --contain or
// --containall: from a flag, with or without a bool value, or from APPTAINER_CONTAIN or
// APPTAINER_CONTAINALL (and the SINGULARITY_ forms). A flag wins over its variable.
func hasContainFlag(args, env []string) bool {
	contain := hasEnvTruthy(env, "APPTAINER_CONTAIN", "SINGULARITY_CONTAIN")
	containAll := hasEnvTruthy(env, "APPTAINER_CONTAINALL", "SINGULARITY_CONTAINALL")
	for _, a := range args {
		switch {
		case a == "--contain":
			contain = true
		case a == "--containall":
			containAll = true
		case strings.HasPrefix(a, "--contain="):
			v, err := parseBoolFlag(a)
			contain = err != nil || v // an unparsable value: Apptainer refuses it, and binding is safe
		case strings.HasPrefix(a, "--containall="):
			v, err := parseBoolFlag(a)
			containAll = err != nil || v
		case hasShortFlag(a, 'c', 'C'):
			return true
		}
	}
	return contain || containAll
}

func sanitizeHolderEnv(savedEnv []string, gpuEnabled bool, gpuCfg restoreGPUConfig, hasContain bool) []string {
	out := make([]string, 0, len(savedEnv)+6)
	for _, kv := range savedEnv {
		if strings.HasPrefix(kv, "LD_PRELOAD=") && strings.Contains(kv, "libcedana-apptainer.so") {
			continue
		}
		if gpuEnabled && (strings.HasPrefix(kv, "APPTAINERENV_CEDANA_GPU_") ||
			strings.HasPrefix(kv, "CEDANA_GPU_") ||
			strings.HasPrefix(kv, "APPTAINERENV_LD_PRELOAD=")) {
			continue
		}
		out = append(out, kv)
	}
	if gpuEnabled {
		if gpuCfg.ID != "" {
			out = append(out, "CEDANA_GPU_ID="+gpuCfg.ID, "APPTAINERENV_CEDANA_GPU_ID="+gpuCfg.ID)
		}
		if gpuCfg.LogDir != "" {
			out = append(out,
				"CEDANA_GPU_LOG_DIR="+gpuCfg.LogDir,
				"APPTAINERENV_CEDANA_GPU_LOG_DIR="+gpuCfg.LogDir,
				"APPTAINERENV_LD_PRELOAD="+filepath.Join(gpuCfg.LogDir, "libcuda.so.1"),
			)
		}
		if hasContain {
			out = append(out, "APPTAINERENV_"+keys.GPU_SHM_DIR_ENV+"="+keys.GPU_HOST_SHM_MOUNT_POINT)
		}
	}
	return out
}

func appendRestoreGPUBinds(args []string, gpuCfg restoreGPUConfig, hasContain bool) []string {
	if gpuCfg.LogDir != "" {
		if info, err := os.Stat(gpuCfg.LogDir); err == nil && info.IsDir() {
			if gpuCfg.PluginLibPath != "" {
				linkPath := filepath.Join(gpuCfg.LogDir, "libcuda.so.1")
				if _, err := os.Lstat(linkPath); os.IsNotExist(err) {
					_ = os.Symlink(gpuCfg.PluginLibPath, linkPath)
				}
			}
			args = append(args, "-B", gpuCfg.LogDir+":"+gpuCfg.LogDir)
		}
	}
	if pluginPath := gpuCfg.PluginLibPath; pluginPath != "" {
		if resolved, err := filepath.EvalSymlinks(pluginPath); err == nil {
			pluginPath = resolved
		}
		pluginDir := filepath.Dir(pluginPath)
		if pluginDir != "" && pluginDir != gpuCfg.LogDir {
			args = append(args, "-B", pluginDir+":"+pluginDir+":ro")
		}
	}
	if hasContain {
		args = append(args, "-B", "/dev/shm:"+keys.GPU_HOST_SHM_MOUNT_POINT)
	}
	return args
}
