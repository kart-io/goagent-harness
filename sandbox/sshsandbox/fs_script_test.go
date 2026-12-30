package sshsandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 报告成功前必须先同步内容、再同步目录；用替身 sync 记录调用时目标是否已经替换。
func TestScriptsSyncBeforeReportingSuccess(t *testing.T) {
	for _, tool := range []string{"sh", "flock", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("缺少 %s", tool)
		}
	}
	dir, bin := t.TempDir(), t.TempDir()
	target, log := filepath.Join(dir, "订单.txt"), filepath.Join(bin, "log")
	require.NoError(t, os.WriteFile(target, []byte("旧"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sync"), []byte(`#!/bin/sh
[ -e "$1" ] || exit 1
if [ -d "$1" ]; then kind=dir; else kind=file; fi
printf '%s %s\n' "$kind" "$(cat "$TARGET" 2>/dev/null)" >> "$LOG"
`), 0o700)) //nolint:gosec // 替身必须可执行。
	run := func(input, script string, args ...string) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{"-c", script, "test"}, args...)...) //nolint:gosec // 执行本包的固定脚本。
		cmd.Stdin = strings.NewReader(input)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TARGET="+target, "LOG="+log)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run("已发货", writeScript, target, "0", "", "", filepath.Join(bin, "lock"), strconv.Itoa(len("已发货")))
	run("", removeScript, target)
	got, err := os.ReadFile(log) //nolint:gosec // 测试目录内的文件。
	require.NoError(t, err)
	require.Equal(t, "file 旧\ndir 已发货\ndir \n", string(got))
}
