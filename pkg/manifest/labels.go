package manifest

// Labels a node's helper puts on the dumps of a checkpoint, so that the checkpoint can be put
// back together from the manifests in storage alone.
const (
	LabelStreams        = "cedana.ai/streams"         // the files of a streamed dump, comma-separated; the dump itself adds it
	LabelCheckpoint     = "cedana.ai/checkpoint"      // id; the dumps of one checkpoint share it
	LabelCheckpointName = "cedana.ai/checkpoint-name" //
	LabelOperation      = "cedana.ai/operation"       // id of the operation that wrote it
	LabelPolicy         = "cedana.ai/policy"          // the policy that asked for it, if one did
	LabelNode           = "cedana.ai/node"            //
	LabelTask           = "cedana.ai/task"            // id
	LabelTaskName       = "cedana.ai/task-name"       //
	LabelVouched        = "cedana.ai/vouched"         // where users can write manifests: root's word, which any node can check, on what the dump is of
	LabelSpec           = "cedana.ai/spec"            // the scheduler's own description of the execution, to restore from
	LabelWorkload       = "cedana.ai/workload"        // the workload and the execution dumped, with its cluster, as JSON
	LabelLabels         = "cedana.ai/labels"          // the labels the checkpoint was asked for with, as JSON
)
