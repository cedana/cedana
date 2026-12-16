package main

import (
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/cloud-hypervisor/cmd"
	"github.com/cedana/cedana/plugins/cloud-hypervisor/internal/handlers"

	"github.com/cedana/cedana/plugins/cloud-hypervisor/pkg/filesystem"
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

var DumpVMCmd *cobra.Command = cmd.DumpCmd

// RestoreVMCmd *cobra.Command = cmd.RestoreCmd

var (
	DumpVMHandler    types.DumpVM                   = handlers.Dump
	RestoreVMHandler types.RestoreVM                = handlers.Restore
	DumpVMMiddleware types.Middleware[types.DumpVM] = types.Middleware[types.DumpVM]{
		filesystem.PrepareDumpDir,
	}
	RestoreVMMiddleware types.Middleware[types.RestoreVM] = types.Middleware[types.RestoreVM]{
		filesystem.PrepareDumpDirForRestore,
	}
)
