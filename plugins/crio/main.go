package main

import (
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/types"
	"github.com/jedib0t/go-pretty/v6/text"
)

///////////////////////////
//// Exported Features ////
///////////////////////////

// loaded from ldflag definitions
var Version string = "dev"

// CheckpointFormat is what this plugin's part of a dump looks like. Raise it only when it starts
// writing something its older releases cannot read; a node restores formats up to 4 behind its own.
var CheckpointFormat uint32 = 1

var CmdTheme text.Colors = style.HighLevelRuntimeColors

var (
	RunHandler    types.Run                   = nil
	RunMiddleware types.Middleware[types.Run] = types.Middleware[types.Run]{}

	DumpMiddleware types.Middleware[types.Dump] = types.Middleware[types.Dump]{}

	RestoreMiddleware types.Middleware[types.Restore] = types.Middleware[types.Restore]{}
)
