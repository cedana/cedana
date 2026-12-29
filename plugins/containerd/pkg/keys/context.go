package keys

// Defines common keys used in this plugin. Their type is this package's, so no other package's
// key is the same.
type contextKey int

const (
	CLIENT_CONTEXT_KEY contextKey = iota
	CONTAINER_CONTEXT_KEY
)
