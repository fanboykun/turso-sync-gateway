package upstream

import "syscall"

// The child gets its own process group so that Ctrl-C reaches only the gateway,
// which then drains requests before stopping tursodb.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
