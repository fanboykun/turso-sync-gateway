//go:build unix && !linux

package upstream

import "syscall"

// See process_linux.go. There is no parent-death signal here, so tursodb can
// outlive a gateway that is killed with SIGKILL.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
