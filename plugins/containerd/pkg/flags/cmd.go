package flags

// This file contains all the flags used in this plugin's cmd package.

import "github.com/cedana/cedana/pkg/flags"

var (
	NamespaceFlag   = flags.Flag{Full: "namespace"}
	AddressFlag     = flags.Flag{Full: "address"}
	ImageFlag       = flags.Flag{Full: "image"}
	SnapshotterFlag = flags.Flag{Full: "snapshotter"}
	GPUsFlag        = flags.Flag{Full: "gpus"}
	EnvFlag         = flags.Flag{Full: "env"}
)
