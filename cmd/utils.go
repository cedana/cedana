package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/style"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

func GetRevision() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return ""
}

// pathOf is the path that a flag names from where the command runs: the daemon, which opens it, runs
// somewhere else. One in a storage plugin (<scheme>://) is left as it is.
func pathOf(cmd *cobra.Command, flag flags.Flag) string {
	path, _ := cmd.Flags().GetString(flag.Full)
	if path == "" || strings.Contains(path, "://") {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// showProfiling prints the profiling data if profiling is enabled, and writes it as JSON to the
// profiling path if one is set. The data is always recorded, so a caller can take the JSON without
// the table.
func showProfiling(data *profiling.Data) {
	if data == nil {
		return
	}
	if config.Global.Profiling.Enabled {
		profiling.Print(data, features.Theme())
	}
	writeProfiling(data)
}

// writeProfiling is showProfiling without the table: of an operation that failed, or whose output
// is still another process's.
func writeProfiling(data *profiling.Data) {
	if data == nil {
		return
	}
	if path := config.Global.Profiling.Path; path != "" {
		if err := profiling.WriteJSON(path, data); err != nil {
			// A command's own outcome stands; just say the data is lost.
			fmt.Fprintf(os.Stderr, "cedana: writing profiling data to %s failed: %v\n", path, err)
		}
	}
}

func PrintHealthCheckResults(results []*daemon.HealthCheckResult) error {
	errorCount := 0
	warningCount := 0

	tableWriter := table.NewWriter()
	tableWriter.SetStyle(style.TableStyle)
	tableWriter.SetOutputMirror(os.Stdout)

	for _, result := range results {
		tableWriter.AppendSeparator()
		name := strings.ToUpper(result.Name)
		tableWriter.AppendRow(table.Row{text.Bold.Sprint(name), "", ""})
		for _, component := range result.Components {
			statusErr := style.NegativeColors.Sprint(style.CrossMark)
			statusWarn := style.WarningColors.Sprint(style.BulletMark)
			statusOk := style.PositiveColors.Sprint(style.TickMark)
			data := component.Data
			var status string
			if len(component.Errors) > 0 {
				status = statusErr
				data = style.NegativeColors.Sprint(data)
			} else if len(component.Warnings) > 0 {
				status = statusWarn
				data = style.WarningColors.Sprint(data)
			} else {
				status = statusOk
			}

			maxLinelen := 60
			rows := []table.Row{{component.Name, data, status}}
			for _, err := range component.Errors {
				errorCount++
				err = style.BreakLine(err, maxLinelen)
				err = style.DisabledColors.Sprint(err)
				if len(rows) == 1 && len(rows[0]) == 3 {
					rows[0] = append(rows[0], err)
					continue
				}
				rows = append(rows, table.Row{"", "", statusErr, err})
			}
			for _, warn := range component.Warnings {
				warningCount++
				warn = style.BreakLine(warn, maxLinelen)
				warn = style.DisabledColors.Sprint(warn)
				if len(rows) == 1 && len(rows[0]) == 3 {
					rows[0] = append(rows[0], warn)
					continue
				}
				rows = append(rows, table.Row{"", "", statusWarn, warn})
			}

			tableWriter.AppendRows(rows)
		}
	}

	tableWriter.Render()
	fmt.Println()

	if errorCount > 0 {
		if warningCount > 0 {
			return fmt.Errorf("failed with %d error(s) and %d warning(s)", errorCount, warningCount)
		}
		return fmt.Errorf("failed with %d error(s)", errorCount)
	} else if warningCount > 0 {
		fmt.Printf("Looks good, with %d warning(s).\n", warningCount)
	} else {
		fmt.Println("All good.")
	}

	return nil
}
