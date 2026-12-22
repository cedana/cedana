package utils

import "testing"

func TestHTTPErrorMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"code":7,"message":"your agreement does not include storage","details":[]}`: "your agreement does not include storage",
		"unauthorized\n": "403 Forbidden: unauthorized",
		`{"other":1}`:    `403 Forbidden: {"other":1}`,
		"":               "403 Forbidden",
	} {
		if got := HTTPErrorMessage("403 Forbidden", []byte(body)); got != want {
			t.Errorf("%q: %q, want %q", body, got, want)
		}
	}
}
