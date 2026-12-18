package main

import (
	"syscall"

	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/kata/cmd"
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
	DumpVMCmd *cobra.Command = cmd.DumpCmd
	CmdTheme  text.Colors    = style.LowLevelRuntimeColors
)

var KillSignal = syscall.SIGKILL

var HealthChecks types.Checks = types.Checks{
	List: []types.Check{},
}

var (
	DumpVMMiddleware    types.Middleware[types.DumpVM]    = types.Middleware[types.DumpVM]{}
	RestoreVMMiddleware types.Middleware[types.RestoreVM] = types.Middleware[types.RestoreVM]{}
)
