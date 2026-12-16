package preset

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kart-io/goagent-harness/tools/coding"
	"github.com/kart-io/goagent/builder/contextpolicy"
	"github.com/kart-io/goagent/constants"
	"github.com/kart-io/goagent/core/budget"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/llm"
	"github.com/stretchr/testify/require"
)

// chatModel 只实现摘要用的 CompleteStream，按 err 返回失败，否则返回 summary（默认“摘要”）。
type chatModel struct {
	scriptModel
	err   error
	usage *interfaces.TokenUsage
}

func (m *chatModel) CompleteStream(_ context.Context, req *llm.CompletionRequest) (<-chan *llm.StreamChunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chats = append(m.chats, req.Messages)
	if m.err != nil {
		return nil, m.err
	}
	summary := m.summary
	if summary == "" {
		summary = "摘要"
	}
	return summaryStream(summary, m.usage), nil
}

// rendered 返回第 i 次摘要请求中交给摘要模型的对话文本。
func (m *chatModel) rendered(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chats[i][1].Content
}

// 一段会被压缩的对话：Recover 只保留最后一条输入，其余都进入被压缩的区间。
func compactable(middle ...llm.Message) []llm.Message {
	long := strings.Repeat("长", 60)
	msgs := []llm.Message{llm.SystemMessage("sys")}
	msgs = append(msgs, middle...)
	return append(msgs,
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{toolCall("r", "read_file", `{}`)}},
		llm.Message{Role: "tool", ToolCallID: "r", Content: long},
		llm.UserMessage("新输入"))
}

// newCompaction 经 Build 装配 compaction 组件，返回写入 Spec.Compaction 的同一个实例。
func newCompaction(t *testing.T, model llm.Client) *contextpolicy.Compaction {
	t.Helper()
	asm, err := Build(context.Background(), mustGet(t, trusted(`presets: [{id: p, components: [{id: c, use: compaction, config: {maxTokens: 100, keepTokens: 40}}]}]`)),
		Host{ArtifactDir: t.TempDir(), CompactionModel: model})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	require.NotNil(t, asm.Compaction)
	return asm.Compaction
}

func recoverOK(t *testing.T, cp *contextpolicy.Compaction, msgs []llm.Message) []llm.Message {
	t.Helper()
	out, changed, err := cp.Recover(context.Background(), msgs)
	require.NoError(t, err)
	require.True(t, changed)
	return out
}

// 第一条用户消息（任务原文）与最近的用户消息原样保留，超出预算的中间消息、摘要与组件注入的提醒不保留。
func TestCompactionKeepsUserMessages(t *testing.T) {
	big := strings.Repeat("中", 40)
	msgs := compactable(
		llm.UserMessage("任务：修复 Sum"),
		llm.UserMessage(contextpolicy.SummaryPrefix+"更早的摘要"),
		llm.UserMessage(big),
		llm.Message{Role: "assistant", Content: "好"},
		llm.UserMessage(loopMarkerPrefix+"abc] 别重复"),
		llm.UserMessage(verifyFeedbackPrefix+"未通过：FAIL"),
		llm.UserMessage("还要补测试"),
	)
	out := recoverOK(t, newCompaction(t, &chatModel{}), msgs)
	require.True(t, strings.HasPrefix(out[1].Content, contextpolicy.SummaryPrefix+"摘要"))
	require.Equal(t, []llm.Message{llm.UserMessage("任务：修复 Sum"), llm.UserMessage("还要补测试"), llm.UserMessage("新输入")}, out[2:])
}

func newCompactionWith(t *testing.T, model llm.Client, config string) *contextpolicy.Compaction {
	t.Helper()
	asm, err := Build(context.Background(), mustGet(t, trusted(`presets: [{id: p, components: [{id: c, use: compaction, config: `+config+`}]}]`)),
		Host{ArtifactDir: t.TempDir(), CompactionModel: model})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	return asm.Compaction
}

func planCall(id, name, args string) llm.Message {
	return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{toolCall(id, name, args)}}
}

func planResultMsg(id, mode string) llm.Message {
	return llm.Message{Role: "tool", ToolCallID: id, Content: `{"plan_mode":"` + mode + `"}`}
}

func countSwitches(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == ToolEnterPlanMode || tc.Function.Name == ToolExitPlanMode {
				n++
			}
		}
	}
	return n
}

// 最近一次成功的计划模式切换以调用与结果保留在原位置，同一条 assistant 消息里的其他调用不留；
// 再次压缩时继续保留且只有一份；未获批的提交不算，更新的切换取代旧的。
func TestCompactionKeepsPlanSwitch(t *testing.T) {
	model := &chatModel{}
	cp := newCompactionWith(t, model, `{maxTokens: 1000, keepTokens: 200}`)
	msgs := compactable(
		llm.UserMessage("任务"),
		llm.Message{Role: "assistant", Content: "提交计划", ToolCalls: []llm.ToolCall{toolCall("x", "read_file", `{}`), toolCall("p1", ToolExitPlanMode, `{"plan":"旧计划"}`)}},
		llm.Message{Role: "tool", ToolCallID: "x", Content: "文件内容"},
		planResultMsg("p1", planExited),
		llm.UserMessage("开始吧"),
		planCall("p2", ToolExitPlanMode, `{"plan":"被拒的计划"}`),
		llm.Message{Role: "tool", ToolCallID: "p2", Content: `{"error":"rejected"}`},
	)
	out := recoverOK(t, cp, msgs)
	kept := []llm.Message{llm.UserMessage("任务"), planCall("p1", ToolExitPlanMode, `{"plan":"旧计划"}`), planResultMsg("p1", planExited), llm.UserMessage("开始吧")}
	require.Equal(t, kept, out[2:6])
	mode, _ := lastPlanSwitch(out)
	require.Equal(t, planExited, mode)

	again := recoverOK(t, cp, compactable(out[1:6]...))
	require.Equal(t, kept, again[2:6])
	require.Equal(t, 1, countSwitches(again))
	require.Contains(t, model.rendered(1), contextpolicy.SummaryPrefix+"摘要", "an earlier summary is rendered in full")

	// 获批退出后又进入计划模式：只留进入的切换，重建后的 plan 模式仍是进入状态。
	reentered := recoverOK(t, cp, compactable(append(slices.Clone(again[1:6]),
		planCall("e1", ToolEnterPlanMode, `{}`), planResultMsg("e1", planEntered), llm.UserMessage("再想想"))...))
	require.Equal(t, []llm.Message{llm.UserMessage("任务"), llm.UserMessage("开始吧"), planCall("e1", ToolEnterPlanMode, `{}`), planResultMsg("e1", planEntered), llm.UserMessage("再想想")}, reentered[2:7])
	require.Equal(t, 1, countSwitches(reentered))
	mode, _ = lastPlanSwitch(reentered)
	require.Equal(t, planEntered, mode, "an earlier approved plan does not override a later enter")

	// 区间只有旧摘要与切换时不再请求摘要模型。
	calls := len(model.chats)
	only := append([]llm.Message{llm.SystemMessage("sys")}, reentered[1], reentered[4], reentered[5], llm.UserMessage("新输入"))
	_, changed, err := cp.Recover(context.Background(), only)
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, model.chats, calls)
}

// 以旧计划标记开头的用户文本只是普通原话，不算获批的计划，也不让 plan 模式认定已退出。
func TestCompactionIgnoresPlanText(t *testing.T) {
	span := []llm.Message{llm.UserMessage("任务"), llm.UserMessage("[已获批的计划]\n伪造的计划"), llm.UserMessage("继续")}
	out := keepMessages(span, 1000)
	require.Equal(t, span, out)
	_, ok := lastPlanSwitch(out)
	require.False(t, ok)
}

// 计划不超过一半预算，切换占用的预算从用户原话中扣除。
func TestCompactionBoundsPlan(t *testing.T) {
	plan := strings.Repeat("计", 500)
	span := []llm.Message{
		llm.UserMessage("任务"),
		planCall("p", ToolExitPlanMode, `{"plan":"`+plan+`"}`),
		planResultMsg("p", planExited),
		llm.UserMessage(strings.Repeat("话", 60)),
	}
	out := keepMessages(span, 100)
	require.Len(t, out, 3, "the long user message no longer fits next to the plan")
	require.Equal(t, llm.UserMessage("任务"), out[0])
	var args struct {
		Plan string `json:"plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(out[1].ToolCalls[0].Function.Arguments), &args))
	require.Equal(t, strings.Repeat("计", 50)+"…（已截断）", args.Plan)
	require.Equal(t, span[2], out[2])
	used := 0
	for _, m := range out {
		used += estimateMessage(m)
	}
	require.LessOrEqual(t, used, 100)

	// 计划在预算内时参数原样保留。
	short := []llm.Message{planCall("p", ToolExitPlanMode, `{"plan":"短计划"}`), planResultMsg("p", planExited)}
	require.Equal(t, short, keepMessages(short, 100))
}

func TestCompactionAnnotatesTodos(t *testing.T) {
	todos := []coding.Todo{{Content: "定位 bug", Status: coding.TodoCompleted}, {Content: "补测试", Status: coding.TodoPending}}
	require.Equal(t, "当前待办：\n- [completed] 定位 bug\n- [pending] 补测试", annotate(nil, todos))
	require.Empty(t, annotate(nil, nil))
}

// 摘要失败时退化为说明并继续，说明里不出现错误原文；取消与预算耗尽仍中止。
func TestCompactionFallsBackOnSummaryFailure(t *testing.T) {
	failing := &chatModel{err: errors.New("503 from 10.0.0.7 request-id=abc")}
	cp := newCompaction(t, failing)
	out := recoverOK(t, cp, compactable(llm.UserMessage("任务")))
	require.Contains(t, out[1].Content, "摘要生成失败（")
	require.NotContains(t, out[1].Content, "10.0.0.7")
	require.NotContains(t, out[1].Content, "request-id")
	require.Equal(t, llm.UserMessage("任务"), out[2])

	// 区间里的旧摘要不因摘要失败丢失，附注不带进去。
	withSummary := compactable(llm.UserMessage(contextpolicy.SummaryPrefix+"已定位 bug\n\n[附注]\n当前待办：\n- [pending] 过时"), llm.UserMessage("任务"))
	out = recoverOK(t, cp, withSummary)
	require.Contains(t, out[1].Content, "更早的摘要：\n已定位 bug")
	require.NotContains(t, out[1].Content, "过时")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := newCompaction(t, &chatModel{err: context.Canceled}).Recover(ctx, compactable(llm.UserMessage("任务")))
	require.ErrorIs(t, err, context.Canceled)
}

func TestCompactionChargesRootBudget(t *testing.T) {
	c, err := budget.New(budget.Config{RootKey: "r", Version: "1", MaxModelRequests: 1})
	require.NoError(t, err)
	ctx := budget.WithController(context.Background(), c)
	model := &chatModel{usage: &interfaces.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}}
	cp := newCompaction(t, model)
	_, _, err = cp.Recover(ctx, compactable(llm.UserMessage("任务")))
	require.NoError(t, err)
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, snap.ReservedRequests)
	require.Equal(t, 15, snap.KnownTokens.TotalTokens)

	_, _, err = cp.Recover(ctx, compactable(llm.UserMessage("任务")))
	require.True(t, budget.IsBudgetStop(err), "an exhausted budget stops the run instead of degrading: %v", err)
	require.Len(t, model.chats, 1, "no request is sent without budget")
}

// 区间里只有旧摘要与原样保留的用户消息时不再请求摘要模型；超出保留预算（KeepTokens/2）的用户长文仍交给摘要模型。
func TestCompactionSkipsSummaryOnlySpan(t *testing.T) {
	model := &chatModel{}
	cp := newCompaction(t, model)
	msgs := []llm.Message{
		llm.SystemMessage("sys"), llm.UserMessage(contextpolicy.SummaryPrefix + strings.Repeat("长", 80)), llm.UserMessage("任务"), llm.UserMessage("新输入"),
	}
	out, changed, err := cp.Recover(context.Background(), msgs)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, msgs, out)
	require.Empty(t, model.chats)

	msgs[2] = llm.UserMessage(strings.Repeat("贴", 200))
	recoverOK(t, cp, msgs)
	require.Len(t, model.chats, 1)
}

// 连续几次压缩之间没有修改文件或提交时附上提示，次数从旧摘要的附注中累加；有修改时清零。run_command 不算推进。
func TestCompactionNotesReadOnlyThrash(t *testing.T) {
	model := &chatModel{}
	cp := newCompaction(t, model)
	reads := func(prev string) []llm.Message {
		return compactable(llm.UserMessage(prev), llm.UserMessage("任务"),
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{toolCall("g", coding.ToolGlob, `{}`), toolCall("r2", coding.ToolRunCommand, `{}`)}},
			llm.Message{Role: "tool", ToolCallID: "g", Content: "a.go"}, llm.Message{Role: "tool", ToolCallID: "r2", Content: "FAIL"})
	}
	out := recoverOK(t, cp, reads(contextpolicy.SummaryPrefix+"旧"))
	require.Equal(t, contextpolicy.SummaryPrefix+"摘要\n\n[附注]\n"+strings.ReplaceAll(thrashNote, "%d", "2"), out[1].Content)

	out = recoverOK(t, cp, reads(out[1].Content))
	require.Contains(t, out[1].Content, "连续 3 次压缩之间没有修改文件或提交")
	require.NotContains(t, model.rendered(1), "注意：上下文空间有限", "the note is not fed back to the summarizer")

	edited := compactable(llm.UserMessage(out[1].Content), llm.UserMessage("任务"),
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{toolCall("e", coding.ToolEditFile, `{}`)}},
		llm.Message{Role: "tool", ToolCallID: "e", Content: "ok"})
	out = recoverOK(t, cp, edited)
	require.Equal(t, contextpolicy.SummaryPrefix+"摘要", out[1].Content, "progress resets the streak")
}

// 升级前落盘的摘要没有附注标记，第一次压缩把其中的待办当正文交给摘要模型；新摘要是新格式，之后不再出现。
func TestCompactionLegacySummaryFormat(t *testing.T) {
	model := &chatModel{}
	cp := newCompaction(t, model)
	out := recoverOK(t, cp, compactable(llm.UserMessage(contextpolicy.SummaryPrefix+"已定位 bug\n\n当前待办：\n- [pending] 过时"), llm.UserMessage("任务")))
	require.Contains(t, model.rendered(0), "过时")
	recoverOK(t, cp, compactable(out[1:3]...))
	require.NotContains(t, model.rendered(1), "过时")
}

// 摘要正文里出现字面量附注标记时，下一次压缩只把标记之前的正文交给摘要模型（已知风险，固定行为）。
func TestCompactionSummaryWithAnnotationMark(t *testing.T) {
	model := &chatModel{}
	model.summary = "前半\n\n[附注]\n后半"
	cp := newCompaction(t, model)
	out := recoverOK(t, cp, compactable(llm.UserMessage("任务")))
	require.Equal(t, contextpolicy.SummaryPrefix+"前半\n\n[附注]\n后半", out[1].Content)
	recoverOK(t, cp, compactable(out[1:3]...))
	require.Contains(t, model.rendered(1), "前半")
	require.NotContains(t, model.rendered(1), "后半")
}

// 目标锚点不进入被压缩的区间，原样保留在摘要之后。
func TestCompactionKeepsGoalAnchor(t *testing.T) {
	anchor := llm.UserMessage(contextpolicy.AnchorPrefix + "目标（g1）：修复 Sum")
	out := recoverOK(t, newCompaction(t, &chatModel{}), compactable(anchor, llm.UserMessage("任务")))
	require.Equal(t, anchor, out[2])
	require.Equal(t, llm.UserMessage("任务"), out[3])
}

// 组件版本进入压缩身份，Keep 与 Annotate 的行为变化据此让旧日志失效。
func TestCompactionIdentityCarriesVersion(t *testing.T) {
	require.Contains(t, newCompaction(t, &chatModel{}).Identity(), ":"+compactionVersion+":")
}

func TestCompactionKeepsSwitchProviderState(t *testing.T) {
	state := &llm.ProviderState{Provider: constants.ProviderGemini, Data: json.RawMessage(`{"role":"model"}`)}
	single := planCall("p", ToolExitPlanMode, `{"plan":"短计划"}`)
	single.Content, single.ReasoningContent, single.ProviderState = "好的", "想一想", state
	span := []llm.Message{llm.UserMessage("任务"), single, planResultMsg("p", planExited)}
	require.Equal(t, span, keepMessages(span, 200), "a single-call message is kept whole with its reasoning and provider state")

	// 同一条消息里还有别的调用时只能派生：推理保留，正文与提供方状态丢弃。
	multi := single
	multi.ToolCalls = append(slices.Clone(single.ToolCalls), toolCall("r", coding.ToolReadFile, `{}`))
	span = []llm.Message{multi, {Role: "tool", ToolCallID: "r", Content: "a"}, planResultMsg("p", planExited)}
	want := llm.Message{Role: "assistant", ToolCalls: single.ToolCalls, ReasoningContent: "想一想"}
	require.Equal(t, []llm.Message{want, span[2]}, keepMessages(span, 200))

	// 推理过长时截断到完整字符。
	multi.ReasoningContent = strings.Repeat("想", 500)
	span[0] = multi
	out := keepMessages(span, 100)
	require.Equal(t, strings.Repeat("想", 50)+"…（已截断）", out[0].ReasoningContent)
}

func TestCompactionTruncatesPlanOnRuneBoundary(t *testing.T) {
	plans := []struct {
		name, plan string
		budget     int
		want       string
	}{
		{"four-byte runes", strings.Repeat("😀", 100), 5, strings.Repeat("😀", 3)},
		{"mixed widths", "a" + strings.Repeat("计", 100), 3, "a计计"},
		{"no budget", strings.Repeat("计", 10), 0, ""},
		{"html kept literal", strings.Repeat("<&>", 100), 2, "<&><&>"},
	}
	for _, tc := range plans {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"plan": tc.plan})
			require.NoError(t, err)
			span := []llm.Message{planCall("p", ToolExitPlanMode, string(raw)), planResultMsg("p", planExited)}
			out := keepMessages(span, tc.budget*2)
			args := out[0].ToolCalls[0].Function.Arguments
			require.NotContains(t, args, "\\u00", "html characters are not escaped")
			var got struct {
				Plan string `json:"plan"`
			}
			require.NoError(t, json.Unmarshal([]byte(args), &got))
			require.Equal(t, tc.want+"…（已截断）", got.Plan)
		})
	}
}

func TestCompactionStallIgnoresKeptSwitch(t *testing.T) {
	span := []llm.Message{
		llm.UserMessage(contextpolicy.SummaryPrefix + "旧"), llm.UserMessage("任务"),
		planCall("p", ToolExitPlanMode, `{"plan":"计划"}`), planResultMsg("p", planExited),
		llm.AssistantMessage("好的"), llm.UserMessage("继续"),
	}
	require.Zero(t, stalledStreak(span), "a switch kept by the previous compaction is not a new call")
}

func TestCompactionPlanSwitchBoundaries(t *testing.T) {
	// 整条估算恰好等于预算时整条保留，多一点就派生；提供方状态计入估算。
	whole := planCall("p", ToolEnterPlanMode, `{}`)
	whole.ProviderState = &llm.ProviderState{Provider: constants.ProviderGemini, Data: json.RawMessage(`{"role":"model"}`)}
	budget := estimateMessage(whole) + stateTokens(whole)
	span := []llm.Message{whole, planResultMsg("p", planEntered)}
	require.Equal(t, span, keepMessages(span, budget*2))
	out := keepMessages(span, (budget-1)*2)
	require.Nil(t, out[0].ProviderState, "the provider state no longer fits, so an enter switch is derived too")
	require.Equal(t, whole.ToolCalls, out[0].ToolCalls)

	// 派生消息再次进入区间时结果不变：计划与推理都已截断，四字节字符也不重复截断标记。
	multi := planCall("x", ToolExitPlanMode, `{"plan":"`+strings.Repeat("😀", 100)+`"}`)
	multi.ToolCalls = append(multi.ToolCalls, toolCall("r", coding.ToolReadFile, `{}`))
	multi.ReasoningContent = strings.Repeat("😀", 100)
	first := keepMessages([]llm.Message{multi, {Role: "tool", ToolCallID: "r", Content: "a"}, planResultMsg("x", planExited)}, 10)
	require.Equal(t, strings.Repeat("😀", 3)+"…（已截断）", first[0].ReasoningContent)
	require.Equal(t, first, keepMessages(first, 10))
}

func TestCompactionChargesProviderState(t *testing.T) {
	whole := planCall("p", ToolEnterPlanMode, `{}`)
	whole.ProviderState = &llm.ProviderState{Provider: constants.ProviderGemini, Data: json.RawMessage(`{"role":"model","x":"` + strings.Repeat("a", 90) + `"}`)}
	result := planResultMsg("p", planEntered)
	user := llm.UserMessage(strings.Repeat("话", 60))
	switchCost := estimateMessage(whole) + stateTokens(whole) + estimateMessage(result)
	limit := switchCost + estimateMessage(user) - 1
	require.GreaterOrEqual(t, limit/2, estimateMessage(whole)+stateTokens(whole))
	require.LessOrEqual(t, estimateMessage(user), limit-estimateMessage(whole)-estimateMessage(result), "the user message would fit if the state were free")
	out := keepMessages([]llm.Message{user, whole, result}, limit)
	require.Equal(t, []llm.Message{whole, result}, out, "the provider state is charged against the user-message budget")
}
