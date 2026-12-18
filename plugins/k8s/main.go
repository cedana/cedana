package main

import (
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/k8s/cmd"
	"github.com/cedana/cedana/plugins/k8s/internal/pod"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

///////////////////////////
//// Exported Features ////
///////////////////////////

// loaded from ldflag definitions
var Version string = "dev"

// CheckpointFormat is what this plugin's part of a dump looks like. Raise it only when it starts
// writing something its older releases cannot read; a node restores formats up to 4 behind its own.
var CheckpointFormat uint32 = 1

var (
	QueryCmd   *cobra.Command   = cmd.QueryCmd
	HelperCmds []*cobra.Command = []*cobra.Command{cmd.HelperCmd}
	CmdTheme   text.Colors      = style.HighLevelRuntimeColors
)

var QueryHandler types.Query = pod.Query
