//go:build unix

package sandbox

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 命令已回收、进程组已空后，系统可能把编号分给无关进程，清理时不能误杀它。
func TestKillProcessGroupSparesReusedPID(t *testing.T) {
	victim := exec.Command("sleep", "30")
	victim.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, victim.Start())
	exited := make(chan struct{})
	go func() { _ = victim.Wait(); close(exited) }()
	defer func() { _ = victim.Process.Kill(); <-exited }()

	cmd := exec.CommandContext(t.Context(), "true")
	isolate(cmd)
	require.NoError(t, cmd.Run())
	cmd.Process.Pid = victim.Process.Pid // 模拟编号被无关进程组长复用
	require.ErrorIs(t, kill(cmd), os.ErrProcessDone)
	select {
	case <-exited:
		t.Fatal("无关进程被误杀")
	case <-time.After(200 * time.Millisecond):
	}
}

// 命令已回收但同组后台进程仍在时，仍须清理。
func TestKillProcessGroupCleansBackgroundAfterReap(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30 >/dev/null 2>&1 &")
	isolate(cmd)
	require.NoError(t, cmd.Run())
	require.NoError(t, kill(cmd))
	require.Eventually(t, func() bool { return syscall.Kill(-cmd.Process.Pid, 0) != nil }, 5*time.Second, 10*time.Millisecond)
}
