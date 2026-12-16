package main

import "github.com/cedana/cedana/plugins/storage-csx/csx"

var Version string = "dev"

// CheckpointFormat is what this plugin's part of a dump looks like. Raise it only when it starts
// writing something its older releases cannot read; a node restores formats up to 4 behind its own.
var CheckpointFormat uint32 = 1

var NewStorage = csx.NewStorage
