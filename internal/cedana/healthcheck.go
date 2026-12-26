package cedana

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/criu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/version"
	"github.com/rs/zerolog/log"
)

const CRIU_EXPERIMENTAL_CHECKS = false

func (s *Server) HealthCheck(ctx context.Context, req *daemon.HealthCheckReq) (*daemon.HealthCheckResp, error) {
	return s.healthCheck(ctx, req), nil
}

func (s *Cedana) HealthCheck(ctx context.Context, req *daemon.HealthCheckReq) (*daemon.HealthCheckResp, error) {
	return s.healthCheck(s.lifetime, req), nil
}

func (s *Cedana) healthCheck(ctx context.Context, req *daemon.HealthCheckReq) *daemon.HealthCheckResp {
	checklist := types.Checklist{
		{
			Name: "criu",
			List: []types.Check{
				criu.CheckVersion(s.plugins),
				criu.CheckFeatures(s.plugins, CRIU_EXPERIMENTAL_CHECKS),
				criu.CheckInotify(),
			},
		},
	}
	if broken := plugins.Broken(); len(broken) > 0 {
		checklist = append(checklist, types.Checks{Name: plugins.LOAD_CHECK, List: []types.Check{checkLoaded(broken)}})
	}
	if req.Full {
		checklist = append(checklist, s.pluginChecklist()...)
	}
	if req.Storage != "" {
		checklist = append(checklist, checkStorage(req.Storage))
	}

	results := checklist.Run(ctx)

	logResults(results)

	parts := parts(s.plugins)
	return &daemon.HealthCheckResp{Results: append(results, shown(parts)), Parts: parts}
}

func (s *Cedana) pluginChecklist() types.Checklist {
	checklist := []types.Checks{}

	// Add health checks of the plugins released on their own
	external := s.externalChecks()
	for _, p := range plugins.Registry {
		if !p.External() || !s.plugins.IsInstalled(p.Name) {
			continue
		}
		checks := types.Checks{Name: p.Name, List: external[p.Name]}
		if strings.HasPrefix(p.Name, "criu/") {
			checks.List = append([]types.Check{
				checkPluginVersion(s.plugins, p.Name),
				criu.CheckPluginLibraries(s.plugins, p.Name),
			}, checks.List...)
		}
		if len(checks.List) > 0 {
			checklist = append(checklist, checks)
		}
	}

	// Add health checks from other plugins
	features.HealthChecks.IfAvailable(func(Name string, pluginChecks types.Checks) error {
		pluginChecks.Name = Name
		// Storage that checkpoints don't go to has no configuration to check
		if scheme, ok := strings.CutPrefix(Name, "storage/"); ok && !strings.HasPrefix(config.Global.Checkpoint.Dir, scheme+"://") {
			pluginChecks.List = nil
		}
		pluginChecks.List = slices.Insert(pluginChecks.List, 0, checkPluginVersion(s.plugins, Name))
		checklist = append(checklist, pluginChecks)
		return nil
	})

	return checklist
}

// checkLoaded has an error for each installed plugin that could not be loaded.
func checkLoaded(broken map[string]error) types.Check {
	return func(ctx context.Context) (components []*daemon.HealthCheckComponent) {
		for _, name := range slices.Sorted(maps.Keys(broken)) {
			components = append(components, &daemon.HealthCheckComponent{
				Name: name,
				Data: "not loaded",
				Errors: []string{fmt.Sprintf("%v. It must be of the same build as cedana (%s): install it again, or remove it with `cedana plugin remove %s`",
					broken[name], version.Version, name)},
			})
		}
		return components
	}
}

// Assumes plugin is installed
func checkPluginVersion(plugins plugins.Manager, plugin string) types.Check {
	return func(ctx context.Context) []*daemon.HealthCheckComponent {
		component := &daemon.HealthCheckComponent{Name: "version"}

		p := plugins.Get(plugin)
		component.Data = p.Version

		return []*daemon.HealthCheckComponent{component}
	}
}

func logResults(results []*daemon.HealthCheckResult) {
	for _, result := range results {
		for _, component := range result.Components {
			for _, warning := range component.Warnings {
				log.Warn().Str("check", result.Name).
					Str("component", component.Name).
					Str("data", component.Data).
					Str("warning", warning).
					Msg("health check warning")
			}
			for _, error := range component.Errors {
				log.Warn().Str("check", result.Name).
					Str("component", component.Name).
					Str("data", component.Data).
					Str("error", error).
					Msg("health check warning")
			}
			if len(component.Warnings)+len(component.Errors) == 0 {
				log.Debug().Str("check", result.Name).
					Str("component", component.Name).
					Str("data", component.Data).
					Msg("health check succeeded")
			}
		}
	}
}

// parts are the components on this machine, as a restore compares a dump's parts with them.
func parts(manager plugins.Manager) map[string]*daemon.Part {
	installed, err := manager.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("components are listed without the plugins: they could not be listed")
	}
	components := manifest.Machine(installed)
	if left := plugins.NotEntitled(); len(left) > 0 {
		components[manifest.PartCedana].Facts[manifest.FactNotEntitled] = &daemon.Fact{Values: left}
	}
	return components
}

// shown lists the components as a result of the health check, so they are printed with it.
func shown(parts map[string]*daemon.Part) *daemon.HealthCheckResult {
	result := &daemon.HealthCheckResult{Name: "compatibility"}
	for name, part := range parts {
		data := part.GetVersion()
		if part.GetFormat() != 0 {
			data += fmt.Sprintf(", format %d", part.GetFormat())
		}
		for _, fact := range slices.Sorted(maps.Keys(part.GetFacts())) {
			data += fmt.Sprintf(", %s %s", fact, strings.Join(part.GetFacts()[fact].GetValues(), " "))
		}
		result.Components = append(result.Components, &daemon.HealthCheckComponent{Name: name, Data: data})
	}
	slices.SortFunc(result.Components, func(a, b *daemon.HealthCheckComponent) int { return strings.Compare(a.Name, b.Name) })
	return result
}
