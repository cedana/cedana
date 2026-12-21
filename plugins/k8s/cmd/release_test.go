package cmd

import (
	"os"
	"testing"

	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
)

func TestUseRelease(t *testing.T) {
	none, criu := "none", "v4.3-cedana.01"
	saved := installEnv
	defer func() { installEnv = saved }()
	installEnv = map[string]*string{"CEDANA_PLUGINS_GPU_VERSION": &none, "CEDANA_PLUGINS_CRIU_VERSION": &criu}
	for _, name := range releaseEnv {
		t.Setenv(name, "") // restored when the test ends
	}

	r := apiv1.ReleaseWork_builder{Version: "v0.9.420", Components: map[string]string{"criu": "v4.3-cedana.02", "gpu": "v0.8.17"}}.Build()
	if err := useRelease(r); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"CEDANA_RELEASE": "v0.9.420", "CEDANA_PLUGINS_BUILDS": "release", "CEDANA_PLUGINS_LOCAL_SEARCH_PATH": NO_LOCAL_PLUGINS,
		"CEDANA_PLUGINS_CRIU_VERSION": "v4.3-cedana.02", "CEDANA_PLUGINS_STREAMER_VERSION": "latest",
		"CEDANA_PLUGINS_GPU_VERSION": "none", // the chart turned it off
	} {
		if got := os.Getenv(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	if err := useRelease(nil); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv("CEDANA_RELEASE"); set || os.Getenv("CEDANA_PLUGINS_CRIU_VERSION") != criu {
		t.Errorf("the install's own release: CEDANA_RELEASE set %v, criu %q", set, os.Getenv("CEDANA_PLUGINS_CRIU_VERSION"))
	}
}
