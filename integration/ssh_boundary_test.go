package integration_test

import (
	"bytes"
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/kart-io/goagent-harness/sandbox"
	"github.com/kart-io/goagent-harness/tools/coding"
	"github.com/kart-io/goagent/harness/env"
	"github.com/stretchr/testify/require"
)

func sshPolicy(e sandbox.Environment) sandbox.Policy {
	return sandbox.Policy{Mode: sandbox.WorkspaceWrite, Network: sandbox.NetworkDeny, WorkspaceRoot: e.Root()}
}

// 命令替换会吞掉路径末尾的换行，检查的就成了另一个路径。
func TestSSHNewlinePathsStayInWorkspace(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	fsys := e.FileSystem()
	_, code := f.sh(t, "mkdir -p /home/agent/外部 && echo 原文 > /home/agent/外部/机密 && cd "+e.Root()+" && mkdir link && ln -s /home/agent/外部 'link\n'")
	require.Zero(t, code)

	_, err := fsys.WriteFile(ctx, "link\n/新文件", []byte("越界"), env.WriteIntent{})
	require.ErrorIs(t, err, env.ErrOutsideWorkspace)
	_, _, err = fsys.ReadFile(ctx, "link\n/机密")
	require.ErrorIs(t, err, env.ErrOutsideWorkspace)
	require.ErrorIs(t, fsys.Remove(ctx, "link\n/机密"), env.ErrOutsideWorkspace)
	require.ErrorIs(t, fsys.Walk(ctx, "link\n", func(env.Info) error { return nil }), env.ErrOutsideWorkspace)
	out, _ := f.sh(t, "ls /home/agent/外部; cat /home/agent/外部/机密")
	require.Equal(t, "机密\n原文\n", out)

	// 名称带换行和反斜杠的普通文件照常读写，条件写也能比对版本。
	for _, name := range []string{"目录\n/文件\n", `反\斜杠`} {
		version, err := fsys.WriteFile(ctx, name, []byte("一"), env.WriteIntent{CreateIfAbsent: true})
		require.NoError(t, err)
		_, err = fsys.WriteFile(ctx, name, []byte("二"), env.WriteIntent{IfVersion: version})
		require.NoError(t, err, "%q", name)
		data, _, err := fsys.ReadFile(ctx, name)
		require.NoError(t, err)
		require.Equal(t, "二", string(data))
	}
	_, _, err = fsys.ReadFile(ctx, "a\x00b")
	require.ErrorIs(t, err, fs.ErrInvalid)
}

// 取消和断线在远端只表现为输入提前结束，不能把收到的一半当成完整内容。
func TestSSHInterruptedWriteKeepsOriginal(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	fsys := e.FileSystem()
	original := bytes.Repeat([]byte("原文"), 1000)
	large := bytes.Repeat([]byte("新"), 40<<20)
	attempt := func(write func() error) {
		t.Helper()
		_, err := fsys.WriteFile(ctx, "正文.txt", original, env.WriteIntent{})
		require.NoError(t, err)
		writeErr := write()
		time.Sleep(time.Second) // 远端脚本在会话断开后还会运行一会儿
		data, _, err := fsys.ReadFile(ctx, "正文.txt")
		require.NoError(t, err)
		if !bytes.Equal(data, large) && (writeErr == nil || !bytes.Equal(data, original)) {
			t.Fatalf("写入返回 %v，文件长度 %d，既不是原文也不是完整的新内容", writeErr, len(data))
		}
		out, _ := f.sh(t, "ls "+e.Root())
		require.Equal(t, "正文.txt\n", out, "不能留下临时文件")
	}
	for _, after := range []time.Duration{60, 120, 200, 300} {
		attempt(func() error {
			short, cancel := context.WithTimeout(ctx, after*time.Millisecond)
			defer cancel()
			_, err := fsys.WriteFile(short, "正文.txt", large, env.WriteIntent{})
			return err
		})
	}
	for _, after := range []time.Duration{100, 200, 300} {
		attempt(func() error {
			done := make(chan error, 1)
			go func() {
				_, err := fsys.WriteFile(ctx, "正文.txt", large, env.WriteIntent{})
				done <- err
			}()
			time.Sleep(after * time.Millisecond)
			f.dropConnections(t)
			return <-done
		})
	}
}

// 保护按真实路径判断：别名指向 .git 时，直接写和经过 coding 工作区写都要拒绝。
func TestSSHProtectedNamesFollowLinks(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	_, code := f.sh(t, "cd "+e.Root()+" && mkdir .git 真实 && echo 原文 > .git/config && ln -s .git 别名 && mkdir 子 && ln -s ../真实 子/.git")
	require.Zero(t, code)
	guarded := e.FileSystem().(sandbox.MutationProtector).WithProtectedNames(".git")
	for _, p := range []string{"别名/config", "子/.git/新"} {
		_, err := guarded.WriteFile(ctx, p, []byte("改写"), env.WriteIntent{})
		require.ErrorIs(t, err, sandbox.ErrDenied, p)
	}
	require.ErrorIs(t, guarded.Remove(ctx, "别名/config"), sandbox.ErrDenied)
	require.ErrorIs(t, guarded.Remove(ctx, "子/.git"), sandbox.ErrDenied)
	resolved, err := e.FileSystem().Resolve("别名/config")
	require.NoError(t, err)
	require.Equal(t, ".git/config", resolved, "与 LocalFS 一致，返回真实路径")
	// 链接本身不受保护，删除它不影响目标。
	require.NoError(t, guarded.Remove(ctx, "别名"))
	out, _ := f.sh(t, "cat "+e.Root()+"/.git/config")
	require.Equal(t, "原文\n", out)

	_, err = coding.New(e.FileSystem(), e.Executor())
	require.NoError(t, err)
}

func TestSSHWriteTargets(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	fsys := e.FileSystem()
	_, code := f.sh(t, "cd "+e.Root()+" && mkdir 目录 && echo 旧 > 真实 && chmod 600 真实 && ln -s 真实 链接 && mkfifo 管道")
	require.Zero(t, code)
	for _, p := range []string{"目录", "."} {
		_, err := fsys.WriteFile(ctx, p, []byte("x"), env.WriteIntent{})
		require.ErrorContains(t, err, "is a directory", p)
	}
	_, err := fsys.WriteFile(ctx, "管道", []byte("x"), env.WriteIntent{})
	require.ErrorContains(t, err, "is not a regular file")
	_, err = fsys.WriteFile(ctx, "链接", []byte("新"), env.WriteIntent{})
	require.NoError(t, err)
	out, _ := f.sh(t, "cd "+e.Root()+" && ls 目录; readlink 链接; cat 真实; stat -c ' %a' 真实")
	require.Equal(t, "真实\n新 600\n", out, "写入链接的目标，链接和权限不变")
	require.NoError(t, fsys.Remove(ctx, "链接"))
	_, _, err = fsys.ReadFile(ctx, "真实")
	require.NoError(t, err)
}

// 会话名额有限：读 FIFO 如果一直卡住，几次之后整个连接都不能用。
func TestSSHReadRejectsUnreadableTargets(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	fsys := e.FileSystem()
	_, code := f.sh(t, "cd "+e.Root()+" && mkdir 目录 && mkfifo 管道 && truncate -s 268435457 过大 && truncate -s 1M 正常")
	require.Zero(t, code)
	info, err := fsys.Stat(ctx, "管道")
	require.NoError(t, err)
	require.NotZero(t, info.Mode&fs.ModeNamedPipe)
	for range 12 {
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _, err = fsys.ReadFile(short, "管道")
		cancel()
		require.ErrorContains(t, err, "is not a regular file")
	}
	_, _, err = fsys.ReadFile(ctx, "目录")
	require.ErrorContains(t, err, "is a directory")
	require.NotErrorIs(t, err, fs.ErrNotExist)
	_, _, err = fsys.ReadFile(ctx, "过大")
	require.ErrorContains(t, err, "read limit")
	data, _, err := fsys.ReadFile(ctx, "正常")
	require.NoError(t, err)
	require.Len(t, data, 1<<20)
}

func TestSSHWalkSkipsUnreadableAndOrdersBySegment(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	fsys := e.FileSystem()
	_, code := f.sh(t, "cd "+e.Root()+" && mkdir -p a a-b 锁 && echo 1 > a/x && echo 1 > a/y && echo 1 > a-b/y && chmod 000 锁")
	require.Zero(t, code)
	defer f.sh(t, "chmod 700 "+e.Root()+"/锁")
	walk := func(skip string) []string {
		t.Helper()
		var seen []string
		require.NoError(t, fsys.Walk(ctx, ".", func(i env.Info) error {
			seen = append(seen, i.Path)
			if i.Path == skip {
				return fs.SkipDir
			}
			return nil
		}))
		return seen
	}
	require.Equal(t, []string{".", "a", "a/x", "a/y", "a-b", "a-b/y", "锁"}, walk(""))
	require.Equal(t, []string{".", "a", "a-b", "a-b/y", "锁"}, walk("a"))
	require.Equal(t, []string{".", "a", "a/x", "a-b", "a-b/y", "锁"}, walk("a/x"), "对文件返回 SkipDir 跳过所在目录余下的条目")
	require.Equal(t, []string{"."}, walk("."))
	require.ErrorIs(t, fsys.Walk(ctx, "锁", func(env.Info) error { return nil }), fs.ErrPermission)
}

func TestSSHKeyedOutputAndTimeout(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	ctx := context.Background()
	keyed := e.Executor().(sandbox.KeyedExecutor)
	run := func(key, script string, timeout time.Duration, limit int) (sandbox.KeyedResult, error) {
		return keyed.RunKeyed(ctx, sandbox.KeyedCommand{Key: key, Timeout: timeout, MaxOutput: limit, Command: shellOf(script)}, sshPolicy(e))
	}
	_, err := run("零超时", "echo x > 不该出现", 0, 0)
	require.ErrorContains(t, err, "positive timeout")

	res, err := run("写满后超时", "yes | head -c 6000000; sleep 60", 3*time.Second, 0)
	require.NoError(t, err)
	require.True(t, res.TimedOut, "输出写满也要保留超时标记")
	require.True(t, res.Truncated)
	require.Len(t, res.Output, 4<<20)

	res, err = run("小上限", "printf 一二三四", time.Minute, 6)
	require.NoError(t, err)
	require.True(t, res.Truncated)
	require.Equal(t, "一二", string(res.Output))
	res, err = run("正好写满", "printf 一二", time.Minute, 6)
	require.NoError(t, err)
	require.False(t, res.Truncated)
	require.Equal(t, "一二", string(res.Output))

	plain, err := e.Executor().Run(ctx, shellOf("yes | head -c 6000000"))
	require.NoError(t, err)
	require.True(t, plain.Truncated)
	require.Len(t, plain.Output, 4<<20)
}

// 后台进程拿着输出端时，已经成功的命令不能等到超时，也不能报成超时。
func TestSSHBackgroundProcessDoesNotHoldKeyedCommand(t *testing.T) {
	f := startSSHFixture(t)
	e, _ := f.create(t, false)
	keyed := e.Executor().(sandbox.KeyedExecutor)
	begin := time.Now()
	res, err := keyed.RunKeyed(context.Background(), sandbox.KeyedCommand{Key: "后台", Timeout: 30 * time.Second, Command: shellOf("setsid sleep 60 & echo 完成")}, sshPolicy(e))
	require.NoError(t, err)
	require.False(t, res.TimedOut)
	require.Zero(t, res.ExitCode)
	require.Equal(t, "完成", strings.TrimSpace(string(res.Output)))
	require.Less(t, time.Since(begin), 15*time.Second)
}
