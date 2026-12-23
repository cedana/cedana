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
	reset()
	Dir = t.TempDir()
}

func TestSaveToken(t *testing.T) {
	fresh(t)
	Global.CloudURL = DEFAULT_CLOUD_URL // CI sets its own
	read := func() map[string]any {
		t.Helper()
		data, err := os.ReadFile(path())
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(path())
		if info.Mode().Perm() != LOGIN_PERM {
			t.Errorf("a config with a login has mode %o", info.Mode().Perm())
		}
		return fields
	}

	// No file yet: only the token is written, so the defaults stay the release's
	if err := SaveToken("one"); err != nil {
		t.Fatal(err)
	}
	// A process that read its config before the login finds it too
	if Global.Token = ""; Token() != "one" {
		t.Errorf("the login of a process that started before it: %q", Token())
	}
	if got := read(); len(got) != 1 || got["token"] != "one" {
		t.Errorf("a new config: %v", got)
	}

	// Another Cedana Cloud than the default is what the login is for
	Global.CloudURL = "https://cloud.test"
	if err := SaveToken("one"); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 2 || got["cloud_url"] != "https://cloud.test" {
		t.Errorf("the login of another Cedana Cloud: %v", got)
	}
	Global.CloudURL = DEFAULT_CLOUD_URL

	// The rest of the file stays as it is, and what the environment sets is not written to it
	if err := os.WriteFile(path(), []byte(`{"log_level": "debug", "gpu": {"shm_size": 8589934592}, "mine": 1}`), FILE_PERM); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CEDANA_LOG_LEVEL", "trace")
	if err := SaveToken("two"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path())
	if got := read(); got["token"] != "two" || got["log_level"] != "debug" || got["mine"] != 1.0 || !strings.Contains(string(data), "8589934592") {
		t.Errorf("a config with other settings: %s", data)
	}

	// Writing the config again keeps the login
	for _, merge := range []bool{false, true} {
		viper.Reset()
		setDefaults()
		bindEnvVars()
		if err := Init(Args{ConfigDir: Dir, Merge: merge}); err != nil {
			t.Fatal(err)
		}
		if got := read(); got["token"] != "two" || Global.Token != "two" {
			t.Errorf("merge %v: the login is %v, and %q in use", merge, got["token"], Global.Token)
		}
	}
}

func TestForContainerOmitsCredentials(t *testing.T) {
	fresh(t)
	Global.Token = "tok-secret"
	Global.AWS.AccessKeyID = "AKIA-secret"
	Global.AWS.SecretAccessKey = "aws-secret"
	Global.AWS.Region = "us-test-1"

	out, err := ForContainer()
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"-secret", `"token"`, "secret_access_key", "access_key_id"} {
		if strings.Contains(string(out), leaked) {
			t.Errorf("the config for a container contains %q: %s", leaked, out)
		}
	}
	if !strings.Contains(string(out), "us-test-1") {
		t.Errorf("the config for a container lost other fields: %s", out)
	}
}
