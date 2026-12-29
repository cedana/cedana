package flags

import "github.com/cedana/cedana/pkg/flags"

var (
	DirFlag      = flags.Flag{Full: "dir", Short: "d"}
	VmTypeFlag   = flags.Flag{Full: "type"}
	VmSocketFlag = flags.Flag{Full: "socket"}
	VmIDFlag     = flags.Flag{Full: "id"}
)
