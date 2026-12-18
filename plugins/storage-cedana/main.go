package main

import (
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/storage-cedana/propagator"
)

///////////////////////////
//// Exported Features ////
///////////////////////////

// loaded from ldflag definitions
var Version string = "dev"

// CheckpointFormat is what this plugin's part of a dump looks like. Raise it only when it starts
// writing something its older releases cannot read; a node restores formats up to 4 behind its own.
var CheckpointFormat uint32 = 1

// StorageTier is the kind of storage this plugin keeps dumps in, one of io's Tier constants.
var StorageTier string = cedana_io.TierObject

var NewStorage = propagator.NewStorage

var HealthChecks types.Checks = types.Checks{
	List: []types.Check{
		propagator.CheckConfig(),
	},
}
