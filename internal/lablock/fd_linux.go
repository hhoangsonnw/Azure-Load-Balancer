package lablock

import "syscall"

func moveToFD(fd int) error {
	return syscall.Dup3(fd, FD, 0)
}
