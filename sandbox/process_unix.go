//go:build unix

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func isolate(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return kill(c) }
}
func kill(c *exec.Cmd) error {
	if c.Process == nil {
		return nil
	}
	pid := c.Process.Pid
	// 主进程已回收而编号还在，说明编号被新进程复用：只要原进程组还有成员，内核就不会复用它。此时没有要清理的，不能误杀别人。
	if errors.Is(c.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return os.ErrProcessDone
}
