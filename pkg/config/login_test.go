package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// fresh is a config of defaults in an empty directory, put back as it was after the test
func fresh(t *testing.T) {
	global, dir := Global, Dir
	reset := func() {
		viper.Reset()
		setDefaults()
		bindEnvVars()
	}
	t.Cleanup(func() { Global, Dir = global, dir; reset() })
	t.Setenv("AWS_SECRET_ACCESS_KEY", "") // the shell's own
	Global = Defaults
	reset()
	Dir = t.TempDir()
}

func TestSaveAccessKey(t *testing.T) {
	fresh(t)
	read := func(path string, perm os.FileMode) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != perm {
			t.Errorf("%s has mode %o", path, info.Mode().Perm())
		}
		return fields
	}

	Global.CloudURL = DEFAULT_CLOUD_URL // CI sets its own
	if err := SaveAccessKey("one"); err != nil {
		t.Fatal(err)
	}
	if got := read(loginPath(), SECRET_PERM); len(got) != 1 || got["access_key"] != "one" {
		t.Errorf("a login: %v", got)
	}
	// Another Cedana Cloud than the default is what the login is for
	Global.CloudURL = "https://cloud.test"
	if err := SaveAccessKey("two"); err != nil {
		t.Fatal(err)
	}
	if got := read(loginPath(), SECRET_PERM); len(got) != 2 || got["cloud_url"] != "https://cloud.test" {
		t.Errorf("the login of another Cedana Cloud: %v", got)
	}
	// A process that read its config before the login finds it too
	if Global.AccessKey = ""; AccessKey() != "two" {
		t.Errorf("the login of a process that started before it: %q", AccessKey())
	}

	// The config, which every user reads, never has the login, and a command that writes it uses the login
	for _, merge := range []bool{false, true} {
		t.Setenv("CEDANA_CLOUD_URL", "") // CI sets its own
		viper.Reset()
		setDefaults()
		bindEnvVars()
		if err := Init(Args{ConfigDir: Dir, Merge: merge}); err != nil {
			t.Fatal(err)
		}
		if got := read(path(), FILE_PERM); got["access_key"] != nil || got["log_level"] == nil {
			t.Errorf("merge %v: the config is %v", merge, got)
		}
		if Global.AccessKey != "two" || Global.CloudURL != "https://cloud.test" {
			t.Errorf("merge %v: %q is in use, for %s", merge, Global.AccessKey, Global.CloudURL)
		}
	}

	if err := SaveAccessKey(""); err != nil {
		t.Fatal(err)
	}
	if Global.AccessKey = "two"; AccessKey() != "" {
		t.Error("logged out, but the login is still there")
	}
	if got := read(path(), FILE_PERM); got["log_level"] == nil {
		t.Error("logging out changed the config")
	}
}

// Every user reads the config, but for one with storage's credentials
func TestConfigWithCredentials(t *testing.T) {
	fresh(t)
	t.Setenv("CEDANA_AWS_SECRET_ACCESS_KEY", "aws-secret")
	if err := Init(Args{ConfigDir: Dir}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path()); err != nil || info.Mode().Perm() != SECRET_PERM {
		t.Errorf("mode %o, %v", info.Mode().Perm(), err)
	}
}

func TestWithoutCredentials(t *testing.T) {
	fresh(t)
	Global.AccessKey = "cak-secret"
	Global.AWS.AccessKeyID = "AKIA-secret"
	Global.AWS.SecretAccessKey = "aws-secret"
	Global.AWS.Region = "us-test-1"

	out, err := WithoutCredentials()
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"-secret", `"access_key"`, "secret_access_key", "access_key_id"} {
		if strings.Contains(string(out), leaked) {
			t.Errorf("the config for a container contains %q: %s", leaked, out)
		}
	}
	if !strings.Contains(string(out), "us-test-1") {
		t.Errorf("the config for a container lost other fields: %s", out)
	}
}
