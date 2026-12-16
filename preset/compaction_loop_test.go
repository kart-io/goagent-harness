package preset

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kart-io/goagent/builder"
	"github.com/kart-io/goagent/builder/contextpolicy"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/llm"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

// bigRoot 返回含一个大文件的工作区：读一次就超过小阈值的压缩线。
func bigRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("内容", 400)), 0o644))
	return root
}

func compactionAssembly(t *testing.T, root, extra, cfg string, model llm.Client, approver tools.Approver) *Assembly {
	t.Helper()
	asm, err := Build(context.Background(), mustGet(t, codingPreset(extra+`, {id: compact, use: compaction, config: `+cfg+`}`)),
		Host{Root: root, ArtifactDir: t.TempDir(), CompactionModel: model, Approver: approver})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	return asm
}

func summaryIn(msgs []llm.Message) (llm.Message, bool) {
	for _, m := range msgs {
		if contextpolicy.IsSummary(m) {
			return m, true
		}
	}
	return llm.Message{}, false
}

// 超出上下文的两种错误（按错误文本识别与 413）都触发恢复压缩：RetryTransient 不把它们当暂时性失败原样重试。
func TestCompactionRecoversContextOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"error text", errors.New("maximum context length exceeded")},
		{"status 413", &llm.ProviderError{StatusCode: 413, Err: errors.New("payload too large")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptModel{turns: []scriptTurn{call("1", "read_file", `{"path":"big.txt"}`), call("2", "read_file", `{"path":"big.txt"}`), {err: tc.err}, say("好")}, summary: "读了 big.txt"}
			asm := compactionAssembly(t, bigRoot(t), "", `{}`, model, nil)
			answer, err := run(t, asm, model, "s", "看看 big.txt")
			require.NoError(t, err)
			require.Equal(t, "好", answer)
			require.Len(t, model.chats, 1)
			summary, ok := summaryIn(model.request(3))
			require.True(t, ok, "the retried request is the compacted one")
			require.True(t, strings.HasPrefix(summary.Content, contextpolicy.SummaryPrefix+"读了 big.txt"), summary.Content)
		})
	}
}

// emittingModel 的第一次工具请求先输出部分内容，再以超出上下文的错误中断。
type emittingModel struct {
	*scriptModel
	sent bool
}

func (m *emittingModel) CompleteToolsStream(ctx context.Context, req *llm.CompletionRequest, tl []interfaces.Tool) (<-chan *llm.StreamChunk, error) {
	if m.sent {
		return m.scriptModel.CompleteToolsStream(ctx, req, tl)
	}
	m.sent = true
	ch := make(chan *llm.StreamChunk, 2)
	ch <- &llm.StreamChunk{Delta: "部分"}
	ch <- &llm.StreamChunk{Error: errors.New("maximum context length exceeded")}
	close(ch)
	return ch, nil
}

// 已输出内容或持久运行时，超长错误直接失败，不做恢复压缩。
func TestCompactionSkipsRecoveryWhenUnsafe(t *testing.T) {
	t.Run("emitted", func(t *testing.T) {
		script := &scriptModel{turns: []scriptTurn{say("不应到达")}}
		model := &emittingModel{scriptModel: script}
		asm := compactionAssembly(t, bigRoot(t), "", `{}`, script, nil)
		agent, err := builder.Build(context.Background(), Configure(builder.Spec{Client: model, Identity: builder.IdentityConfig{SessionID: "s"}, Loop: builder.LoopConfig{MaxIterations: 4}}, asm))
		require.NoError(t, err)
		_, err = agent.AsRunnable().Invoke(context.Background(), "看看")
		require.Error(t, err)
		require.Empty(t, script.chats)
	})
	t.Run("durable", func(t *testing.T) {
		model := &scriptModel{turns: []scriptTurn{call("1", "read_file", `{"path":"big.txt"}`), {err: errors.New("maximum context length exceeded")}, say("不应到达")}}
		asm := compactionAssembly(t, bigRoot(t), "", `{}`, model, nil)
		ctx := compactionJournal(t)
		require.NoError(t, asm.PinManifest(ctx))
		_, err := durableAgent(t, ctx, asm, model).AsRunnable().Invoke(ctx, "看看 big.txt")
		require.ErrorContains(t, err, "maximum context length")
		require.Empty(t, model.chats)
	})
}

func compactionJournal(t *testing.T) context.Context {
	t.Helper()
	store, err := durable.NewFileStore(t.TempDir())
	require.NoError(t, err)
	return durable.WithJournal(durable.WithExecutionKey(context.Background(), "compaction-test"), store)
}

func durableAgent(t *testing.T, ctx context.Context, asm *Assembly, model *scriptModel) *builder.ConfigurableAgent {
	t.Helper()
	agent, err := builder.Build(ctx, Configure(builder.Spec{Client: model, Identity: builder.IdentityConfig{SessionID: "s", DurableScope: "compaction"}, Loop: builder.LoopConfig{MaxIterations: 8}}, asm))
	require.NoError(t, err)
	return agent
}

// 持久运行里 PreStep 压缩的结果进入日志，重放时不再请求摘要模型。
func TestCompactionReplaysFromJournal(t *testing.T) {
	model := &scriptModel{turns: []scriptTurn{call("1", "read_file", `{"path":"big.txt"}`), call("2", "read_file", `{"path":"big.txt"}`), say("好")}, summary: "读了 big.txt"}
	asm := compactionAssembly(t, bigRoot(t), "", `{maxTokens: 300, keepTokens: 100}`, model, nil)
	ctx := compactionJournal(t)
	require.NoError(t, asm.PinManifest(ctx))
	agent := durableAgent(t, ctx, asm, model)
	out, err := agent.AsRunnable().Invoke(ctx, "看看 big.txt")
	require.NoError(t, err)
	require.Equal(t, "好", out.Result)
	require.Len(t, model.chats, 1)

	again, err := agent.AsRunnable().Invoke(ctx, "看看 big.txt")
	require.NoError(t, err)
	require.Equal(t, out.Result, again.Result)
	require.Len(t, model.chats, 1, "replay does not summarize again")
	require.Len(t, model.requests, 3, "replay sends no new model request")
}

// 获批计划所在的区间被压缩后，exit_plan_mode 的调用与结果仍在，plan 模式按已退出恢复，写入照常执行。
func TestCompactionKeepsPlanModeExited(t *testing.T) {
	root := bigRoot(t)
	model := &scriptModel{turns: []scriptTurn{
		call("1", "exit_plan_mode", `{"plan":"1. 读 big.txt 2. 写 a.txt"}`),
		call("2", "read_file", `{"path":"big.txt"}`),
		call("3", "read_file", `{"path":"big.txt"}`),
		call("4", "write_file", `{"path":"a.txt","content":"x"}`),
		say("完成"),
	}, summary: "读了 big.txt"}
	asm := compactionAssembly(t, root, `, {id: plan, use: plan-mode}`, `{maxTokens: 300, keepTokens: 200}`, model, &approvals{outcome: tools.ApprovalAllowedOnce})
	answer, err := run(t, asm, model, "s", "改 a.txt")
	require.NoError(t, err)
	require.Equal(t, "完成", answer)
	require.NotEmpty(t, model.chats)
	last := model.request(4)
	mode, _ := lastPlanSwitch(last)
	require.Equal(t, planExited, mode, "the compacted request keeps the approved switch")
	summary, ok := summaryIn(last)
	require.True(t, ok)
	require.Contains(t, last, llm.UserMessage("改 a.txt"), "the switch leaves room for the task")
	require.Less(t, slices.IndexFunc(last, func(m llm.Message) bool { return m.Content == summary.Content }), slices.IndexFunc(last, func(m llm.Message) bool { return len(m.ToolCalls) > 0 && m.ToolCalls[0].ID == "1" }),
		"the switch was inside the compacted span")
	_, err = os.Stat(filepath.Join(root, "a.txt"))
	require.NoError(t, err, "the write after compaction is not denied by plan mode")
}

// 工作区的待办作为附注接在摘要后。
func TestCompactionAnnotatesWorkspaceTodos(t *testing.T) {
	model := &scriptModel{turns: []scriptTurn{
		call("t", "todo_write", `{"todos":[{"content":"读 big.txt","status":"in_progress"},{"content":"总结","status":"pending"}]}`),
		call("1", "read_file", `{"path":"big.txt"}`),
		call("2", "read_file", `{"path":"big.txt"}`),
		say("好"),
	}, summary: "读了 big.txt"}
	asm := compactionAssembly(t, bigRoot(t), "", `{maxTokens: 300, keepTokens: 100}`, model, nil)
	_, err := run(t, asm, model, "s", "看看 big.txt")
	require.NoError(t, err)
	summary, ok := summaryIn(model.request(3))
	require.True(t, ok)
	require.Contains(t, summary.Content, "\n\n[附注]\n", summary.Content)
	require.True(t, strings.HasSuffix(summary.Content, "当前待办：\n- [in_progress] 读 big.txt\n- [pending] 总结"), summary.Content)
}

// 装配了 compaction 组件时 Spec.Compaction 用它，覆盖宿主的设置；没有时保留宿主的设置。
func TestConfigureCompaction(t *testing.T) {
	host, err := contextpolicy.NewCompaction(contextpolicy.CompactionConfig{ID: "host", MaxTokens: 1000})
	require.NoError(t, err)
	without, err := Build(context.Background(), mustGet(t, codingPreset("")), Host{Root: t.TempDir(), ArtifactDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, without.Close()) })
	with := compactionAssembly(t, t.TempDir(), "", `{}`, &scriptModel{}, nil)
	for _, tc := range []struct {
		name string
		asm  *Assembly
		host *contextpolicy.Compaction
		want *contextpolicy.Compaction
	}{
		{"no component keeps host", without, host, host},
		{"no component no host", without, nil, nil},
		{"component without host", with, nil, with.Compaction},
		{"component overrides host", with, host, with.Compaction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := Configure(builder.Spec{Client: &scriptModel{}, Compaction: tc.host, Loop: builder.LoopConfig{MaxIterations: 1}}, tc.asm)
			require.Same(t, tc.want, spec.Compaction)
			_, err := builder.Build(t.Context(), spec)
			require.NoError(t, err)
		})
	}
}

// 子 Agent 的 preset 带 compaction 组件时，用同一个 Host.CompactionModel 装配并运行。
func TestSubagentWithCompaction(t *testing.T) {
	lead := mustGetID(t, "lead", trusted(`presets:
  - {id: lead, components: [{id: sub, use: subagent, config: {preset: worker}}, {id: c, use: compaction}, {id: perms, use: permissions, config: {rules: [{tool: agent_worker, decision: allow}]}}]}
  - {id: worker, components: [`+localWorkspace+`, {id: t, use: coding-tools, config: {tools: [read_file]}}, {id: c, use: compaction, config: {maxTokens: 2000}}]}`))
	asm, err := Build(context.Background(), lead,
		Host{Root: t.TempDir(), ArtifactDir: t.TempDir(), CompactionModel: &scriptModel{}, RunAgent: BuilderRunner(finalModel{answer: "子 Agent 完成"}, 3)})
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	require.NotNil(t, asm.Compaction)
	require.Equal(t, "子 Agent 完成", delegate(t, asm, "agent_worker", "整理文档"))
}
