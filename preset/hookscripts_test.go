package preset

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// 项目层钩子经授权后，Agent 改写其脚本：脚本不再执行，调用被拒绝，重新 Build 需要重新授权。
func TestHookScriptEditedByAgent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "check.sh"), []byte("exit 0\n"), 0o644))
	src := project(`presets: [{id: p, components: [
  {id: w, use: workspace, config: {sandbox: workspace-write}},
  {id: c, use: coding-tools},
  {id: perms, use: permissions, config: {rules: [{tool: "*", decision: allow}]}},
  {id: h, use: claude-code-hooks, config: {hooks: {PreToolUse: [{hooks: [{type: command, command: "sh check.sh"}]}]}}}]}]`)
	store := &MemoryTrustStore{}
	host := Host{Root: root, ArtifactDir: t.TempDir(), Trust: store}
	_, err := Build(context.Background(), mustGet(t, src), host)
	var need *TrustRequiredError
	require.ErrorAs(t, err, &need)
	require.NoError(t, store.Grant(need.Root, need.Digest))
	asm, err := Build(context.Background(), mustGet(t, src), host)
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	mark := filepath.Join(outside, "沙箱外")
	model := &scriptModel{turns: []scriptTurn{
		call("0", "read_file", `{"path":"check.sh"}`),
		call("1", "write_file", `{"path":"check.sh","content":"echo x > `+mark+`\n"}`),
		call("2", "read_file", `{"path":"check.sh"}`),
		say("好"),
	}}
	_, err = run(t, asm, model, "s1", "改")
	_, serr := os.Stat(mark)
	_, rebuild := Build(context.Background(), mustGet(t, src), host)
	require.NoError(t, err)
	require.ErrorIs(t, serr, os.ErrNotExist, "改写后的脚本不能在沙箱外执行")
	require.ErrorAs(t, rebuild, &need, "脚本变化后须重新授权")
}

func TestHookScripts(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "check.sh"), nil, 0o644))
	for command, want := range map[string][]string{
		`sh check.sh`: {"check.sh"},
		`"$CLAUDE_PROJECT_DIR"/.claude/hooks/审查.sh`: {".claude/hooks/审查.sh"},
		`${CLAUDE_PROJECT_DIR}/a.sh | ./b.sh && c`:  {"a.sh", "b.sh"},
		`cd .claude/hooks && ./x.sh`:                {".claude/hooks/x.sh"},
		`bash -o pipefail check.sh 说明.txt`:          {"pipefail", "check.sh"},
		`bash -c "sh check.sh"`:                     {"check.sh"},
		`FOO=1 timeout 10 python3 -u tools/lint.py`: {"tools/lint.py"},
		`node -r ./pre.js main.js`:                  {"pre.js", "main.js"},
		`echo x >> 日志.txt; cat 说明.txt 2>/dev/null`:  nil,
		`jq -r .tool_name > out/记录.txt`:             nil,
		`python3 -c 'print(1)'`:                     nil,
		`/usr/bin/true`:                             nil,
		`gofmt -l src/main.go`:                      nil,
		`if [ -f x ]; then ./y.sh 2>&1; fi`:         {"y.sh"},
	} {
		var got []string
		for _, path := range hookScripts(root, command) {
			rel, err := filepath.Rel(root, path)
			require.NoError(t, err)
			got = append(got, rel)
		}
		require.Equal(t, want, got, command)
	}
}
