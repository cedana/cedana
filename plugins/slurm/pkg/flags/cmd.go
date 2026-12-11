package flags

type Flag struct {
	Full  string
	Short string
}

var (
	JidFlag = Flag{Full: "jid"}
	PidFlag = Flag{Full: "pid"}

	ScratchDirFlag        = Flag{Full: "scratch-dir"}
	ScratchDirMaxSizeFlag = Flag{Full: "scratch-dir-max-size"}
)
