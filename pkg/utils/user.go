package utils

import (
	"os"
	"syscall"
)

func GetCredentials() (*syscall.Credential, error) {
	uid := os.Getuid()
	gid := os.Getgid()
	groups, err := os.Getgroups()
	if err != nil {
		return nil, err
	}
	return &syscall.Credential{
		Uid:    uint32(uid),
		Gid:    uint32(gid),
		Groups: IntToUint32Slice(groups),
	}, nil
}

func IsRootUser() bool {
	return os.Geteuid() == 0
}
