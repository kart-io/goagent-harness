package preset

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/kart-io/goagent-harness/background"
	"github.com/kart-io/goagent/builder"
	"github.com/kart-io/goagent/core/state"
	"github.com/kart-io/goagent/llm"
	"github.com/kart-io/goagent/tools"
)

// Loop 是组件贡献的循环扩展点，按组件在列表中的顺序排列。
type Loop struct {
	PreStep        []builder.HookRule[builder.PreStepHook]
	Request        []builder.HookRule[builder.RequestHook]
	RequestError   []builder.HookRule[builder.RequestErrorHook]
	TurnStopping   []builder.HookRule[builder.TurnStoppingHook]
	PromptSections []builder.PromptSection
	PromptContexts []builder.PromptContext
}

func (l *Loop) add(o Loop) {
	l.PreStep = append(l.PreStep, o.PreStep...)
	l.Request = append(l.Request, o.Request...)
	l.RequestError = append(l.RequestError, o.RequestError...)
	l.TurnStopping = append(l.TurnStopping, o.TurnStopping...)
	l.PromptSections = append(l.PromptSections, o.PromptSections...)
	l.PromptContexts = append(l.PromptContexts, o.PromptContexts...)
}

// AddPreStep 追加 PreStep 钩子，以组件 id 命名。
func (a *Assembler) AddPreStep(h builder.PreStepHook) {
	l := &a.slot().loop
	l.PreStep = append(l.PreStep, builder.HookRule[builder.PreStepHook]{Spec: a.hookSpec("pre-step", len(l.PreStep)), Hook: h})
}

// AddRequest 追加 Request 钩子，可按步调整推理强度、换模型。持久运行中须是确定性的：结果不入日志，恢复时重新执行。
func (a *Assembler) AddRequest(h builder.RequestHook) {
	l := &a.slot().loop
	l.Request = append(l.Request, builder.HookRule[builder.RequestHook]{Spec: a.hookSpec("request", len(l.Request)), Hook: h})
}

// AddRequestError 追加 RequestError 钩子。
func (a *Assembler) AddRequestError(h builder.RequestErrorHook) {
	l := &a.slot().loop
	l.RequestError = append(l.RequestError, builder.HookRule[builder.RequestErrorHook]{Spec: a.hookSpec("request-error", len(l.RequestError)), Hook: h})
}

// AddTurnStopping 追加 TurnStopping 钩子。
func (a *Assembler) AddTurnStopping(h builder.TurnStoppingHook) {
	l := &a.slot().loop
	l.TurnStopping = append(l.TurnStopping, builder.HookRule[builder.TurnStoppingHook]{Spec: a.hookSpec("turn-stopping", len(l.TurnStopping)), Hook: h})
}

// AddPromptSection 追加进入 system 的提示词段落。
func (a *Assembler) AddPromptSection(s builder.PromptSection) {
	a.slot().loop.PromptSections = append(a.slot().loop.PromptSections, s)
}

// AddPromptContext 追加每步重算的提示词上下文。
func (a *Assembler) AddPromptContext(c builder.PromptContext) {
	a.slot().loop.PromptContexts = append(a.slot().loop.PromptContexts, c)
}

// hookSpec 为本组件的第 n 个某类钩子命名。名字须在整个 Agent（含父 Agent 继承的调用前钩子）内唯一且跨装配稳定：
// 会话授权按名字持久化，改名会让已有授权失效。
func (a *Assembler) hookSpec(kind string, n int) tools.HookSpec {
	name := a.scopedName(a.ComponentID(), kind)
	if n > 0 {
		name += "#" + strconv.Itoa(n)
	}
	return tools.HookSpec{Name: name}
}

func (a *Assembler) scopedName(parts ...string) string {
	return strings.Join(append(slices.Clone(a.opts.scope), parts...), "/")
}

// transientRetries 是模型请求遇到 429、5xx 与连接错误时的重试次数。
const transientRetries = 3

// RetryTransientHook 是 Configure 追加的暂时性失败重试钩子的名字。
const RetryTransientHook = "preset/retry-transient"

const trackTaintHook = "preset/track-taint"

// trackTaint 在每次模型请求前（早于本步的工具调用）把后台子工作记录的污点并入 Agent 状态，并登记该状态供 Manager 落盘。
func trackTaint(ctx context.Context, _ *builder.ModelRequest) error {
	if u, ok := state.UnifiedStateFrom(ctx); ok {
		background.TrackTaint(ctx, u)
	}
	return nil
}

// Configure 把装配结果写入 Spec：系统提示词、工具与循环扩展点，其余字段保持调用方的设置。
// 编码 Agent 的会话很长，默认让模型看到可恢复的工具失败（ToolErrorFeedback），
// 并在组件钩子之后重试暂时性的模型请求失败（RetryTransient）。
// 恢复次数由全部 RequestError 钩子共享，goagent 中 0 表示不恢复，因此设为 transientRetries；调用方可在返回后调大。
// 装配了 compaction 组件时 Spec.Compaction 用它，覆盖调用方的设置；没有时保留调用方的设置。
func Configure(spec builder.Spec, asm *Assembly) builder.Spec {
	l := asm.Loop
	spec.SystemPrompt = asm.SystemPrompt
	spec.Tools = append(slices.Clone(spec.Tools), asm.Tools...)
	h := &spec.Hooks
	h.PreStep = append(slices.Clone(h.PreStep), l.PreStep...)
	h.RequestHooks = append(slices.Clone(h.RequestHooks), l.Request...)
	// 没有原生工具流的客户端不能装 Request 钩子，也不会调用工具产生新的污点。
	if _, ok := spec.Client.(llm.ToolStreamClient); ok && asm.trackTaint {
		h.RequestHooks = append(h.RequestHooks, builder.HookRule[builder.RequestHook]{Spec: tools.HookSpec{Name: trackTaintHook}, Hook: trackTaint})
	}
	h.TurnStopping = append(slices.Clone(h.TurnStopping), l.TurnStopping...)
	h.RequestErrorHooks = append(slices.Clone(h.RequestErrorHooks), l.RequestError...)
	h.RequestErrorHooks = append(h.RequestErrorHooks, builder.HookRule[builder.RequestErrorHook]{
		Spec: tools.HookSpec{Name: RetryTransientHook}, Hook: builder.RetryTransient(transientRetries, nil),
	})
	spec.Context.PromptSections = append(slices.Clone(spec.Context.PromptSections), l.PromptSections...)
	spec.Context.PromptContexts = append(slices.Clone(spec.Context.PromptContexts), l.PromptContexts...)
	spec.Loop.MaxRequestRecoveries = max(spec.Loop.MaxRequestRecoveries, transientRetries)
	spec.Loop.ToolErrorFeedback = true
	if asm.Compaction != nil {
		spec.Compaction = asm.Compaction
	}
	return spec
}
