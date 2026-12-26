package main

import (
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/storage-s3/s3"
)

///////////////////////////
//// Exported Features ////
///////////////////////////

// loaded from ldflag definitions
var Version string = "dev"

// StorageTier is the kind of storage this plugin keeps dumps in, one of io's Tier constants.
var StorageTier string = cedana_io.TierObject

var NewStorage = s3.NewStorage

var HealthChecks types.Checks = types.Checks{
	List: []types.Check{
		s3.CheckConfig(),
	},
}
