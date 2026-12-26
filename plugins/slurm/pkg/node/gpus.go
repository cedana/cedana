// Package node is what cedana-slurm's helper says of a node, which is in packages of this
// repository that it can't import.
package node

import "github.com/cedana/cedana/internal/cedana/gpu"

// GPUs lists the node's GPUs, for helper.Helper.
var GPUs = gpu.Devices
