package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

// The door's 502 is a spoke that is not there yet; any answer of the spoke's own is one that is.
func TestSpokeAnswers(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusOK:           true,
		http.StatusUnauthorized: true,
		http.StatusBadGateway:   false,
	} {
		door := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		saved := config.Global.Connection
		config.Global.Connection = config.Connection{URL: door.URL, AuthToken: "token"}
		got := spokeAnswers(context.Background())
		config.Global.Connection = saved
		door.Close()
		if got != want {
			t.Errorf("status %d: answers %v, want %v", status, got, want)
		}
	}

	saved := config.Global.Connection
	defer func() { config.Global.Connection = saved }()
	config.Global.Connection.URL = "http://127.0.0.1:1"
	if spokeAnswers(context.Background()) {
		t.Error("answers with nothing listening")
	}
}
