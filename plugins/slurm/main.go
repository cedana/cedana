package main

import (
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/types"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"

	"github.com/cedana/cedana/plugins/slurm/cmd"
	"github.com/cedana/cedana/plugins/slurm/internal/apptainer"
	"github.com/cedana/cedana/plugins/slurm/internal/cgroup"
	"github.com/cedana/cedana/plugins/slurm/internal/credentials"
	"github.com/cedana/cedana/plugins/slurm/internal/defaults"
	"github.com/cedana/cedana/plugins/slurm/internal/filesystem"
	"github.com/cedana/cedana/plugins/slurm/internal/job"
	"github.com/cedana/cedana/plugins/slurm/internal/namespaces"
	"github.com/cedana/cedana/plugins/slurm/internal/network"
	"github.com/cedana/cedana/plugins/slurm/internal/validation"
)

///////////////////////////
//// Exported Features ////
///////////////////////////

// loaded from ldflag definitions
var Version string = "dev"

var (
	DumpCmd    *cobra.Command   = cmd.DumpCmd
	RestoreCmd *cobra.Command   = cmd.RestoreCmd
	HelperCmds []*cobra.Command = []*cobra.Command{cmd.HelperCmd}
	CmdTheme   text.Colors      = style.HighLevelRuntimeColors
)

var (
	ServerlessSupport bool = true

	FreezeHandler   types.Freeze   = cgroup.Freeze
	UnfreezeHandler types.Unfreeze = cgroup.Unfreeze

	DumpMiddleware types.Middleware[types.Dump] = types.Middleware[types.Dump]{
		defaults.FillMissingDumpDefaults,
		validation.ValidateDumpRequest,
		job.SetPIDForDump,
		job.GetSlurmJobForDump,
		job.DumpSlurmScript,
		apptainer.PrepareApptainerForDump,

		// TODO: this needs to be smarter (and not always modify CRIU opts)
		// Otherwise it causes `operation failed (msg:Error (compel/src/lib/infect.c:262): Unseizable non-zombie 2443832 found`
		// cgroup.UseCgroupFreezerIfAvailableForDump,

		// Only handles the namespaces that were actually created for the job by its launcher,
		// be it slurm's namespace plugin or a site's own (e.g. a PAM module)
		// https://github.com/SchedMD/slurm/blob/035cb8f0b5d1fb6a375b27f2ecde106b84473ed5/src/plugins/namespace/linux/namespace_linux.c#L112-L138
		namespaces.AddRecognizedExternalNamespacesForDump,
		filesystem.DumpPrivateMounts, // depends on the above
		filesystem.DumpScratchDir,

		network.LockNetworkBeforeDump,

		// Last of this plugin, so that its query-ext-files callback runs before those of the
		// adapters above. The callbacks of the core adapters (GPU, process, barrier) are
		// included later and run before it. CRIU waits for each reply before it dumps
		// memory, so the check of each seized task still comes before a memory dump.
		credentials.CheckCredentialsAfterSeize,
	}

	RestoreMiddleware types.Middleware[types.Restore] = types.Middleware[types.Restore]{
		defaults.FillMissingRestoreDefaults,
		validation.ValidateRestoreRequest,
		job.GetSlurmJobForRestore,
		job.RestoreSlurmScript,
		cgroup.ApplyCgroupsOnRestore,
		apptainer.StartHolderForRestore,

		// Mirrors how external namespaces were handled on dump
		namespaces.InheritRecognizedNamespacesForRestore,
		filesystem.RestorePrivateMounts,
		filesystem.RestoreScratchDir,

		network.UnlockNetworkAfterRestore,
	}
)
