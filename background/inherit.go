package background

import (
	"context"
	"slices"
	"sync"

	"github.com/kart-io/goagent/core/state"
	"github.com/kart-io/goagent/interfaces"
)

// Authority 是发起子工作时绑定的主体与权限范围。
type Authority struct {
	Principal interfaces.Principal      `json:"principal"`
	Scope     interfaces.AuthorityScope `json:"scope"`
}

func authorityOf(ctx context.Context) *Authority {
	principal, ok := interfaces.PrincipalFrom(ctx)
	if !ok {
		return nil
	}
	scope, _ := interfaces.AuthorityScopeFrom(ctx)
	return &Authority{Principal: principal, Scope: scope}
}

// restoreAuthority 在没有发起者 ctx 时重新绑定记录的主体与权限范围。ctx 已绑定的范围比记录更窄时报错，不放宽。
func restoreAuthority(ctx context.Context, record Record) (context.Context, error) {
	if record.Authority == nil {
		return ctx, nil
	}
	return interfaces.BindAuthority(ctx, record.Authority.Principal, record.Authority.Scope)
}

func taintOf(ctx context.Context) []string {
	if u, ok := state.UnifiedStateFrom(ctx); ok {
		return u.TaintedBy()
	}
	return nil
}

func mergeTaint(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

type taintKey struct{}

// taintTracker 收集一次运行的污点：inherited 来自记录，states 是运行中各 Agent 的状态。
type taintTracker struct {
	inherited []string

	mu     sync.Mutex
	states []*state.UnifiedState
}

func (t *taintTracker) labels() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := slices.Clone(t.inherited)
	for _, u := range t.states {
		out = mergeTaint(out, u.TaintedBy())
	}
	return out
}

// TrackTaint 把记录中的污点并入 u，并让 u 的污点随子工作的结果落盘。Runner 对执行子工作的 Agent 状态调用它，
// 须早于该 Agent 的第一次工具调用；同一状态可重复调用。ctx 不来自 Manager 时不做任何事。
// preset 装配并经 preset.Configure 配置的后台子 Agent 已自动调用。
func TrackTaint(ctx context.Context, u *state.UnifiedState) {
	t, _ := ctx.Value(taintKey{}).(*taintTracker)
	if t == nil || u == nil {
		return
	}
	u.AddTaint(t.inherited...)
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.Contains(t.states, u) {
		t.states = append(t.states, u)
	}
}
