package keys

const (
	// GPU_HOST_SHM_MOUNT_POINT is the canonical alternate bind-mount target where an
	// isolated container exposes host /dev/shm when its own /dev/shm is private.
	GPU_HOST_SHM_MOUNT_POINT = "/cedana-host-shm"

	// GPU_SHM_DIR_ENV names the environment variable telling container GPU shims where
	// host /dev/shm is mounted inside the container.
	GPU_SHM_DIR_ENV = "CEDANA_GPU_SHM_DIR"
)
