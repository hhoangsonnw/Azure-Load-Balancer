package lablock

import "syscall"

func moveToFD(fd int) error {
	return syscall.Dup2(fd, FD)
}
