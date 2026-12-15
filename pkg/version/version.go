package version

var Version = "dev"

// OldestRestorable is the oldest release whose dumps this one restores. Empty for builds that are
// not releases, which restore from any.
var OldestRestorable = ""

func PutVersion(version string) {
	Version = version
}

func GetVersion() string {
	return Version
}
