package main

import (
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/plugins/storage-csx/csx"
)

var Version string = "dev"

// StorageTier is the kind of storage this plugin keeps dumps in, one of io's Tier constants.
var StorageTier string = cedana_io.TierNFS

var NewStorage = csx.NewStorage
