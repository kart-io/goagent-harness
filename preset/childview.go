package preset

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/kart-io/goagent/core/taskspace"
)

// childView 派生子 Agent 的工作区视图：读范围同父级，写范围是父级自有前缀下的实例前缀；
// 父级没有可写前缀时子 Agent 只读。运行未绑定任务时原样返回。
func childView(ctx context.Context, name, instance string) (context.Context, error) {
	if taskspace.TaskFrom(ctx) == "" {
		return ctx, nil
	}
	v := taskspace.View{Read: taskspace.ViewFrom(ctx).Read}
	if own, ok := ownPrefix(ctx); ok {
		p, err := taskspace.ChildPrefix(own, name, instance)
		if err != nil {
			return nil, err
		}
		v.Write = []string{p}
	}
	return taskspace.WithView(ctx, v)
}

// keyInstance 由可重放的执行键得出实例：重放与重启后前缀不变。
func keyInstance(key string) string { return sha256Hex(key)[:16] }

// randomInstance 用于不会被重放的调用。
func randomInstance() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// restoreView 在没有父级 ctx 时还原持久化的视图。WithView 一次只能进入一层子 Agent 区，
// 所以按 agents/<名>/<实例>/ 逐层收窄到 write。write 为空表示只读。
func restoreView(ctx context.Context, task string, read []string, write string) (context.Context, error) {
	ctx = taskspace.WithTask(ctx, task)
	segs := strings.Split(strings.TrimSuffix(write, "/"), "/")
	for i := 0; write != "" && i+3 < len(segs); i++ {
		if segs[i]+"/" != taskspace.AgentsSegment {
			continue
		}
		step := strings.Join(segs[:i+3], "/") + "/"
		var err error
		if ctx, err = taskspace.WithView(ctx, taskspace.View{Read: []string{""}, Write: []string{step}}); err != nil {
			return nil, err
		}
		i += 2
	}
	v := taskspace.View{Read: read}
	if write != "" {
		v.Write = []string{write}
	}
	return taskspace.WithView(ctx, v)
}

// maxChildRefs 与 Put 的引用上限一致，父级可以把整组引用原样写进自己的条目。
const maxChildRefs = 16

// addChildRefs 把子 Agent 写前缀下的条目引用放进工具结果，供父级整理进自己的条目。
// 用父级 ctx 列出：父级读不到的条目给了也没用。多于上限时只留最近写入的，并标记截断，
// 其余由模型用 workspace_list 按前缀取。列出失败不影响已完成的委派，只附上原因。
func addChildRefs(ctx context.Context, space taskspace.Space, prefix string, out map[string]any) {
	if space == nil || prefix == "" {
		return
	}
	list, err := space.List(ctx, "", prefix)
	if err != nil {
		out["refs_error"] = rejectMessage(err)
		return
	}
	if len(list) > maxChildRefs {
		out["refs_truncated"] = true
		list = list[len(list)-maxChildRefs:]
	}
	refs := make([]taskspace.Ref, 0, len(list))
	for _, s := range list {
		refs = append(refs, taskspace.Ref{Kind: taskspace.RefEntry, Locator: taskspace.EntryLocator(s.Class, s.Key, s.Version), SHA256: s.Digest})
	}
	if len(refs) > 0 {
		out["refs"] = refs
	}
}
