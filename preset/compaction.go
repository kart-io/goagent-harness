package preset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kart-io/goagent-harness/tools/coding"
	"github.com/kart-io/goagent/builder/contextpolicy"
	"github.com/kart-io/goagent/constants"
	"github.com/kart-io/goagent/core/taskspace"
	agentErrors "github.com/kart-io/goagent/errors"
	"github.com/kart-io/goagent/llm"
)

// ComponentCompaction 是对话压缩组件名。
const ComponentCompaction = "compaction"

// CompactionConfig 是 compaction 组件的配置，装配成 goagent 的 contextpolicy.Compaction，经 Configure 写入 Spec.Compaction。
// 估算的对话长度超过 MaxTokens 时，把较早的消息交给 Host.CompactionModel 写成一条摘要，最近约 KeepTokens 的消息与本步新收到的输入原样保留；
// 模型请求因超出上下文失败时，非持久运行且尚未输出内容才强制压缩一次后重试。
// 被压缩的部分中，用户原话（第一条与最近的，合计约 KeepTokens/2）、最近获批的计划与目标锚点原样保留，停滞提示与任务工作区的概况（当前待办、获批计划的开头与条目索引）作为附注接在摘要后；
// 摘要调用计入根预算，失败时退化为省略旧消息的说明，取消与预算停止除外。只作用于原生工具流。
type CompactionConfig struct {
	// MaxTokens 是触发压缩的估算 token 数，默认 100000。按 UTF-8 字节数的三分之一估算，对英文偏保守；每张图片另计。
	MaxTokens int `yaml:"maxTokens"`
	// KeepTokens 是原样保留的最近消息的估算 token 数，默认 MaxTokens 的四分之一。
	KeepTokens int `yaml:"keepTokens"`
	// Instructions 是对摘要的补充要求，如必须保留的信息。
	Instructions string `yaml:"instructions"`
}

// compactionVersion 进入压缩钩子的身份：Keep 与 Annotate 是函数，进不了配置指纹，它们的行为一变就要改这个版本号。
const compactionVersion = "4"

func init() {
	Register(Spec[CompactionConfig]{
		Name: ComponentCompaction, Version: compactionVersion, Singleton: true,
		Validate: func(c *CompactionConfig) error {
			if c.MaxTokens == 0 {
				c.MaxTokens = 100000
			}
			if c.KeepTokens == 0 {
				c.KeepTokens = c.MaxTokens / 4
			}
			if c.MaxTokens < 0 || c.KeepTokens < 0 {
				return errors.New("maxTokens 与 keepTokens 不能为负")
			}
			if c.KeepTokens >= c.MaxTokens {
				return errors.New("keepTokens 须小于 maxTokens")
			}
			return nil
		},
		Build: func(_ context.Context, a *Assembler, c *CompactionConfig) error {
			if a.host.CompactionModel == nil {
				return errors.New("压缩需要 Host.CompactionModel")
			}
			cp, err := contextpolicy.NewCompaction(contextpolicy.CompactionConfig{
				ID: a.scopedName(a.ComponentID()), Version: compactionVersion,
				MaxTokens: c.MaxTokens, KeepTokens: c.KeepTokens,
				Instructions:     strings.TrimSpace(compactionInstructions + "\n" + c.Instructions),
				Model:            a.host.CompactionModel,
				MaxRenderedRunes: maxRenderedRunes,
				ImageTokens:      constants.DefaultImageTokens,
				Keep:             keepMessages,
				// taskspace 组件可能排在 compaction 之后初始化，压缩时再取。
				Annotate: func(ctx context.Context, span []llm.Message) string { return annotate(ctx, span, a.taskspace) },
			})
			if err != nil {
				return err
			}
			a.compaction = cp
			return nil
		},
	})
}

// compactionInstructions 补上编码 Agent 特有的关键事实，接在 goagent 默认摘要提示词之后。
const compactionInstructions = "关键事实还须包括涉及的文件路径与执行过的命令。"

// 摘要请求中单条消息的上限，避免个别超长的工具结果撑满摘要模型的上下文。
const maxRenderedRunes = 4000

// estimateMessage 与压缩触发判断用同一估算：文本按 contextpolicy.EstimateTokens，每张图片另计。
func estimateMessage(m llm.Message) int {
	return contextpolicy.EstimateTokens(m) + len(m.Images)*constants.DefaultImageTokens
}

// notUserWords 是不算用户原话的用户消息：loop-detect 的提醒与 verify-before-stop 的反馈随区间丢弃。
func notUserWords(m llm.Message) bool {
	return strings.HasPrefix(m.Content, loopMarkerPrefix) || strings.HasPrefix(m.Content, verifyFeedbackPrefix)
}

// keepMessages 从被压缩的部分挑出原样保留的消息，按原顺序返回：最近一次成功的计划模式切换先占用至多一半预算，
// 余下的交给 contextpolicy.KeepUserMessages 挑用户原话。切换保留为工具调用与结果而不改写成文本：
// plan 模式恢复只认 plan 工具的结果，用户文本伪造不了，之后再进入计划模式也不会被旧计划覆盖。
func keepMessages(span []llm.Message, limit int) []llm.Message {
	at, pair := planSwitch(span, limit/2)
	used := 0
	for _, m := range pair {
		used += estimateMessage(m) + stateTokens(m)
	}
	users := contextpolicy.KeepUserMessages(span, limit-used, estimateMessage, notUserWords)
	if at < 0 {
		return users
	}
	// KeepUserMessages 只返回消息，按内容对回原位置；内容重复时切换与用户原话的先后可能错一位，不影响恢复。
	out := make([]llm.Message, 0, len(users)+len(pair))
	j := 0
	for i, m := range span {
		if i == at {
			out = append(out, pair...)
		}
		if j < len(users) && m.Role == "user" && m.Content == users[j].Content && !notUserWords(m) && !contextpolicy.IsSummary(m) {
			out = append(out, users[j])
			j++
		}
	}
	return out
}

// planSwitch 返回区间里最近一次成功的计划模式切换：结果的位置，以及发起调用的 assistant 消息与结果；没有时位置为 -1。
// 那条 assistant 只有这一个调用、且整条在 budget 内时原样保留，ReasoningContent 与 ProviderState 随之保留，
// DeepSeek 思考模式与 Gemini 在同一轮内续接需要它们。否则派生一条只含这次调用的消息：保留 ReasoningContent，
// 丢弃正文与 ProviderState（提供方会校验状态与正文、调用一一对应），计划与推理各截断到约 budget 个估算 token，
// 避免一份长计划让每步都触发压缩。
func planSwitch(span []llm.Message, budget int) (int, []llm.Message) {
	type origin struct {
		msg  int
		call llm.ToolCall
	}
	calls := map[string]origin{}
	at := -1
	var from origin
	for i, m := range span {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == ToolEnterPlanMode || tc.Function.Name == ToolExitPlanMode {
				calls[tc.ID] = origin{msg: i, call: tc}
			}
		}
		var r planResult
		if o, ok := calls[m.ToolCallID]; ok && m.Role == "tool" && json.Unmarshal([]byte(m.Content), &r) == nil &&
			(r.PlanMode == planEntered || r.PlanMode == planExited) {
			at, from = i, o
		}
	}
	if at < 0 {
		return -1, nil
	}
	if whole := span[from.msg]; len(whole.ToolCalls) == 1 && estimateMessage(whole)+stateTokens(whole) <= budget {
		return at, []llm.Message{whole, span[at]}
	}
	call := from.call
	if call.Function.Name == ToolExitPlanMode {
		var args struct {
			Plan string `json:"plan"`
		}
		if json.Unmarshal([]byte(call.Function.Arguments), &args) == nil && len(args.Plan) > budget*3 {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(map[string]string{"plan": truncateBytes(args.Plan, budget*3)})
			call.Function.Arguments = strings.TrimSuffix(b.String(), "\n")
		}
	}
	derived := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}, ReasoningContent: span[from.msg].ReasoningContent}
	if len(derived.ReasoningContent) > budget*3 {
		derived.ReasoningContent = truncateBytes(derived.ReasoningContent, budget*3)
	}
	return at, []llm.Message{derived, span[at]}
}

const truncatedMark = "…（已截断）"

// truncateBytes 把 s 截到至多 n 字节并退回到完整字符，加截断标记；估算按字节数的三分之一。
// 先去掉已有的标记，再次压缩时结果不变。
func truncateBytes(s string, n int) string {
	s = strings.TrimSuffix(s, truncatedMark)
	if len(s) <= n {
		return s + truncatedMark
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + truncatedMark
}

// stateTokens 估算提供方状态的体积：EstimateTokens 不计它，而 Gemini、Anthropic 的状态里带着思考内容与签名。
func stateTokens(m llm.Message) int {
	if m.ProviderState == nil {
		return 0
	}
	return len(m.ProviderState.Data) / 3
}

// annotate 生成接在摘要后的附注：停滞提示与任务工作区概况。contextpolicy 把旧摘要交给摘要模型前会去掉附注，
// 过时的内容不会被抄进新摘要。附注只是指引，工作区读取失败时省略工作区部分，不让压缩失败。
func annotate(ctx context.Context, span []llm.Message, space taskspace.Space) string {
	var parts []string
	if n := stalledStreak(span); n >= 2 {
		note := fmt.Sprintf(thrashNote, n)
		if space != nil && taskspace.TaskFrom(ctx) != "" {
			note += thrashNoteTaskspace
		}
		parts = append(parts, note)
	}
	if space != nil && taskspace.TaskFrom(ctx) != "" {
		if s, err := taskspaceNote(ctx, space); err == nil && s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// 附注中工作区部分的上限：获批计划只给开头，条目索引只列最近的，正文由模型按需用 workspace_read 读取。
const (
	approvedNoteBytes = 1000
	indexNoteEntries  = 30
)

// ownNote 汇总当前写前缀下的待办与获批计划。
func ownNote(ctx context.Context, space taskspace.Space) ([]string, error) {
	var parts []string
	todos, err := Todos(ctx, space)
	switch {
	case agentErrors.IsKind(err, agentErrors.KindInvalidInput):
		// 模型可经 workspace_write 覆盖清单；只丢待办，获批计划与索引照常给出。
		parts = append(parts, todosBrokenNote)
	case err != nil:
		return nil, err
	case len(todos) > 0:
		var b strings.Builder
		b.WriteString("当前待办：")
		for _, t := range todos {
			fmt.Fprintf(&b, "\n- [%s] %s", t.Status, t.Content)
		}
		parts = append(parts, b.String())
	}
	prefix, _ := ownPrefix(ctx)
	plan, err := space.Read(ctx, taskspace.ClassPlan, prefix+taskspace.KeyApproved)
	if agentErrors.IsKind(err, agentErrors.KindNotFound) {
		return parts, nil
	}
	if err != nil {
		return nil, err
	}
	body := plan.Body
	if len(body) > approvedNoteBytes {
		body = truncateBytes(body, approvedNoteBytes)
	}
	return append(parts, fmt.Sprintf("获批计划（plan/%s v%d）：\n%s", plan.Key, plan.Version, body)), nil
}

// taskspaceNote 汇总当前写前缀下的待办、获批计划与视图内的条目索引。
func taskspaceNote(ctx context.Context, space taskspace.Space) (string, error) {
	var parts []string
	// 只读视图没有自己的前缀，也就没有自己的待办与获批计划，只列条目索引。
	if _, ok := ownPrefix(ctx); ok {
		own, err := ownNote(ctx, space)
		if err != nil {
			return "", err
		}
		parts = append(parts, own...)
	}
	entries, err := space.List(ctx, "", "")
	if err != nil {
		return "", err
	}
	if len(entries) > 0 {
		var b strings.Builder
		b.WriteString("工作区条目（正文用 workspace_read 读取）：")
		shown := entries[max(0, len(entries)-indexNoteEntries):]
		for _, e := range shown {
			fmt.Fprintf(&b, "\n- %s/%s v%d", e.Class, e.Key, e.Version)
		}
		if n := len(entries) - len(shown); n > 0 {
			fmt.Fprintf(&b, "\n另有 %d 条较早的条目未列出。", n)
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, "\n\n"), nil
}

// thrashNote 在连续几次压缩之间都没有修改文件或提交时附在摘要后。常见两种循环：要同时看的文件放不进上下文，
// 读进来就被压缩掉再读；反复调试，输出随即被压缩，结论留不下来。压缩删掉了历史，loop-detect 看不到这些重复。
// 次数从旧摘要的附注中解析，持久运行恢复时结果一致。
const thrashNote = "注意：上下文空间有限，连续 %d 次压缩之间没有修改文件或提交，读到的内容和调试输出随即被压缩掉。" +
	"不要一次读入多个文件，也不要反复调试同一处；根据摘要中已有的结论直接修改，或换一种思路。"

// thrashNoteTaskspace 在装配了 taskspace 组件时接在停滞提示后。
const thrashNoteTaskspace = "需要保留的发现先用 workspace_write 记为 note。"

const todosBrokenNote = "待办清单无法解析，用 todo_write 重写。"

var thrashCount = regexp.MustCompile(`连续 (\d+) 次压缩之间没有修改文件或提交`)

// progressTools 推进任务：两次压缩之间调用过其中之一，stalledStreak 就清零。run_command 也可能改文件，
// 但多用于运行测试与调试，不计入。
var progressTools = []string{coding.ToolWriteFile, coding.ToolEditFile, coding.ToolMultiEdit, coding.ToolGitCommit}

// stalledStreak 返回区间所代表的连续停滞压缩次数：区间里有旧摘要、旧摘要之后有工具调用但都不推进任务时，
// 在旧摘要记下的次数上加一；否则为 0。
func stalledStreak(span []llm.Message) int {
	last := -1
	for i, m := range span {
		if contextpolicy.IsSummary(m) {
			last = i
		}
	}
	if last < 0 {
		return 0
	}
	calls := 0
	for _, m := range span[last+1:] {
		for _, tc := range m.ToolCalls {
			if slices.Contains(progressTools, tc.Function.Name) {
				return 0
			}
			// 上次压缩保留下来的计划模式切换也在旧摘要之后，不算新的调用；与新发起的切换分不开，一并不计。
			if tc.Function.Name != ToolEnterPlanMode && tc.Function.Name != ToolExitPlanMode {
				calls++
			}
		}
	}
	if calls == 0 {
		return 0
	}
	prev := 1
	if m := thrashCount.FindStringSubmatch(span[last].Content); m != nil {
		prev, _ = strconv.Atoi(m[1])
	}
	return prev + 1
}
