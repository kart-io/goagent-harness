package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/llm"
	"github.com/stretchr/testify/require"
)

// 评测流水线的离线测试：docker 换成脚本，镜像里的 /testbed 换成本地 git 仓库，Agent 子进程换成本测试程序。
// git、补丁生成与应用是真实的；官方镜像、模型请求与 native 沙箱不在覆盖范围内。

const fakeWorkerEnv = "SWEBENCH_FAKE_WORKER"

// TestMain 在被 runAgent 当作 worker 启动时扮演 Agent。
func TestMain(m *testing.M) {
	mode := os.Getenv(fakeWorkerEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	dir := ""
	for i, a := range os.Args {
		if a == "-dir" {
			dir = os.Args[i+1]
		}
	}
	must := func(err error) {
		if err != nil {
			fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "repo", "calc.go"), []byte(fixedSource), 0o644))
	must(os.WriteFile(filepath.Join(dir, "repo", "新增.go"), []byte("package calc\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "model_calls"), []byte("3"), 0o644))
	if mode == "fail" {
		fmt.Println("前面的输出")
		fatal(errors.New("[LLM_REQUEST] 503"))
	}
	fmt.Println(os.Getenv("GOTOOLCHAIN"), os.Getenv("GOPATH"))
	os.Exit(0)
}

const (
	brokenSource = "package calc\n\nfunc Add(a, b int) int { return a - b }\n"
	fixedSource  = "package calc\n\nfunc Add(a, b int) int { return a + b }\n"
	evalScript   = `if grep -q 'a + b' calc.go; then echo '--- PASS: TestAdd (0.00s)'; else echo '--- FAIL: TestAdd (0.00s)'; fi
echo '--- PASS: TestKeep (0.00s)'
`
	// 支持被测代码用到的三种调用：image inspect、pull 与 run。run 在仓库副本里执行脚本，容器内的路径换成宿主路径。
	fakeDocker = `#!/bin/sh
echo "$*" >> "$FAKE_DIR/docker.log"
case "$1" in
image) [ "$3" = 本地镜像 ]; exit ;;
pull) [ "$3" = 坏镜像 ] && { echo "manifest unknown"; exit 1; }; exit 0 ;;
esac
shift 2
host=
if [ "$1" = -v ]; then host=${2%%:/*}; shift 2; fi
case "$4" in *GOVERSION*) cat "$FAKE_DIR/goversion"; exit ;; esac
work=$(mktemp -d "$FAKE_DIR/c.XXXXXX")
cp -R "$FAKE_DIR/testbed/." "$work"
"$2" "$3" "$(printf '%s' "$4" | sed "s#/testbed#$work#g; s#/eval/#$host/#g; s#/out#$host#g")"
`
)

// set 改写命令行参数等包级变量，测试结束时恢复。
func set[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=测试", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

// newBench 准备假 docker 与有 bug 的仓库，返回题目和假 docker 的目录。
func newBench(t *testing.T) (Instance, string) {
	t.Helper()
	for _, tool := range []string{"git", "bash", "sh", "sed", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("需要 %s", tool)
		}
	}
	dir := t.TempDir()
	write := func(name, content string, perm os.FileMode) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), perm))
	}
	write("bin/docker", fakeDocker, 0o755)
	write("goversion", "镜像的欢迎信息\ngo1.23.8\n", 0o644)
	write("testbed/calc.go", brokenSource, 0o644)
	repo := filepath.Join(dir, "testbed")
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "初始提交")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	write("testbed/calc.go", fixedSource, 0o644)
	gold := gitIn(t, repo, "diff") + "\n"
	gitIn(t, repo, "checkout", "-q", "calc.go")
	// 镜像里原有的未跟踪文件，补丁再新建它们会应用失败。
	write("testbed/calc.test", "编译产物", 0o644)
	write("testbed/测试 数据.txt", "未跟踪", 0o644)

	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	out := filepath.Join(dir, "结果")
	require.NoError(t, os.MkdirAll(out, 0o755))
	set(t, outDir, out)
	set(t, goEnv, filepath.Join(out, "goenv"))
	return Instance{InstanceID: "示例__计算-1", Image: "镜像/" + t.Name(), BaseCommit: base, Patch: gold, EvalScript: evalScript,
		FailToPass: tests{"TestAdd"}, PassToPass: tests{"TestKeep"}}, dir
}

func TestEvaluateGoldAndEmpty(t *testing.T) {
	inst, _ := newBench(t)
	gold := evaluate(inst, "gold", 1, nil)
	require.Empty(t, gold.Error)
	require.True(t, gold.Resolved, "%+v", gold)
	require.Equal(t, CatResolved, gold.Category)

	empty := evaluate(inst, "empty", 1, nil)
	require.False(t, empty.Resolved, "没有补丁时应判未解决")
	require.Equal(t, map[string]string{"TestAdd": "FAIL"}, empty.FailToPass)
	require.Equal(t, CatNoPatch, empty.Category)

	data, err := os.ReadFile(filepath.Join(*outDir, inst.InstanceID, "gold-1", "result.json"))
	require.NoError(t, err)
	var saved Result
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Equal(t, gold, saved)
}

func TestEvaluateReportsFailures(t *testing.T) {
	inst, dir := newBench(t)
	bad := inst
	bad.Patch = strings.ReplaceAll(inst.Patch, "a - b", "a * b")
	r := evaluate(bad, "gold", 1, nil)
	require.False(t, r.Resolved)
	require.Equal(t, CatApplyFailed, r.Category)

	r = evaluate(inst, "gold", 2, errors.New("manifest unknown"))
	require.Contains(t, r.Error, "manifest unknown")
	require.Equal(t, CatEnv, r.Category)
	require.Contains(t, evaluate(inst, "没有这种模式", 1, nil).Error, "未知模式")

	// 下载依赖失败与补丁无关：重试三次后记为环境问题，不能算成 Agent 没修对。
	offline := inst
	offline.EvalScript = `echo 'go: x/y@v1.0.0: Get "https://proxy.golang.org/x/y/@v/v1.0.0.mod": net/http: TLS handshake timeout'` + "\n"
	before := dockerRuns(t, dir)
	r = evaluate(offline, "gold", 3, nil)
	require.Contains(t, r.Error, "下载依赖失败")
	require.Equal(t, CatEnv, r.Category)
	require.Equal(t, 3, dockerRuns(t, dir)-before)

	// 重试后恢复的不受影响。
	flaky := inst
	flaky.EvalScript = `if [ ! -e "$FAKE_DIR/第二次" ]; then touch "$FAKE_DIR/第二次"; ` + strings.TrimSpace(offline.EvalScript) + "; exit 1; fi\n" + evalScript
	require.True(t, evaluate(flaky, "gold", 4, nil).Resolved)
}

func dockerRuns(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "docker.log"))
	require.NoError(t, err)
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "run ") {
			n++
		}
	}
	return n
}

// 从取出仓库、子进程修改、生成补丁到在干净的仓库里应用并判定，走完整条流水线。
func TestEvaluateAgent(t *testing.T) {
	inst, _ := newBench(t)
	t.Setenv(fakeWorkerEnv, "ok")
	r := evaluate(inst, "agent", 1, nil)
	dir := filepath.Join(*outDir, inst.InstanceID, "agent-1")
	log, _ := os.ReadFile(filepath.Join(dir, "eval.log"))
	require.Empty(t, r.Error)
	require.Empty(t, r.AgentError)
	require.True(t, r.Resolved, "%+v\n%s", r, log)
	require.Equal(t, "3", r.ModelCalls)
	require.Equal(t, *model, r.Model)

	worker, err := os.ReadFile(filepath.Join(dir, "worker.log"))
	require.NoError(t, err)
	require.Equal(t, "go1.23.8 "+filepath.Join(*goEnv, "gopath")+"\n", string(worker), "Go 版本取自镜像输出的最后一行")
	require.Equal(t, []string{"calc.go", "新增.go"}, patchedFiles(t, filepath.Join(dir, "repo"), inst.BaseCommit), "镜像原有的未跟踪文件不进补丁")
}

func patchedFiles(t *testing.T, repo, base string) []string {
	t.Helper()
	files := strings.Split(strings.TrimSuffix(gitIn(t, repo, "diff", "--cached", "--name-only", "-z", base), "\x00"), "\x00")
	slices.Sort(files)
	return files
}

// Agent 中途失败时保留它已有的补丁照常评测，并记下最后一行错误。
func TestEvaluateFailedAgentKeepsPatch(t *testing.T) {
	inst, dir := newBench(t)
	t.Setenv(fakeWorkerEnv, "fail")
	r := evaluate(inst, "agent", 1, nil)
	require.Equal(t, "exit status 1: [LLM_REQUEST] 503", r.AgentError)
	require.True(t, r.Resolved)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "goversion"), []byte("bash: go: command not found\n"), 0o644))
	inst.Image += "-没有go"
	r = evaluate(inst, "agent", 2, nil)
	require.Contains(t, r.AgentError, "读取镜像 Go 版本")
	require.False(t, r.Resolved)
}

func TestPrefetch(t *testing.T) {
	_, dir := newBench(t)
	all := []Instance{{InstanceID: "a", Image: "本地镜像"}, {InstanceID: "b", Image: "远端镜像"}, {InstanceID: "c", Image: "坏镜像"}}
	ready := prefetch(all)
	require.NoError(t, <-ready["a"])
	require.NoError(t, <-ready["b"])
	require.ErrorContains(t, <-ready["c"], "manifest unknown")
	log, err := os.ReadFile(filepath.Join(dir, "docker.log"))
	require.NoError(t, err)
	require.NotContains(t, string(log), "pull -q 本地镜像")
}

func TestLoadAndIDList(t *testing.T) {
	file := filepath.Join(t.TempDir(), "数据.json")
	require.NoError(t, os.WriteFile(file, []byte(`[{"instance_id":"a","FAIL_TO_PASS":"[\"T1\",\"T2\"]","PASS_TO_PASS":["T3"]}]`), 0o644))
	all, err := load(file)
	require.NoError(t, err)
	require.Equal(t, []Instance{{InstanceID: "a", FailToPass: tests{"T1", "T2"}, PassToPass: tests{"T3"}}}, all)
	require.NoError(t, os.WriteFile(file, []byte(`{`), 0o644))
	_, err = load(file)
	require.Error(t, err)
	_, err = load(file + ".没有")
	require.ErrorIs(t, err, os.ErrNotExist)

	got, err := idList("a,b")
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, got)
	require.NoError(t, os.WriteFile(file, []byte("# 注释\n\n a \nb\n"), 0o644))
	got, err = idList("@" + file)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, got)
	_, err = idList("@" + file + ".没有")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestReportAgainstBaseline(t *testing.T) {
	path := writeResults(t, []Result{
		{InstanceID: "a", Mode: "agent", Run: 1, PatchBytes: 5, FailToPass: map[string]string{"T": "FAIL"}, Model: "minimax"},
		{InstanceID: "b", Mode: "agent", Run: 1, Resolved: true, Model: "minimax"},
	})
	dir := filepath.Dir(path)
	set(t, outDir, dir)
	set(t, baseline, "")
	all := []Instance{{InstanceID: "a"}, {InstanceID: "b"}}
	require.NoError(t, report(all))
	summary := filepath.Join(dir, "summary.json")
	data, err := os.ReadFile(summary)
	require.NoError(t, err)
	var s Summary
	require.NoError(t, json.Unmarshal(data, &s))
	require.Equal(t, 1, s.Resolved)

	base := filepath.Join(dir, "基线.json")
	set(t, baseline, base)
	require.ErrorIs(t, report(all), os.ErrNotExist)
	require.NoError(t, os.WriteFile(base, data, 0o644))
	require.NoError(t, report(all), "与自己比较没有退步")
	require.NoError(t, os.WriteFile(base, []byte(`{"instances":{"a":{"runs":1,"resolved":1},"b":{"runs":1}}}`), 0o644))
	require.ErrorIs(t, report(all), errRegressed)
	require.NoError(t, os.WriteFile(base, []byte(`不是 JSON`), 0o644))
	require.ErrorContains(t, report(all), "基线")
}

func TestNewModelRequiresKnownModelAndKey(t *testing.T) {
	for name, key := range map[string]string{"deepseek": "DEEPSEEK_API_KEY", "minimax": "MINIMAX_CN_API_KEY"} {
		set(t, model, name)
		t.Setenv(key, "")
		_, _, err := newModel()
		require.ErrorContains(t, err, key)
		t.Setenv(key, "测试密钥")
		c, maxTokens, err := newModel()
		require.NoError(t, err)
		require.NotEmpty(t, c.ModelName())
		require.Greater(t, maxTokens, 2000, "默认上限装不下一次较大的编辑")
	}
	set(t, model, "没有")
	_, _, err := newModel()
	require.ErrorContains(t, err, "未知模型")
}

// test 检查只测改动过且仍存在的包，跳过 testdata；没有 Go 改动时只编译；编译失败时不再测试。
func TestVerifyCommand(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"bin", "a", "b/testdata"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "go"), []byte("#!/bin/sh\necho \"$*\"\n[ \"$1\" != \"$GO_FAIL\" ]\n"), 0o755))
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(files ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{"-c", verifyCommands["test"], "verify"}, files...)...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return string(out), err
	}
	out, err := run("a/x.go", "a/y.go", "b/z_test.go", "b/testdata/t.go", "已删除/w.go", "README.md")
	require.NoError(t, err)
	require.Equal(t, "build ./...\ntest ./a ./b\n", out)
	out, err = run("README.md")
	require.NoError(t, err)
	require.Equal(t, "build ./...\n", out)
	t.Setenv("GO_FAIL", "build")
	out, err = run("a/x.go")
	require.Error(t, err)
	require.Equal(t, "build ./...\n", out)
	t.Setenv("GO_FAIL", "test")
	_, err = run("a/x.go")
	require.Error(t, err)
}

type stubModel struct {
	modelClient
	chunks []*llm.StreamChunk
	err    error
}

func (s stubModel) CompleteToolsStream(context.Context, *llm.CompletionRequest, []interfaces.Tool) (<-chan *llm.StreamChunk, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := make(chan *llm.StreamChunk, len(s.chunks))
	for _, c := range s.chunks {
		out <- c
	}
	close(out)
	return out, nil
}

func TestTimedClientRecordsRequests(t *testing.T) {
	log, err := os.Create(filepath.Join(t.TempDir(), "requests.log"))
	require.NoError(t, err)
	defer func() { _ = log.Close() }()
	chunks := []*llm.StreamChunk{{Delta: "你好"}, {FinishReason: "stop", Error: errors.New("断流")}}
	c := &timedClient{modelClient: stubModel{chunks: chunks}, log: log}
	req := &llm.CompletionRequest{Messages: []llm.Message{{Content: "问题"}}}
	stream, err := c.CompleteToolsStream(context.Background(), req, nil)
	require.NoError(t, err)
	var got []*llm.StreamChunk
	for chunk := range stream {
		got = append(got, chunk)
	}
	require.Equal(t, chunks, got, "包装不能改动流")
	c.modelClient = stubModel{err: errors.New("503")}
	_, err = c.CompleteToolsStream(context.Background(), req, nil)
	require.EqualError(t, err, "503")
	require.Equal(t, 2, c.count())
	data, err := os.ReadFile(log.Name())
	require.NoError(t, err)
	for _, want := range []string{"#1 开始 消息 1 条 6 字节", "输出 6 字节 finish=\"stop\"", "错误 断流", "#2 失败", "503"} {
		require.Contains(t, string(data), want)
	}
}

func TestCut(t *testing.T) {
	require.Equal(t, "中文…", cut("中文内容", 2), "按字符截断，不能切开汉字")
	require.Equal(t, "中文", cut("中文", 2))
}
