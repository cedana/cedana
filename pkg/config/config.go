package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/spf13/viper"
)

const (
	DIR_PATH    = "/etc/cedana"
	FILE_NAME   = "config"
	FILE_TYPE   = "json"
	LOGIN_NAME  = "login"
	DIR_PERM    = 0o755
	FILE_PERM   = 0o644
	SECRET_PERM = 0o600
	ENV_PREFIX  = "CEDANA"

	DEFAULT_SOCK_ADDR   = "/run/cedana.sock"
	DEFAULT_ALLOW_USERS = true

	DEFAULT_PROTOCOL            = "unix"
	DEFAULT_LOG_LEVEL           = "info"
	DEFAULT_LOG_LEVEL_NO_SERVER = "warn"

	DEFAULT_CHECKPOINT_COMPRESSION            = "none"
	DEFAULT_CHECKPOINT_DIR                    = "/tmp"
	DEFAULT_CHECKPOINT_STREAMS                = 0
	DEFAULT_CHECKPOINT_ASYNC                  = false
	DEFAULT_CHECKPOINT_STREAM_MEMORY_LIMIT_MB = 4000

	DEFAULT_DB_PATH = "/tmp/cedana.db"

	DEFAULT_PROFILING_ENABLED   = true
	DEFAULT_PROFILING_DETAILED  = true
	DEFAULT_PROFILING_PRECISION = "auto"

	DEFAULT_DOOR      = "/run/cedana/door.sock"
	DEFAULT_CLOUD_URL = "https://cloud.cedana.ai"

	DEFAULT_METRICS = false

	DEFAULT_CLIENT_WAIT_FOR_READY = false

	DEFAULT_GPU_POOL_SIZE             = 0
	DEFAULT_GPU_LOG_DIR               = "/tmp"
	DEFAULT_GPU_SOCK_DIR              = "/tmp"
	DEFAULT_GPU_SHM_SIZE              = 8 * utils.GIBIBYTE
	DEFAULT_GPU_SHM_COMMIT            = 512 * utils.MEBIBYTE
	DEFAULT_GPU_IMAGE_ZERO_COPY       = true
	DEFAULT_GPU_IMAGE_FORCE_FALLBACK  = false
	DEFAULT_GPU_DEBUG                 = false
	DEFAULT_GPU_DEDUP_ENABLED         = true
	DEFAULT_GPU_TEMPLATES_ENABLED     = false
	DEFAULT_GPU_RESTORE_NIC           = "auto"
	DEFAULT_GPU_DELTA_ENABLED         = false
	DEFAULT_GPU_VERIFY                = "off"
	DEFAULT_GPU_PROFILING_ENABLED     = false
	DEFAULT_GPU_COMPUTE_SANITIZER     = false
	DEFAULT_GPU_DIRECT_IO             = true
	DEFAULT_GPU_DIRECT_IO_BTRFS_NOCOW = true
	DEFAULT_GPU_MEM_RING_BUF_SIZE     = 8
	DEFAULT_GPU_SHM_TMPFS             = false
	DEFAULT_GPU_KEEP_WARM             = false

	DEFAULT_CRIU_LEAVE_RUNNING  = false
	DEFAULT_CRIU_MANAGE_CGROUPS = "ignore"
	DEFAULT_CRIU_LOG_LEVEL      = 2

	DEFAULT_PLUGINS_LIB_DIR = "/usr/local/lib"
	DEFAULT_PLUGINS_BIN_DIR = "/usr/local/bin"
	DEFAULT_PLUGINS_BUILDS  = "release"

	DEFAULT_SLURM_SPOKE_CA        = "/etc/cedana/spoke-ca.crt"
	DEFAULT_SLURM_SPOKE_API_PORT  = "8090"
	DEFAULT_SLURM_SPOKE_DOOR_PORT = "8443"

	DEFAULT_K8S_FALLBACK_COLD_START = true
	DEFAULT_K8S_INSTALL_DEPS        = true
	DEFAULT_K8S_SPOKE_DOOR_PORT     = "8443"

	DEFAULT_AWS_CREDENTIALS_MODE = "static"

	DEFAULT_CSX_SOCK_ADDR = "/run/csx.sock"
)

// The config in use: the defaults, which the config file and env vars overwrite during startup, if
// they exist.
var Global = Defaults

var Defaults = Config{
	// NOTE: Don't specify default address here as it depends on default protocol.
	// Use above constants for default address for each protocol.
	Protocol:         DEFAULT_PROTOCOL,
	AllowUsers:       DEFAULT_ALLOW_USERS,
	LogLevel:         DEFAULT_LOG_LEVEL,
	LogLevelNoServer: DEFAULT_LOG_LEVEL_NO_SERVER,
	Metrics:          DEFAULT_METRICS,
	Checkpoint: Checkpoint{
		Dir:               DEFAULT_CHECKPOINT_DIR,
		Compression:       DEFAULT_CHECKPOINT_COMPRESSION,
		Streams:           DEFAULT_CHECKPOINT_STREAMS,
		Async:             DEFAULT_CHECKPOINT_ASYNC,
		StreamMemoryLimit: DEFAULT_CHECKPOINT_STREAM_MEMORY_LIMIT_MB,
	},
	DB: DB{
		Path: DEFAULT_DB_PATH,
	},
	Profiling: Profiling{
		Enabled:   DEFAULT_PROFILING_ENABLED,
		Detailed:  DEFAULT_PROFILING_DETAILED,
		Precision: DEFAULT_PROFILING_PRECISION,
	},
	Door:     DEFAULT_DOOR,
	CloudURL: DEFAULT_CLOUD_URL,
	Client: Client{
		WaitForReady: DEFAULT_CLIENT_WAIT_FOR_READY,
	},
	GPU: GPU{
		PoolSize:           DEFAULT_GPU_POOL_SIZE,
		LogDir:             DEFAULT_GPU_LOG_DIR,
		SockDir:            DEFAULT_GPU_SOCK_DIR,
		ShmSize:            DEFAULT_GPU_SHM_SIZE,
		ShmCommit:          DEFAULT_GPU_SHM_COMMIT,
		ImageZeroCopy:      DEFAULT_GPU_IMAGE_ZERO_COPY,
		ImageForceFallback: DEFAULT_GPU_IMAGE_FORCE_FALLBACK,
		Debug:              DEFAULT_GPU_DEBUG,
		DedupEnabled:       DEFAULT_GPU_DEDUP_ENABLED,
		TemplatesEnabled:   DEFAULT_GPU_TEMPLATES_ENABLED,
		RestoreNic:         DEFAULT_GPU_RESTORE_NIC,
		DeltaEnabled:       DEFAULT_GPU_DELTA_ENABLED,
		Verify:             DEFAULT_GPU_VERIFY,
		ProfilingEnabled:   DEFAULT_GPU_PROFILING_ENABLED,
		ComputeSanitizer:   DEFAULT_GPU_COMPUTE_SANITIZER,
		DirectIO:           DEFAULT_GPU_DIRECT_IO,
		DirectIOBtrfsNocow: DEFAULT_GPU_DIRECT_IO_BTRFS_NOCOW,
		MemRingBufSize:     DEFAULT_GPU_MEM_RING_BUF_SIZE,
		ShmTmpfs:           DEFAULT_GPU_SHM_TMPFS,
		KeepWarm:           DEFAULT_GPU_KEEP_WARM,
	},
	CRIU: CRIU{
		LogLevel:      DEFAULT_CRIU_LOG_LEVEL,
		LeaveRunning:  DEFAULT_CRIU_LEAVE_RUNNING,
		ManageCgroups: DEFAULT_CRIU_MANAGE_CGROUPS,
	},
	Plugins: Plugins{
		LibDir: DEFAULT_PLUGINS_LIB_DIR,
		BinDir: DEFAULT_PLUGINS_BIN_DIR,
		Builds: DEFAULT_PLUGINS_BUILDS,
	},
	Slurm: Slurm{
		Unprivileged:  false,
		SpokeCA:       DEFAULT_SLURM_SPOKE_CA,
		SpokeAPIPort:  DEFAULT_SLURM_SPOKE_API_PORT,
		SpokeDoorPort: DEFAULT_SLURM_SPOKE_DOOR_PORT,
	},
	K8s: K8s{
		FallbackColdStart: DEFAULT_K8S_FALLBACK_COLD_START,
		InstallDeps:       DEFAULT_K8S_INSTALL_DEPS,
		SpokeDoorPort:     DEFAULT_K8S_SPOKE_DOOR_PORT,
	},
	AWS: AWS{
		CredentialsMode: DEFAULT_AWS_CREDENTIALS_MODE,
	},
	CSX: CSX{
		SockAddr: DEFAULT_CSX_SOCK_ADDR,
	},
}

// The current config directory, set during Init
var Dir string

func init() {
	setDefaults()
	bindEnvVars()
	err := viper.Unmarshal(&Global)
	if err != nil {
		panic(fmt.Errorf("failed to unmarshal default config: %w", err))
	}

	var configStr string
	var configDir string
	var initConfig bool
	var mergeConfig bool

	// NOTE: This runs before cobra parses flags, so both the `--flag value` and
	// `--flag=value` forms must be handled here. Prefix matching without the
	// '=' would misparse one flag as another (e.g. `--config-dir` as
	// `--config`).
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--"+flags.ConfigFlag.Full && i+1 < len(args):
			configStr = args[i+1]
			i++
		case strings.HasPrefix(arg, "--"+flags.ConfigFlag.Full+"="):
			configStr = strings.TrimPrefix(arg, "--"+flags.ConfigFlag.Full+"=")
		case arg == "--"+flags.ConfigDirFlag.Full && i+1 < len(args):
			configDir = args[i+1]
			i++
		case strings.HasPrefix(arg, "--"+flags.ConfigDirFlag.Full+"="):
			configDir = strings.TrimPrefix(arg, "--"+flags.ConfigDirFlag.Full+"=")
		case arg == "--"+flags.InitConfig.Full:
			initConfig = true
		case arg == "--"+flags.MergeConfig.Full:
			mergeConfig = true
		}
	}
	if configDir == "" {
		configDir = os.Getenv("CEDANA_CONFIG_DIR")
	}
	if initConfig || mergeConfig {
		err = Init(Args{
			Config:    configStr,
			ConfigDir: configDir,
			Merge:     mergeConfig,
		})
	} else {
		err = Load(Args{
			Config:    configStr,
			ConfigDir: configDir,
		})
	}
	if err != nil {
		panic(fmt.Errorf("failed to initialize config: %w", err))
	}
}

type Args struct {
	Config    string
	ConfigDir string
	Merge     bool
}

func Load(args ...Args) (err error) {
	var a Args
	if len(args) > 0 {
		a = args[0]
	}

	if a.ConfigDir == "" {
		Dir = DIR_PATH
	} else {
		Dir = a.ConfigDir
	}

	viper.AddConfigPath(Dir)
	viper.SetConfigType(FILE_TYPE)
	viper.SetConfigName(FILE_NAME)

	err = viper.ReadInConfig()
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			fmt.Fprintf(os.Stderr, "Warning: only root can read %s: going on with the defaults\n", viper.ConfigFileUsed())
		} else if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return fmt.Errorf("Config file %s is either outdated or invalid. Please delete or update it: %w", viper.ConfigFileUsed(), err)
		}
	}

	if err := mergeLogin(); err != nil {
		return err
	}

	if a.Config != "" {
		reader := strings.NewReader(a.Config)
		err = viper.MergeConfig(reader)
		if err != nil {
			return fmt.Errorf("provided config string is invalid: %w", err)
		}
	}

	err = viper.Unmarshal(&Global)
	if err != nil {
		return fmt.Errorf("Config file %s is either outdated or invalid. Please delete or update it: %w", viper.ConfigFileUsed(), err)
	}

	return nil
}

// path of the config file
func path() string {
	return filepath.Join(Dir, FILE_NAME+"."+FILE_TYPE)
}

// loginPath is the path of the file with the machine's login, which only root can read
func loginPath() string {
	return filepath.Join(Dir, LOGIN_NAME+"."+FILE_TYPE)
}

func mergeLogin() error {
	login, err := os.ReadFile(loginPath())
	if err != nil {
		return nil // not logged in, or not for this user to read
	}
	if err := viper.MergeConfig(bytes.NewReader(login)); err != nil {
		return fmt.Errorf("the login in %s is invalid. Please log in again: %w", loginPath(), err)
	}
	return nil
}

// AccessKey is the machine's login as it is now: `cedana login` or `cedana logout` may have run
// since this process read its config. The environment's takes precedence, as for every setting.
func AccessKey() string {
	if key := os.Getenv(EnvVar("access_key")); key != "" {
		return key
	}
	var saved struct {
		AccessKey string `json:"access_key"`
	}
	if data, err := os.ReadFile(loginPath()); err == nil {
		json.Unmarshal(data, &saved)
	}
	return saved.AccessKey
}

// SaveAccessKey keeps the machine's login, with the Cedana Cloud it is for unless that is the default
// one. None logs out.
func SaveAccessKey(key string) error {
	if key == "" {
		if err := os.Remove(loginPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		login := map[string]string{"access_key": key}
		if Global.CloudURL != DEFAULT_CLOUD_URL {
			login["cloud_url"] = Global.CloudURL
		}
		data, err := json.Marshal(login)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(Dir, DIR_PERM); err != nil {
			return err
		}
		// Beside it first, so that nobody finds half a file, nor one they can read with the key in it
		tmp := loginPath() + ".tmp"
		os.Remove(tmp)
		if err := os.WriteFile(tmp, append(data, '\n'), SECRET_PERM); err != nil {
			return err
		}
		if err := os.Rename(tmp, loginPath()); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
	}
	Global.AccessKey = key
	return nil
}

// WithoutCredentials is the config as JSON for a cedana that the daemon or a container's runtime starts,
// which goes on its command line or in the container's annotations: others see it there. That cedana
// merges it over the host's config, so what is left out keeps the host's value.
func WithoutCredentials() ([]byte, error) {
	cfg := Global
	// NOTE: that cedana shares the stdio of what it runs, so would print profiling data into it, and
	// would write the daemon's profiling JSON over the daemon's own
	cfg.Profiling.Enabled, cfg.Profiling.Path = false, ""

	full, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(full, &fields); err != nil {
		return nil, err
	}
	delete(fields, "access_key")
	if aws, ok := fields["aws"].(map[string]any); ok {
		delete(aws, "access_key_id")
		delete(aws, "secret_access_key")
	}
	return json.Marshal(fields)
}

// Init initializes and writes the config file. Overwrites any existing config file, and the
// values used are from the global defaults overridden by env vars.
func Init(args ...Args) error {
	var a Args
	if len(args) > 0 {
		a = args[0]
	}

	if a.ConfigDir == "" {
		Dir = DIR_PATH
	} else {
		Dir = a.ConfigDir
	}

	viper.AddConfigPath(Dir)
	viper.SetConfigType(FILE_TYPE)
	viper.SetConfigName(FILE_NAME)

	// Create config directory if it does not exist
	_, err := os.Stat(Dir)
	if os.IsNotExist(err) {
		err = os.MkdirAll(Dir, DIR_PERM)
		if err != nil {
			return err
		}
	}

	if a.Merge {
		err = viper.ReadInConfig()
		if err != nil {
			if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
				return fmt.Errorf("Config file %s is either outdated or invalid. Please delete or update it: %w", viper.ConfigFileUsed(), err)
			}
		}
	}

	if a.Config != "" {
		reader := strings.NewReader(a.Config)
		err = viper.MergeConfig(reader)
		if err != nil {
			return fmt.Errorf("provided config string is invalid: %w", err)
		}
	}

	settings, perm := viper.AllSettings(), os.FileMode(FILE_PERM)
	delete(settings, "access_key") // has a file of its own (SaveAccessKey)
	if viper.GetString("aws.secret_access_key") != "" {
		perm = SECRET_PERM
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := errors.Join(os.WriteFile(path(), append(data, '\n'), perm), os.Chmod(path(), perm)); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	if err := mergeLogin(); err != nil {
		return err
	}

	err = viper.Unmarshal(&Global)
	if err != nil {
		return fmt.Errorf("Config file %s is either outdated or invalid. Please delete or update it: %w", viper.ConfigFileUsed(), err)
	}

	return nil
}

// Loads the global defaults into viper
func setDefaults() {
	viper.SetTypeByDefaultValue(true)
	for _, field := range utils.ListLeaves(Config{}) {
		tag := utils.GetTag(Config{}, field, FILE_TYPE)
		defaultVal := utils.GetValue(Global, field)
		viper.SetDefault(tag, defaultVal)
	}
}

// Add bindings for env vars so env vars can be used as backup
// when a value is not found in config. Goes through all the json keys
// in the config type and binds an env var for it. The env var
// is prefixed with the envVarPrefix, all uppercase.
//
// Example: The field `client.wait_for_ready` will bind to env var `CEDANA_CLIENT_WAIT_FOR_READY`.
func bindEnvVars() {
	viper.SetEnvPrefix(ENV_PREFIX)
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	for _, field := range utils.ListLeaves(Config{}) {
		tag := utils.GetTag(Config{}, field, FILE_TYPE)

		// get env aliases from struct tag
		aliasesStr := utils.GetTag(Config{}, field, "env_aliases")
		aliases := []string{tag, EnvVar(tag)}
		aliases = append(aliases, strings.Split(aliasesStr, ",")...)

		viper.MustBindEnv(aliases...)
	}

	viper.AutomaticEnv()
}

// EnvVar is the environment variable of a setting, e.g. CEDANA_CHECKPOINT_DIR of checkpoint.dir.
func EnvVar(setting string) string {
	return ENV_PREFIX + "_" + strings.ToUpper(strings.ReplaceAll(setting, ".", "_"))
}
