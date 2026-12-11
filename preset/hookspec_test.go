package preset

import (
	"context"
	"testing"

	"github.com/kart-io/goagent/builder"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

func init() {
	Register(Spec[struct{}]{Name: "test-hook-names", Version: "1", Build: func(_ context.Context, a *Assembler, _ *struct{}) error {
		for range 2 {
			a.AddPreStep(func(context.Context, *builder.Step) (builder.PreStepResult, error) {
				return builder.PreStepResult{}, nil
			})
			a.AddPreHook(func(context.Context, *tools.Call) (tools.PreDecision, error) { return tools.PreDecision{}, nil })
		}
		a.AddRequest(func(context.Context, *builder.ModelRequest) error { return nil })
		a.AddTools(tools.NewFunctionTool(a.ComponentID(), "测试工具", `{"type":"object"}`, func(context.Context, map[string]any) (any, error) { return "ok", nil }))
		a.AddPostHook(func(context.Context, *tools.Call, *interfaces.ToolOutput) (tools.PostDecision, error) {
			return tools.PostDecision{}, nil
		})
		return nil
	}})
}

func hookNamesFixture(t *testing.T) *Assembly {
	t.Helper()
	p := mustGetID(t, "lead", trusted(`presets:
- id: lead
  components: [{id: x, use: test-hook-names}, {id: y, use: test-hook-names}]`))
	asm, err := Build(t.Context(), p, Host{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	return asm
}

func ruleNames[H any](rules []builder.HookRule[H]) []string {
	names := make([]string, len(rules))
	for i, r := range rules {
		names[i] = r.Spec.Name
	}
	return names
}

// 会话授权按钩子名持久化，同一组件多次登记的钩子须得到互不相同且每次装配都一样的名字。
func TestAssemblerHookNamesUniqueAndStable(t *testing.T) {
	asm := hookNamesFixture(t)
	require.Equal(t, []string{"lead/x/pre-step", "lead/x/pre-step#1", "lead/y/pre-step", "lead/y/pre-step#1"}, ruleNames(asm.Loop.PreStep))
	require.Equal(t, []string{"lead/x/request", "lead/y/request"}, ruleNames(asm.Loop.Request))

	var pipeline []string
	for _, s := range asm.Dispatcher.HookSpecs() {
		pipeline = append(pipeline, s.Name)
	}
	require.Equal(t, []string{"lead/policy", "lead/x/pre", "lead/x/pre#1", "lead/y/pre", "lead/y/pre#1", "lead/x/post", "lead/y/post"}, pipeline)

	again := hookNamesFixture(t)
	require.Equal(t, ruleNames(asm.Loop.PreStep), ruleNames(again.Loop.PreStep))
	require.Equal(t, asm.Dispatcher.HookSpecs(), again.Dispatcher.HookSpecs())
}

func TestConfigureAppendsTransientRetry(t *testing.T) {
	asm := hookNamesFixture(t)
	host := builder.HookRule[builder.RequestErrorHook]{Spec: tools.HookSpec{Name: "host/error"}, Hook: func(context.Context, *builder.RequestFailure) (builder.RequestErrorDecision, error) {
		return builder.RequestErrorDecision{}, nil
	}}
	for _, tc := range []struct {
		name       string
		recoveries int
		want       int
	}{
		{"未设置时补足重试次数", 0, transientRetries},
		{"宿主设置更大时保留", 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := builder.Spec{Client: &scriptModel{}, Loop: builder.LoopConfig{MaxIterations: 1, MaxRequestRecoveries: tc.recoveries}}
			in.Hooks.RequestErrorHooks = []builder.HookRule[builder.RequestErrorHook]{host}
			out := Configure(in, asm)
			require.Equal(t, []string{"host/error", RetryTransientHook}, ruleNames(out.Hooks.RequestErrorHooks))
			require.Len(t, in.Hooks.RequestErrorHooks, 1, "不得改写宿主传入的切片")
			require.Equal(t, tc.want, out.Loop.MaxRequestRecoveries)
			require.True(t, out.Loop.ToolErrorFeedback)
			require.Equal(t, ruleNames(asm.Loop.PreStep), ruleNames(out.Hooks.PreStep))
			require.Len(t, out.Tools, len(asm.Tools))
			_, err := builder.Build(t.Context(), out)
			require.NoError(t, err, "装配出的钩子名须能通过 builder 的唯一性校验")
		})
	}
}
