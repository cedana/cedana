package utils

import (
	"encoding/json"
	"strings"
)

// HTTPErrorMessage is what an HTTP answer other than a 200 says went wrong: the message of
// Cedana Cloud's and the spoke's errors ({"code", "message"}), else the status and the body.
func HTTPErrorMessage(status string, body []byte) string {
	var answer struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &answer) == nil && answer.Message != "" {
		return answer.Message
	}
	return strings.TrimSuffix(status+": "+strings.TrimSpace(string(body)), ": ")
}
