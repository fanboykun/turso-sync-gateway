package upstream

import "syscall"

// See process_linux.go. tursodb can outlive a gateway that is ended forcibly.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
