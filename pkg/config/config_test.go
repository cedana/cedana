package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/utils"
	"github.com/spf13/viper"
)

func TestInitPersistsDefaultAWSCredentialsMode(t *testing.T) {
	originalGlobal := Global
	originalDir := Dir
	t.Cleanup(func() {
		viper.Reset()
		Global = originalGlobal
		Dir = originalDir
		setDefaults()
		bindEnvVars()
	})

	viper.Reset()
	Global = originalGlobal
	Global.AWS.CredentialsMode = DEFAULT_AWS_CREDENTIALS_MODE
	setDefaults()
	bindEnvVars()

	configDir := t.TempDir()
	if err := Init(Args{ConfigDir: configDir}); err != nil {
		t.Fatalf("init config: %v", err)
	}
	if Global.AWS.CredentialsMode != DEFAULT_AWS_CREDENTIALS_MODE {
		t.Fatalf("credentials mode = %q, want %q", Global.AWS.CredentialsMode, DEFAULT_AWS_CREDENTIALS_MODE)
	}

	data, err := os.ReadFile(filepath.Join(configDir, FILE_NAME+"."+FILE_TYPE))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	aws, ok := persisted["aws"].(map[string]any)
	if !ok {
		t.Fatalf("persisted AWS config has type %T", persisted["aws"])
	}
	if got := aws["credentials_mode"]; got != DEFAULT_AWS_CREDENTIALS_MODE {
		t.Fatalf("persisted credentials mode = %v, want %q", got, DEFAULT_AWS_CREDENTIALS_MODE)
	}
}

func TestInitPersistsExplicitAWSCredentialsMode(t *testing.T) {
	originalGlobal := Global
	originalDir := Dir
	t.Cleanup(func() {
		viper.Reset()
		Global = originalGlobal
		Dir = originalDir
		setDefaults()
		bindEnvVars()
	})

	viper.Reset()
	Global = originalGlobal
	Global.AWS.CredentialsMode = DEFAULT_AWS_CREDENTIALS_MODE
	setDefaults()
	bindEnvVars()

	configDir := t.TempDir()
	if err := Init(Args{
		ConfigDir: configDir,
		Config:    `{"aws":{"credentials_mode":"ambient"}}`,
	}); err != nil {
		t.Fatalf("init config: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(configDir, FILE_NAME+"."+FILE_TYPE))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	aws, ok := persisted["aws"].(map[string]any)
	if !ok {
		t.Fatalf("persisted AWS config has type %T", persisted["aws"])
	}
	if got := aws["credentials_mode"]; got != "ambient" {
		t.Fatalf("persisted credentials mode = %v, want ambient", got)
	}
}

// A config written by a newer version (with fields this one doesn't know) must still load,
// as daemons and their configs are upgraded separately, e.g. helm upgrades on a node
func TestLoadIgnoresUnknownFields(t *testing.T) {
	originalGlobal := Global
	originalDir := Dir
	t.Cleanup(func() {
		viper.Reset()
		Global = originalGlobal
		Dir = originalDir
		setDefaults()
		bindEnvVars()
	})

	viper.Reset()
	setDefaults()
	bindEnvVars()

	configDir := t.TempDir()
	newer := `{"address": "0.0.0.0:9999", "added_in_a_newer_version": true, "checkpoint": {"also_new": 1}}`
	if err := os.WriteFile(filepath.Join(configDir, FILE_NAME+"."+FILE_TYPE), []byte(newer), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Load(Args{ConfigDir: configDir}); err != nil {
		t.Fatalf("a config with unknown fields failed to load: %v", err)
	}
	if Global.Address != "0.0.0.0:9999" {
		t.Errorf("address is %q, want the config's %q", Global.Address, "0.0.0.0:9999")
	}
}

// Viper keys and env var names are built from the raw json tag (utils.GetTag), so a tag
// option such as ",omitempty" becomes part of the key: "slurm.apptainer,omitempty".
func TestConfigJSONTagsHaveNoOptions(t *testing.T) {
	for _, field := range utils.ListLeaves(Config{}) {
		if tag := utils.GetTag(Config{}, field, FILE_TYPE); strings.Contains(tag, ",") {
			t.Errorf("field %s has json tag %q; options break the viper key and env binding", field, tag)
		}
	}
}

func TestSlurmApptainerEnabled(t *testing.T) {
	originalGlobal := Global
	originalDir := Dir
	t.Cleanup(func() {
		viper.Reset()
		Global = originalGlobal
		Dir = originalDir
		setDefaults()
		bindEnvVars()
	})

	uid := uint32(os.Getuid())

	writeTrusted := func(t *testing.T, content string, fileMode os.FileMode) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "config.json")
		if err := os.WriteFile(p, []byte(content), fileMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, fileMode); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Missing file -> false.
	restore := SetApptainerConfigForTest(filepath.Join(t.TempDir(), "missing.json"), uid)
	if (Slurm{}).ApptainerEnabled() {
		t.Fatal("missing config file must return false")
	}
	restore()

	// 2. Wave 2 1-key matrix: slurm.apptainer=true enables Wave 2 (with or without deprecated Wave 1 key).
	cases := []struct {
		name string
		json string
		want bool
	}{
		{"empty object", `{}`, false},
		{"only apptainer true", `{"slurm":{"apptainer":true}}`, true},
		{"only deprecated fallback true", `{"slurm":{"apptainer_allow_chroot_fallback":true}}`, false},
		{"apptainer true fallback false", `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":false}}`, true},
		{"both Wave 1 keys true", `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`, true},
		{"apptainer false", `{"slurm":{"apptainer":false}}`, false},
		{"invalid json", `{not-json`, false},
	}
	for _, tc := range cases {
		p := writeTrusted(t, tc.json, 0o644)
		restore := SetApptainerConfigForTest(p, uid)
		got := (Slurm{}).ApptainerEnabled()
		restore()
		if got != tc.want {
			t.Errorf("%s: ApptainerEnabled()=%v want %v", tc.name, got, tc.want)
		}
	}

	// 3. Reject group-writable file, symlink, wrong owner, and writable parent directory.
	gw := writeTrusted(t, `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`, 0o664)
	restore = SetApptainerConfigForTest(gw, uid)
	if (Slurm{}).ApptainerEnabled() {
		t.Fatal("group-writable config.json must be rejected")
	}
	restore()

	good := writeTrusted(t, `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`, 0o644)
	restore = SetApptainerConfigForTest(good, uid+1)
	if (Slurm{}).ApptainerEnabled() {
		t.Fatal("wrong-owner config.json must be rejected")
	}
	restore()

	symDir := t.TempDir()
	_ = os.Chmod(symDir, 0o755)
	symPath := filepath.Join(symDir, "config.json")
	if err := os.Symlink(good, symPath); err != nil {
		t.Fatal(err)
	}
	restore = SetApptainerConfigForTest(symPath, uid)
	if (Slurm{}).ApptainerEnabled() {
		t.Fatal("symlink config.json must be rejected")
	}
	restore()

	// 4. Env vars, --config-dir / CEDANA_CONFIG_DIR, and --config '<inline JSON>' cannot enable it.
	disabledCfg := writeTrusted(t, `{"slurm":{"apptainer":false}}`, 0o644)
	restore = SetApptainerConfigForTest(disabledCfg, uid)
	defer restore()

	altDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(altDir, "config.json"), []byte(`{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`), 0o644)
	t.Setenv("CEDANA_SLURM_APPTAINER", "true")
	t.Setenv("CEDANA_SLURM_APPTAINER_ALLOW_CHROOT_FALLBACK", "true")
	t.Setenv("CEDANA_CONFIG_DIR", altDir)

	viper.Reset()
	Global = originalGlobal
	setDefaults()
	bindEnvVars()
	if err := Load(Args{
		ConfigDir: altDir,
		Config:    `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`,
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if Global.Slurm.ApptainerEnabled() {
		t.Fatal("env vars, --config-dir, and inline --config must not enable ApptainerEnabled()")
	}

	// 5. --merge-config / Init(Merge: true) must NOT persist env-supplied Apptainer keys.
	mergeDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(mergeDir, "config.json"), []byte(`{"log_level":"info"}`), 0o644)
	viper.Reset()
	Global = originalGlobal
	setDefaults()
	bindEnvVars()
	if err := Init(Args{ConfigDir: mergeDir, Merge: true}); err != nil {
		t.Fatalf("Init(Merge: true): %v", err)
	}
	mergedRaw, err := os.ReadFile(filepath.Join(mergeDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted struct {
		Slurm struct {
			Apptainer                    *bool `json:"apptainer"`
			ApptainerAllowChrootFallback *bool `json:"apptainer_allow_chroot_fallback"`
		} `json:"slurm"`
	}
	if err := json.Unmarshal(mergedRaw, &persisted); err != nil {
		t.Fatal(err)
	}
	if (persisted.Slurm.Apptainer != nil && *persisted.Slurm.Apptainer) ||
		(persisted.Slurm.ApptainerAllowChrootFallback != nil && *persisted.Slurm.ApptainerAllowChrootFallback) {
		t.Fatalf("Init(Merge: true) persisted env-derived Apptainer opt-in keys into config.json: %s", mergedRaw)
	}
}
