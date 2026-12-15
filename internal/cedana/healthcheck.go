package cedana

import (
	"context"
	"github.com/cedana/cedana/pkg/manifest"
	"slices"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/criu"
	"github.com/cedana/cedana/internal/cedana/streamer"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
)

const CRIU_EXPERIMENTAL_CHECKS = false

func (s *Server) HealthCheck(ctx context.Context, req *daemon.HealthCheckReq) (*daemon.HealthCheckResp, error) {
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

	if req.Full {
		checklist = append(checklist, s.pluginChecklist()...)
	}

	results := checklist.Run(ctx)

	logResults(results)

	facts := facts(s.plugins)
	return &daemon.HealthCheckResp{Results: append(results, shown(facts)), Facts: facts}, nil
}

func (s *Cedana) HealthCheck(ctx context.Context, req *daemon.HealthCheckReq) (*daemon.HealthCheckResp, error) {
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

	if req.Full {
		checklist = append(checklist, s.pluginChecklist()...)
	}

	results := checklist.Run(s.lifetime)

	logResults(results)

	facts := facts(s.plugins)
	return &daemon.HealthCheckResp{Results: append(results, shown(facts)), Facts: facts}, nil
}

func (s *Cedana) pluginChecklist() types.Checklist {
	checklist := []types.Checks{}

	// Add a health check for every installed criu/* plugin
	for _, p := range plugins.Registry {
		if !strings.HasPrefix(p.Name, "criu/") || !s.plugins.IsInstalled(p.Name) {
			continue
		}
		checks := types.Checks{
			Name: p.Name,
			List: []types.Check{
				checkPluginVersion(s.plugins, p.Name),
				criu.CheckPluginLibraries(s.plugins, p.Name),
			},
		}
		if p.Name == "criu/cuda" {
			checks.List = append(checks.List,
				criu.CheckCriuForCuda(s.plugins),
				criu.CheckCudaDriverVersion(),
			)
		}
		checklist = append(checklist, checks)
	}

	// Add a GPU health check if plugin is installed
	if s.plugins.IsInstalled("gpu") {
		checklist = append(checklist, s.gpus.Checks())
	}

	// Add a streamer health check if plugin is installed
	if s.plugins.IsInstalled("streamer") {
		checklist = append(checklist, streamer.Checks(s.plugins))
	}

	// Add health checks from other plugins
	features.HealthChecks.IfAvailable(func(Name string, pluginChecks types.Checks) error {
		pluginChecks.Name = Name
		pluginChecks.List = slices.Insert(pluginChecks.List, 0, checkPluginVersion(s.plugins, Name))
		checklist = append(checklist, pluginChecks)
		return nil
	})

	return checklist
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

// facts are this machine's, as a restore compares a dump's with them.
func facts(manager plugins.Manager) map[string]*daemon.HealthFact {
	installed, err := manager.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("facts are without the plugins: they could not be listed")
	}
	facts := map[string]*daemon.HealthFact{}
	for name, fact := range manifest.Facts(installed) {
		facts[name] = &daemon.HealthFact{Values: fact.GetValues()}
	}
	return facts
}

// shown lists the facts as a result of the health check, so they are printed with it.
func shown(facts map[string]*daemon.HealthFact) *daemon.HealthCheckResult {
	result := &daemon.HealthCheckResult{Name: "facts"}
	for name, fact := range facts {
		result.Components = append(result.Components, &daemon.HealthCheckComponent{Name: name, Data: strings.Join(fact.GetValues(), ", ")})
	}
	slices.SortFunc(result.Components, func(a, b *daemon.HealthCheckComponent) int { return strings.Compare(a.Name, b.Name) })
	return result
}
