package apptainer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestInspectOverlayModesAndRefusals(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	fuseDir := setupFakeProc(t, procRoot, 302, 300, "fuse-overlayfs", uid)

	// 1. --writable-tmpfs via fuse-overlayfs.
	upperRel := "var/lib/apptainer/mnt/session/tmpfs/upper"
	upperHost := filepath.Join(starterDir, "root", upperRel)
	if err := os.MkdirAll(upperHost, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upperHost, "file.txt"), []byte("hello-overlay"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00lowerdir=/lower,upperdir=/"+upperRel+",workdir=/work\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	fuseMountinfo := "1914 1730 0:115 / / rw,nosuid,nodev - fuse fuse rw,user_id=1001\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(fuseMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}

	spec, err := InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil {
		t.Fatalf("writable-tmpfs: %v", err)
	}
	if spec == nil || spec.Mode != OverlayWritableTmpfs || spec.Backend != "fuse-overlayfs" || spec.UpperBytes != 13 {
		t.Fatalf("unexpected writable-tmpfs spec: %+v", spec)
	}

	// Enforce CEDANA_APPTAINER_OVERLAY_MAX_SIZE refusal.
	t.Setenv(OverlayMaxSizeEnv, "8")
	_, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "exceeding limit 8") {
		t.Fatalf("expected oversize refusal, got %v", err)
	}
	t.Setenv(OverlayMaxSizeEnv, "")

	// 2. Kernel overlay backend.
	kernelMountinfo := "1914 1730 0:115 / / rw - overlay overlay rw,lowerdir=/low,upperdir=/" + upperRel + ",workdir=/work\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(kernelMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil || spec == nil || spec.Backend != "overlay" {
		t.Fatalf("kernel overlay: spec=%+v err=%v", spec, err)
	}

	// 3. Read-only --overlay <img.ext3>:ro accepted without copying.
	roImg := filepath.Join(t.TempDir(), "ro.ext3")
	if err := os.WriteFile(roImg, []byte("ext3"), 0o644); err != nil {
		t.Fatal(err)
	}
	plainMountinfo := "1914 1730 0:115 / / ro - fuse.squashfuse_ll squashfuse_ll ro\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(plainMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--overlay", roImg + ":ro"}})
	if err != nil || spec == nil || spec.Mode != OverlayReadOnly || len(spec.ReadOnlyPaths) != 1 {
		t.Fatalf("read-only overlay: spec=%+v err=%v", spec, err)
	}

	// 4. Writable directory --overlay <dir> accepted.
	ovDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ovDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--bind", "/scratch", "--overlay", ovDir}})
	if err != nil || spec == nil || spec.Mode != OverlayWritableDir || spec.OriginalArgIndex != 2 {
		t.Fatalf("writable dir overlay: spec=%+v err=%v", spec, err)
	}

	// 5. Mutable ext3 --overlay <file> refused.
	_, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--overlay", roImg}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected mutable ext3 refusal, got %v", err)
	}

	// 6. --writable flag refused.
	_, err = InspectOverlay(301, 300, &LaunchRecord{ContainerArgs: []string{"--writable"}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected --writable refusal, got %v", err)
	}

	// 7. fuse.fuse2fs root refused.
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte("1 2 0:9 / / rw - fuse.fuse2fs fuse2fs rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = InspectOverlay(301, 300, &LaunchRecord{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected fuse2fs refusal, got %v", err)
	}
}
