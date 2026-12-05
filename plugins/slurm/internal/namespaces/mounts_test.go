package namespaces

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cedana/cedana/plugins/slurm/internal/scratch"
)

// The mounts of a job under job_container/tmpfs and of init, captured on SLURM 26.05.4
func loadMountinfo(t *testing.T, name string) []mount {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	mounts, err := parseMountinfo(file)
	if err != nil {
		t.Fatal(err)
	}
	return mounts
}

func TestSlurmMountsJobContainerTmpfs(t *testing.T) {
	job := loadMountinfo(t, "job_container_tmpfs-job.mountinfo")
	node := loadMountinfo(t, "job_container_tmpfs-init.mountinfo")

	got := slurmMounts(job, node, 1)
	byPath := map[string]PrivateMount{}
	for _, m := range got {
		byPath[m.Mountpoint] = m
	}
	if len(got) != 2 {
		t.Fatalf("expected /tmp and /dev/shm, got %+v", got)
	}

	tmp, ok := byPath["/tmp"]
	if !ok || tmp.FSType != "overlay" || tmp.Root != "/mnt/nvme/slurm-ns/1/.1/_tmp" {
		t.Errorf("/tmp: got %+v", tmp)
	}
	shm, ok := byPath["/dev/shm"]
	if !ok || shm.FSType != "tmpfs" || shm.Root != "/" {
		t.Errorf("/dev/shm: got %+v", shm)
	}
	// The job's /dev/shm replaces the node's
	for _, m := range node {
		if m.Mountpoint == "/dev/shm" && m.Device == shm.Device {
			t.Errorf("/dev/shm of the job has the node's device %s", m.Device)
		}
	}
}

func TestSlurmMountsNothingOfTheNode(t *testing.T) {
	node := loadMountinfo(t, "job_container_tmpfs-init.mountinfo")

	// A process in init's namespace has init's mounts
	if got := slurmMounts(node, node, 1); len(got) != 0 {
		t.Errorf("expected no private mount, got %+v", got)
	}
}

func TestSlurmMountsByPathAlone(t *testing.T) {
	job := loadMountinfo(t, "job_container_tmpfs-job.mountinfo")

	// Without the node's mounts, the path rule alone
	got := slurmMounts(job, nil, 1)
	if len(got) != 1 || got[0].Mountpoint != "/tmp" {
		t.Errorf("expected /tmp alone, got %+v", got)
	}
	// Another job's path is not this job's
	if got := slurmMounts(job, nil, 2); len(got) != 0 {
		t.Errorf("expected nothing for job 2, got %+v", got)
	}
}

func TestOwnMountNamespaceOf(t *testing.T) {
	job := loadMountinfo(t, "job_container_tmpfs-job.mountinfo")
	node := loadMountinfo(t, "job_container_tmpfs-init.mountinfo")

	own, err := ownMountNamespaceOf(job, node)
	if err != nil || !own {
		t.Errorf("job: expected its own mount namespace, got %v, %v", own, err)
	}
	own, err = ownMountNamespaceOf(node, node)
	if err != nil || own {
		t.Errorf("init: expected init's mount namespace, got %v, %v", own, err)
	}
	if _, err := ownMountNamespaceOf(nil, node); err == nil {
		t.Error("expected an error for a process with no mounts")
	}
}

// The private view the SLURM plugin mounts for scratch directories is Cedana's, never one of the
// job's private mounts, though it is a tmpfs the node has no mount of.
func TestSlurmMountsSkipScratchView(t *testing.T) {
	job := loadMountinfo(t, "job_container_tmpfs-job.mountinfo")
	node := loadMountinfo(t, "job_container_tmpfs-init.mountinfo")
	mounts, err := parseMountinfo(strings.NewReader(
		"2001 1344 0:999 / /scratch rw,nosuid,nodev - tmpfs cedana-scratch rw,size=1024k,mode=755,uid=2000\n" +
			"2002 2001 259:1 /scratch/slurm-1 /scratch/slurm-1 rw,relatime - ext4 /dev/nvme1n1p1 rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	if mounts[0].Source != scratch.VIEW_SOURCE || mounts[1].Source != "/dev/nvme1n1p1" {
		t.Fatalf("sources: %+v", mounts)
	}

	for _, m := range slurmMounts(append(job, mounts...), node, 1) {
		if m.Mountpoint == "/scratch" || m.Mountpoint == "/scratch/slurm-1" {
			t.Errorf("%s taken for a private mount of the job", m.Mountpoint)
		}
	}
}

func TestMountsBelow(t *testing.T) {
	mounts, err := parseMountinfo(strings.NewReader(
		"2001 1344 0:999 / /scratch rw,nosuid,nodev - tmpfs cedana-scratch rw\n" +
			"2002 2001 259:1 /scratch/slurm-1 /scratch/slurm-1 rw,relatime - ext4 /dev/nvme1n1p1 rw\n" +
			"2003 2002 0:50 / /scratch/slurm-1/data rw - nfs server:/data rw\n" +
			"2004 2003 259:1 /other /scratch/slurm-1/data/sub rw - ext4 /dev/nvme1n1p1 rw\n" +
			"2005 2001 259:1 /scratch/slurm-12 /scratch/slurm-12 rw - ext4 /dev/nvme1n1p1 rw\n" +
			"2006 2003 0:51 / /scratch/slurm-1/data rw - nfs server:/data2 rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	// The directory being a mount point itself (the view case) and a sibling whose name starts
	// the same don't count; a bind mount of the same filesystem and a mount listed twice do, once
	got := mountsBelow(mounts, "/scratch/slurm-1")
	if want := []string{"/scratch/slurm-1/data", "/scratch/slurm-1/data/sub"}; !slices.Equal(got, want) {
		t.Errorf("below /scratch/slurm-1: %q, want %q", got, want)
	}
	if got := mountsBelow(mounts, "/scratch/slurm-12"); len(got) != 0 {
		t.Errorf("below /scratch/slurm-12: %q, want none", got)
	}
}
