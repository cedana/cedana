package pjrt

// Names and paths that the daemon, the runc plugin and the PJRT worker of the tpu plugin share.
// The paths are inside the container.

const (
	PLUGIN_NAME   = "tpu"
	PLUGIN_DIR    = "/opt/cedana-pjrt" // read-only bind mounts of the 2 files of the tpu plugin
	LIBRARY_PATH  = PLUGIN_DIR + "/libcedana-pjrt.so"
	WORKER_PATH   = PLUGIN_DIR + "/cedana-pjrt-worker"
	SOCKET_DIR    = "/run/cedana-pjrt" // a tmpfs of mode 0700
	SOCKET_PATH   = SOCKET_DIR + "/pjrt.sock"
	CONTROL_PATH  = SOCKET_PATH + ".ctl"   // the worker listens here too, with --socket
	IMAGES_MOUNT  = SOCKET_DIR + "/images" // the checkpoint's images directory, during a dump or a restore
	IMAGES_SUBDIR = "tpu"                  // where older builds put the TPU state, read on restore only

	ENV_LIBRARY_PATH = "TPU_LIBRARY_PATH"   // JAX loads the proxy from here
	ENV_SOCKET       = "CEDANA_PJRT_SOCKET" // the proxy dials this socket
	ENV_REAL         = "CEDANA_PJRT_REAL"   // the libtpu.so of the image, for the worker
)
