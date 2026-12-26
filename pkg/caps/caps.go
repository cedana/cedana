// Package caps reads the capabilities a process holds, from /proc, and gives them to files.
package caps

import (
	"bufio"
	"encoding/binary"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// HasPermitted tells whether we hold the capability in our permitted set, from which
// a child can be given it. Taken for no on anything unexpected.
func HasPermitted(c int) bool {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return false
	}
	defer f.Close()
	return PermittedHave(f, c)
}

// PermittedHave reads the CapPrm line of a /proc/<pid>/status, and tells whether the
// capability is in it.
func PermittedHave(status io.Reader, c int) bool {
	scanner := bufio.NewScanner(status)
	for scanner.Scan() {
		value, ok := strings.CutPrefix(scanner.Text(), "CapPrm:")
		if !ok {
			continue
		}
		mask, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		if err != nil || c < 0 || c >= 64 {
			return false
		}
		return mask&(1<<uint(c)) != 0
	}
	return false
}

// SetFile gives a file capabilities, which whoever runs it has by it (setcap's =ep).
func SetFile(path string, capabilities ...int) error {
	const revision2, effective = 0x02000000, 1 // linux/capability.h
	var permitted [2]uint32
	for _, c := range capabilities {
		permitted[c/32] |= 1 << (c % 32)
	}
	// struct vfs_cap_data: the permitted and the inheritable ones, 32 at a time
	data, err := binary.Append(nil, binary.LittleEndian, []uint32{revision2 | effective, permitted[0], 0, permitted[1], 0})
	if err != nil {
		return err
	}
	return unix.Setxattr(path, "security.capability", data, 0)
}
