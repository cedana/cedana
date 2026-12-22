package criu

// CRIU's own work between two of its notifications, as steps of the operation's trace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	PHASE_FREEZE       = "freeze"            // CRIU seizes the processes
	PHASE_NETWORK_LOCK = "network lock"      //
	PHASE_SCAN         = "process scan"      // of what they hold open, now that they can't change it
	PHASE_DUMP         = "process dump"      // their memory and state
	PHASE_RESUME       = "resume"            // they run again
	PHASE_STOP         = "stop"              // they don't: the dump was asked to end them
	PHASE_NAMESPACES   = "namespace restore" // of the first process, with its mounts
	PHASE_RESTORE      = "process restore"   // the processes, their memory and files
	PHASE_POST_RESTORE = "post-restore"      // what the container needs before they run: cgroups, hooks, GPU state
)

// scripts are the notifications that end the phase before them, with the phase that begins while
// their callbacks run and the one after. The others come in the middle of a phase.
var scripts = map[string]struct{ during, after string }{
	"pre-dump":        {after: PHASE_FREEZE},
	"network-lock":    {during: PHASE_NETWORK_LOCK, after: PHASE_NETWORK_LOCK},
	"query-ext-files": {during: PHASE_SCAN, after: PHASE_DUMP},
	"post-dump":       {after: PHASE_RESUME},

	"pre-restore":           {after: PHASE_NAMESPACES},
	"post-setup-namespaces": {after: PHASE_RESTORE},
	"skip-namespaces":       {after: PHASE_RESTORE},
	"post-restore":          {during: PHASE_POST_RESTORE, after: PHASE_POST_RESTORE},
	"pre-resume":            {during: PHASE_POST_RESTORE, after: PHASE_RESUME},
}

type phases struct {
	ctx     context.Context
	opts    *criu.CriuOpts
	dumping bool
	name    string // "" between phases
	start   time.Time
}

func (p *phases) begin(name string) {
	if name == PHASE_FREEZE {
		p.dumping = true
	}
	if name == PHASE_RESUME && p.dumping && !p.opts.GetLeaveRunning() {
		name = PHASE_STOP
	}
	p.name, p.start = name, time.Now()
}

func (p *phases) end(err error) {
	if p.name == "" {
		return
	}
	var bytes int64
	if p.name == PHASE_DUMP || p.name == PHASE_RESTORE {
		bytes = p.memory()
	}
	profiling.AddStep(p.ctx, p.name, p.start, bytes, err)
	if p.name == PHASE_RESUME && p.dumping && err == nil {
		if frozen, ok := p.frozen(); ok {
			log.Ctx(p.ctx).Info().Msgf("processes were frozen for %s", frozen.Round(10*time.Microsecond))
		}
	}
	p.name = ""
}

func (p *phases) notified(script string) {
	if s, ok := scripts[script]; ok && (s.during == "" || s.during != p.name) {
		p.end(nil)
		p.begin(s.during)
	}
}

func (p *phases) handled(script string) {
	if s, ok := scripts[script]; ok && s.after != p.name {
		p.end(nil)
		p.begin(s.after)
	}
}

// memory is the size of the memory in the images, not known when they are streamed.
func (p *phases) memory() (bytes int64) {
	images, _ := os.ReadDir(p.opts.GetImagesDir())
	for _, image := range images {
		if !strings.HasPrefix(image.Name(), "pages-") {
			continue
		}
		if info, err := image.Info(); err == nil {
			bytes += info.Size()
		}
	}
	return bytes
}

// STATS_FILE is where a dump leaves its statistics: two magic numbers and a size, then a StatsEntry,
// whose first field is the dump's.
const STATS_FILE = "stats-dump"

// frozen is how long the dump kept the processes from running, by CRIU's own clock: the first two
// fields of its statistics, the freezing itself and the time after it, in microseconds.
func (p *phases) frozen() (frozen time.Duration, ok bool) {
	stats, err := os.ReadFile(filepath.Join(p.opts.GetImagesDir(), STATS_FILE))
	if err != nil || len(stats) < 12 {
		return 0, false
	}
	_, _, n := protowire.ConsumeTag(stats[12:])
	if n < 0 {
		return 0, false
	}
	dump, n := protowire.ConsumeBytes(stats[12+n:])
	for n >= 0 && len(dump) > 0 {
		field, kind, size := protowire.ConsumeTag(dump)
		if size < 0 || kind != protowire.VarintType || field > 2 {
			break
		}
		us, more := protowire.ConsumeVarint(dump[size:])
		if more < 0 {
			break
		}
		frozen += time.Duration(us) * time.Microsecond
		dump, ok = dump[size+more:], true
	}
	return frozen, ok
}
