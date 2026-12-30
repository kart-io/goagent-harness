package coding

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kart-io/goagent/harness/env"
	"github.com/kart-io/goagent/interfaces"
	"github.com/stretchr/testify/require"
)

func TestFileChangeJournalRoundTrip(t *testing.T) {
	ctx := context.Background()
	j := FileChangeJournal{Path: filepath.Join(t.TempDir(), "sub", "changes.json")}

	got, err := j.Load(ctx)
	require.NoError(t, err)
	require.Empty(t, got, "文件不存在即没有记录")

	want := []env.Change{{Path: "a.go"}, {Path: "b/new.go", Created: true}}
	require.NoError(t, j.Save(ctx, want))
	got, err = j.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)

	require.NoError(t, j.Save(ctx, nil))
	_, err = os.Stat(j.Path)
	require.True(t, os.IsNotExist(err), "清单为空时删除文件")
	require.NoError(t, j.Save(ctx, nil), "重复清空不报错")
}

func TestFileChangeJournalRejectsCorruptAndUnknownVersion(t *testing.T) {
	for name, body := range map[string]string{"损坏": "{not json", "未知版本": `{"version":9,"changes":[]}`} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "changes.json")
			require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			_, err := FileChangeJournal{Path: p}.Load(context.Background())
			require.Error(t, err)
			_, err = NewWorkspace(t.TempDir(), WithChangeJournal(FileChangeJournal{Path: p}))
			require.ErrorContains(t, err, "change journal")
		})
	}
}

// H-02：重建 Workspace 后改动清单保留；重启前的改动不能 Revert，本进程新的改动仍可。
func TestWorkspaceChangesSurviveRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	journal := FileChangeJournal{Path: filepath.Join(t.TempDir(), "changes.json")}
	open := func() *Workspace {
		w, err := NewWorkspace(root, WithChangeJournal(journal))
		require.NoError(t, err)
		return w
	}

	w := open()
	mustSucceed(t, w, ToolWriteFile, map[string]any{"path": "a.txt", "content": "one"})
	require.Equal(t, []env.Change{{Path: "a.txt", Created: true}}, w.Changes())

	w = open()
	require.Equal(t, []env.Change{{Path: "a.txt", Created: true}}, w.Changes(), "重启后仍报告改动")

	mustSucceed(t, w, ToolReadFile, map[string]any{"path": "a.txt"})
	mustSucceed(t, w, ToolWriteFile, map[string]any{"path": "b.txt", "content": "two"})
	require.Equal(t, []env.Change{{Path: "a.txt", Created: true}, {Path: "b.txt", Created: true}}, w.Changes())

	err := w.Revert(ctx, "a.txt")
	require.ErrorContains(t, err, "before the last restart")
	require.FileExists(t, filepath.Join(root, "a.txt"), "重启前的改动不被回滚")
	require.Len(t, w.Changes(), 2)

	require.NoError(t, w.Revert(ctx, "b.txt"))
	require.NoFileExists(t, filepath.Join(root, "b.txt"))
	loaded, err := journal.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, []env.Change{{Path: "a.txt", Created: true}}, loaded, "回滚后日志同步")

	require.ErrorContains(t, w.Revert(ctx), "before the last restart", "全部回滚时同样报告无法恢复的路径")
}

func TestWorkspaceWithoutJournalForgetsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	w, err := NewWorkspace(root)
	require.NoError(t, err)
	mustSucceed(t, w, ToolWriteFile, map[string]any{"path": "a.txt", "content": "one"})
	w, err = NewWorkspace(root)
	require.NoError(t, err)
	require.Empty(t, w.Changes(), "未配置日志时重启后记录清空（已声明的限制）")
}

// linter 撤销后的写入不留改动记录，日志随之同步。
func TestJournalFollowsLinterUndo(t *testing.T) {
	journal := FileChangeJournal{Path: filepath.Join(t.TempDir(), "changes.json")}
	w := newTestWorkspace(t, WithChangeJournal(journal), WithLinter(func(p string) []string { return []string{"sh", "-c", "exit 1", p} }))
	mustReject(t, w, ToolWriteFile, map[string]any{"path": "n.txt", "content": "x"}, "linter failed")
	loaded, err := journal.Load(context.Background())
	require.NoError(t, err)
	require.Empty(t, loaded)
}

// 写入已落盘、linter 运行期间崩溃（以此刻重建 Workspace 模拟）：重启后仍能看到改动。
func TestChangeJournalRecordsBeforeLinter(t *testing.T) {
	root := t.TempDir()
	journal := FileChangeJournal{Path: filepath.Join(t.TempDir(), "changes.json")}
	var afterCrash []env.Change
	w, err := NewWorkspace(root, WithChangeJournal(journal), WithLinter(func(string) []string {
		restarted, err := NewWorkspace(root, WithChangeJournal(journal))
		require.NoError(t, err)
		afterCrash = restarted.Changes()
		return nil
	}))
	require.NoError(t, err)
	for _, tool := range w.Tools() {
		if tool.Name() == ToolWriteFile {
			_, err = tool.Invoke(context.Background(), &interfaces.ToolInput{Args: map[string]any{"path": "主程序.go", "content": "package main\n"}})
			require.NoError(t, err)
		}
	}
	require.Equal(t, []env.Change{{Path: "主程序.go", Created: true}}, afterCrash)
}
