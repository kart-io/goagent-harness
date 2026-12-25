package preset

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kart-io/goagent-harness/background"
	"github.com/kart-io/goagent-harness/planning"
	"github.com/kart-io/goagent/builder"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/core/taskspace"
	agentErrors "github.com/kart-io/goagent/errors"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

func mustView(t *testing.T, ctx context.Context, v taskspace.View) context.Context {
	t.Helper()
	ctx, err := taskspace.WithView(ctx, v)
	require.NoError(t, err)
	return ctx
}

func mustChild(t *testing.T, ctx context.Context, name, instance string) context.Context {
	t.Helper()
	ctx, err := childView(ctx, name, instance)
	require.NoError(t, err)
	return ctx
}

// 子视图只凭持久化的任务、读范围与最终写前缀就能在新 ctx 上还原，包括多层嵌套和不在根下的父前缀。
func TestRestoreView(t *testing.T) {
	root := taskspace.WithTask(context.Background(), testTask)
	cases := []struct {
		name  string
		ctx   context.Context
		write string
	}{
		{"direct", mustChild(t, root, "a", "1"), "agents/a/1/"},
		{"nested", mustChild(t, mustChild(t, root, "a", "1"), "b", "2"), "agents/a/1/agents/b/2/"},
		{"under own prefix", mustChild(t, mustView(t, root, taskspace.View{Read: []string{""}, Write: []string{"work/"}}), "a", "1"), "work/agents/a/1/"},
		{"under narrowed child", mustChild(t, mustView(t, mustChild(t, root, "a", "1"), taskspace.View{Read: []string{""}, Write: []string{"agents/a/1/notes/"}}), "x", "y"), "agents/a/1/notes/agents/x/y/"},
		{"narrow read", mustChild(t, mustView(t, root, taskspace.View{Read: []string{"docs/", "agents/"}, Write: []string{"docs/"}}), "a", "1"), "docs/agents/a/1/"},
		{"name equals agents", mustChild(t, mustChild(t, root, "agents", "agents"), "agents", "2"), "agents/agents/agents/agents/agents/2/"},
		{"read only", mustChild(t, mustView(t, root, taskspace.View{Read: []string{"docs/"}}), "a", "1"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := taskspace.ViewFrom(c.ctx)
			if c.write == "" {
				require.Empty(t, want.Write)
			} else {
				require.Equal(t, []string{c.write}, want.Write)
			}
			got, err := restoreView(context.Background(), testTask, want.Read, c.write)
			require.NoError(t, err)
			require.Equal(t, testTask, taskspace.TaskFrom(got))
			require.Equal(t, want, taskspace.ViewFrom(got))
		})
	}
}

func TestChildView(t *testing.T) {
	bare := context.Background()
	got, err := childView(bare, "a", "1")
	require.NoError(t, err)
	require.Equal(t, bare, got, "未绑定任务时原样返回")

	root := taskspace.WithTask(context.Background(), testTask)
	for _, name := range []string{"a/b", ""} {
		_, err = childView(root, name, "1")
		require.Error(t, err, name)
	}
	require.NotEqual(t, randomInstance(), randomInstance())
	require.Equal(t, keyInstance("k"), keyInstance("k"))
	require.Len(t, keyInstance("k"), 16)
}

const foregroundSet = `presets:
  - {id: lead, components: [{id: sub, use: subagent, config: {preset: worker}}, {id: perms, use: permissions, config: {approval: never, rules: [{tool: "*", decision: allow}]}}]}
  - {id: worker, components: [{id: persona, use: persona, config: {prompt: 你是助手}}]}`

type viewProbe struct {
	mu    sync.Mutex
	tasks []string
	views []taskspace.View
}

func (p *viewProbe) record(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tasks = append(p.tasks, taskspace.TaskFrom(ctx))
	p.views = append(p.views, taskspace.ViewFrom(ctx))
}

func (p *viewProbe) last() (string, taskspace.View) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tasks[len(p.tasks)-1], p.views[len(p.views)-1]
}

func childPrefix(name, key string) string {
	return "agents/" + name + "/" + keyInstance(key) + "/"
}

// 前台子 Agent：持久调用的前缀由调用级执行键决定，重启（新的日志）后不变；没有可重放身份时每次调用各用一个前缀。
func TestForegroundSubagentView(t *testing.T) {
	probe := &viewProbe{}
	asm, err := Build(context.Background(), mustGetID(t, "lead", trusted(foregroundSet)), Host{ArtifactDir: t.TempDir(),
		RunAgent: func(ctx context.Context, _ *Assembly, _ string) (string, error) {
			probe.record(ctx)
			return "完成", nil
		}})
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	tool := byToolName(asm)["agent_worker"]
	bound := taskspace.WithTask(context.Background(), testTask)
	durableRun := func() context.Context {
		store, err := durable.NewFileStore(t.TempDir())
		require.NoError(t, err)
		return durable.WithJournal(durable.WithExecutionKey(bound, "run"), store)
	}
	invoke := func(ctx context.Context, callID string) taskspace.View {
		out, err := tool.Invoke(ctx, &interfaces.ToolInput{CallID: callID, Args: map[string]any{"task": "x"}})
		require.NoError(t, err)
		require.True(t, out.Success, "%+v", out)
		task, v := probe.last()
		require.Equal(t, taskspace.TaskFrom(ctx), task)
		return v
	}

	want := childPrefix("agent_worker", durable.ChildKey("run", "tool/c1"))
	require.Equal(t, []string{want}, invoke(durableRun(), "c1").Write)
	require.Equal(t, []string{want}, invoke(durableRun(), "c1").Write, "重启后同一调用同一前缀")
	require.Equal(t, []string{""}, invoke(durableRun(), "c1").Read)
	require.NotEqual(t, want, invoke(durableRun(), "c2").Write[0])

	// 没有日志时无从续接，每次调用独立前缀。
	first, second := invoke(bound, "c1"), invoke(bound, "c1")
	require.NotEqual(t, first.Write, second.Write, "no journal")
	require.True(t, strings.HasPrefix(first.Write[0], "agents/agent_worker/"), "no journal")
	// 持久执行缺 CallID 时写工具直接拒绝，不再回退到独立前缀（goagent v0.82 起默认 fail-closed）。
	_, err = tool.Invoke(durableRun(), &interfaces.ToolInput{Args: map[string]any{"task": "x"}})
	require.ErrorContains(t, err, "requires CallID")

	readOnly := mustView(t, bound, taskspace.View{Read: []string{"docs/"}})
	v := invoke(readOnly, "c1")
	require.Empty(t, v.Write, "父级只读时子级也只读")
	require.Equal(t, []string{"docs/"}, v.Read)

	out, err := tool.Invoke(context.Background(), &interfaces.ToolInput{CallID: "c1", Args: map[string]any{"task": "x"}})
	require.NoError(t, err)
	require.True(t, out.Success)
	task, _ := probe.last()
	require.Empty(t, task, "未绑定任务的父调用不给子级绑定")
}

// 后台子 Agent 的视图随记录持久化：重启后 Runner 还原同一视图，嵌套的后台子级写在父级前缀之内。
func TestBackgroundSubagentViewSurvivesRestart(t *testing.T) {
	set := `presets:
 - id: lead
   components:
    - {id: d, use: subagent, config: {preset: middle, maxDepth: 2, mode: background}}
    - {id: perms, use: permissions, config: {approval: never, rules: [{tool: "*", decision: allow}]}}
 - id: middle
   components:
    - {id: d, use: subagent, config: {preset: leaf, maxDepth: 2, mode: background}}
    - {id: perms, use: permissions, config: {approval: never, rules: [{tool: "*", decision: allow}]}}
 - id: leaf
   components:
    - {id: persona, use: persona, config: {prompt: 你是助手}}
`
	dir := t.TempDir()
	probe := &viewProbe{}
	entered := make(chan struct{}, 1)
	host := Host{ArtifactDir: t.TempDir(), RunAgent: func(ctx context.Context, asm *Assembly, _ string) (string, error) {
		probe.record(ctx)
		if tool, ok := byToolName(asm)["agent_leaf"]; ok {
			out, err := tool.Invoke(ctx, &interfaces.ToolInput{CallID: "c", ExecutionKey: "inner", Args: map[string]any{"task": "内层"}})
			if err != nil {
				return "", err
			}
			return out.Result.(map[string]any)["child_id"].(string), nil
		}
		entered <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	first := fastManager(t, dir, (&noticeLog{}).add)
	host.Background = first
	lead := mustGetID(t, "lead", trusted(set))
	asm, err := Build(context.Background(), lead, host)
	require.NoError(t, err)
	stop := runManager(t, first)
	ctx := mustView(t, taskspace.WithTask(context.Background(), testTask), taskspace.View{Read: []string{""}, Write: []string{"work/"}})
	out, err := byToolName(asm)["agent_middle"].Invoke(ctx, &interfaces.ToolInput{CallID: "c", ExecutionKey: "outer", Args: map[string]any{"task": "x"}})
	require.NoError(t, err)
	require.True(t, out.Success, "%+v", out)
	middle := "work/" + childPrefix("agent_middle", callKey("outer"))
	inner := waitChild(t, first, callKey("outer"), background.StatusCompleted).Result
	<-entered
	task, v := probe.last()
	require.Equal(t, testTask, task)
	leafPrefix := middle + childPrefix("agent_leaf", inner)
	require.Equal(t, taskspace.View{Read: []string{""}, Write: []string{leafPrefix}}, v)
	record, err := first.Get(context.Background(), inner)
	require.NoError(t, err)
	require.Equal(t, leafPrefix, record.SpaceWrite)
	stop()
	require.NoError(t, asm.Close())

	second := fastManager(t, dir, (&noticeLog{}).add)
	host.Background = second
	asm, err = Build(context.Background(), lead, host)
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	runManager(t, second)
	<-entered
	task, v = probe.last()
	require.Equal(t, testTask, task)
	require.Equal(t, taskspace.View{Read: []string{""}, Write: []string{leafPrefix}}, v, "重启后还原同一视图")
}

// 规划成员每次尝试一个前缀：同一尝试重放前缀不变，不同尝试互不相同。
func TestPlanningMemberViewPerAttempt(t *testing.T) {
	probe := &viewProbe{}
	m := &planningRequestModel{finalModel: finalModel{answer: `{"outcome":"produced"}`}}
	asm, a := planningFixture(t, func(ctx context.Context, asm *Assembly, a planning.Assignment) (tools.OwnedRunnable[any, *builder.AgentOutput], error) {
		probe.record(ctx)
		return PlanningBuilderFactory(m, 2)(ctx, asm, a)
	})
	e, err := asm.PlanningExecutor()
	require.NoError(t, err)
	var prefixes []string
	for _, key := range []string{"attempt-1", "attempt-2", "attempt-1"} {
		a.AttemptKey = key
		_, err = e.Execute(taskspace.WithTask(planningTestContext(t), testTask), a)
		require.NoError(t, err)
		task, v := probe.last()
		require.Equal(t, testTask, task)
		require.Len(t, v.Write, 1)
		require.Equal(t, childPrefix("team", key), v.Write[0])
		prefixes = append(prefixes, v.Write[0])
	}
	require.NotEqual(t, prefixes[0], prefixes[1])
	require.Equal(t, prefixes[0], prefixes[2])
}

func TestPlanningRejectsRowIDWithSlash(t *testing.T) {
	p := mustGetID(t, "lead", trusted(`presets:
- id: lead
  components: [{id: "a/b", use: planning-members, config: {members: [{id: analyst, preset: child}]}}]
- id: child
  components: [{id: lookup, use: test-planning-lookup}]`))
	_, err := Build(t.Context(), p, Host{PlanningMembers: []planning.Member{{ID: "analyst", Version: "v1", EffectClass: "read_only"}}, PlanningAgentFactory: PlanningBuilderFactory(finalModel{}, 1)})
	require.ErrorContains(t, err, "工作区前缀段")
}

// 后台记录：未绑定任务时不记视图；父级只读时子级只读；记录里的读列表损坏时子工作失败，不以全视图运行。
func TestBackgroundSubagentSpaceRecord(t *testing.T) {
	set := `presets:
  - {id: lead, components: [{id: sub, use: subagent, config: {preset: worker, mode: background}}, {id: perms, use: permissions, config: {approval: never, rules: [{tool: "*", decision: allow}]}}]}
  - {id: worker, components: [{id: persona, use: persona, config: {prompt: 你是助手}}]}`
	probe := &viewProbe{}
	m := fastManager(t, t.TempDir(), (&noticeLog{}).add)
	asm, err := Build(context.Background(), mustGetID(t, "lead", trusted(set)), Host{ArtifactDir: t.TempDir(), Background: m,
		RunAgent: func(ctx context.Context, _ *Assembly, _ string) (string, error) {
			probe.record(ctx)
			return "完成", nil
		}})
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	defer runManager(t, m)()
	tool := byToolName(asm)["agent_worker"]
	spawn := func(ctx context.Context, key string) background.Record {
		out, err := tool.Invoke(ctx, &interfaces.ToolInput{CallID: "c", ExecutionKey: key, Args: map[string]any{"task": "x"}})
		require.NoError(t, err)
		require.True(t, out.Success, "%+v", out)
		return waitChild(t, m, callKey(key), background.StatusCompleted)
	}

	record := spawn(context.Background(), "unbound")
	require.Empty(t, record.SpaceTask)
	require.Empty(t, record.SpaceRead)
	task, _ := probe.last()
	require.Empty(t, task)

	readOnly := mustView(t, taskspace.WithTask(context.Background(), testTask), taskspace.View{Read: []string{"docs/"}})
	record = spawn(readOnly, "readonly")
	require.Equal(t, testTask, record.SpaceTask)
	require.JSONEq(t, `["docs/"]`, record.SpaceRead)
	require.Empty(t, record.SpaceWrite)
	task, v := probe.last()
	require.Equal(t, testTask, task)
	require.Equal(t, taskspace.View{Read: []string{"docs/"}}, v)

	broken := record.Task
	broken.ID, broken.SpaceRead = "broken", "not json"
	_, err = m.Spawn(context.Background(), broken)
	require.NoError(t, err)
	require.Equal(t, "execution", waitChild(t, m, "broken", background.StatusFailed).FailureKind)
	require.Len(t, probe.tasks, 2, "损坏的记录不运行子 Agent")
}

// writeEntries 让子 Agent 在自己的写前缀下写 task 指定数量的条目。
func writeEntries(space taskspace.Space) func(context.Context, *Assembly, string) (string, error) {
	return func(ctx context.Context, _ *Assembly, task string) (string, error) {
		n, err := strconv.Atoi(task)
		if err != nil {
			return "", err
		}
		for i := range n {
			key := taskspace.ViewFrom(ctx).Write[0] + fmt.Sprintf("k%02d", i)
			if _, err := space.Write(ctx, taskspace.Put{Class: taskspace.ClassNote, Key: key, Body: key}); err != nil {
				return "", err
			}
		}
		return "完成", nil
	}
}

// replayRefs 按日志往返后的形态取回引用：持久重放时工具结果来自 JSON，不再是 []taskspace.Ref。
func replayRefs(t *testing.T, v any) []taskspace.Ref {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	var replayed any
	require.NoError(t, json.Unmarshal(data, &replayed))
	data, err = json.Marshal(replayed)
	require.NoError(t, err)
	var refs []taskspace.Ref
	require.NoError(t, json.Unmarshal(data, &refs))
	return refs
}

type failingList struct{ taskspace.Space }

func (failingList) List(context.Context, taskspace.Class, string) ([]taskspace.Summary, error) {
	return nil, agentErrors.New(agentErrors.KindInternal, "存储不可用")
}

// 前台子 Agent 完成后返回它写下的条目引用：父级能按引用校验读取；多于上限时留最近写入的并标记截断。
func TestForegroundSubagentRefs(t *testing.T) {
	space := openSpace(t, t.TempDir())
	bound := taskspace.WithTask(context.Background(), testTask)
	cases := []struct {
		name      string
		space     taskspace.Space
		ctx       context.Context
		task      string
		keys      []int // 期望引用的条目序号
		truncated bool
		refsError string
	}{
		{"two entries", space, bound, "2", []int{0, 1}, false, ""},
		{"nothing written", space, bound, "0", nil, false, ""},
		{"at limit", space, bound, "16", []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, false, ""},
		{"one over limit", space, bound, "17", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, true, ""},
		{"over limit", space, bound, "18", []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17}, true, ""},
		{"unbound", space, context.Background(), "0", nil, false, ""},
		{"read only parent", space, mustView(t, bound, taskspace.View{Read: []string{""}}), "0", nil, false, ""},
		{"parent cannot read child prefix", space, mustView(t, bound, taskspace.View{Read: []string{"docs/"}, Write: []string{"work/"}}), "1", nil, false, ""},
		{"list fails", failingList{space}, bound, "1", nil, false, "存储不可用"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			asm, err := Build(context.Background(), mustGetID(t, "lead", trusted(foregroundSet)),
				Host{ArtifactDir: t.TempDir(), Taskspace: c.space, RunAgent: writeEntries(space)})
			require.NoError(t, err)
			defer func() { require.NoError(t, asm.Close()) }()
			out, err := byToolName(asm)["agent_worker"].Invoke(c.ctx, &interfaces.ToolInput{Args: map[string]any{"task": c.task}})
			require.NoError(t, err)
			require.True(t, out.Success, "%+v", out)
			result := out.Result.(map[string]any)
			require.Equal(t, "完成", result["answer"])
			if c.refsError != "" {
				require.Equal(t, c.refsError, result["refs_error"])
			} else {
				require.NotContains(t, result, "refs_error")
			}
			if c.truncated {
				require.Equal(t, true, result["refs_truncated"])
			} else {
				require.NotContains(t, result, "refs_truncated")
			}
			if len(c.keys) == 0 {
				require.NotContains(t, result, "refs")
				return
			}
			refs := replayRefs(t, result["refs"])
			require.Len(t, refs, len(c.keys))
			for i, ref := range refs {
				e, err := space.Resolve(c.ctx, ref)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(e.Key, "agents/agent_worker/"), e.Key)
				require.True(t, strings.HasSuffix(e.Key, fmt.Sprintf("/k%02d", c.keys[i])), e.Key)
			}
		})
	}
}

// 后台子工作完成后，状态查询附上它写下的条目引用；其他任务查询时不附。
func TestBackgroundSubagentRefs(t *testing.T) {
	set := `presets:
  - {id: lead, components: [{id: sub, use: subagent, config: {preset: worker, mode: background}}, {id: perms, use: permissions, config: {approval: never, rules: [{tool: "*", decision: allow}]}}]}
  - {id: worker, components: [{id: persona, use: persona, config: {prompt: 你是助手}}]}`
	space := openSpace(t, t.TempDir())
	m := fastManager(t, t.TempDir(), (&noticeLog{}).add)
	asm, err := Build(context.Background(), mustGetID(t, "lead", trusted(set)), Host{ArtifactDir: t.TempDir(), Background: m, Taskspace: space, RunAgent: writeEntries(space)})
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	defer runManager(t, m)()
	bound := taskspace.WithTask(context.Background(), testTask)
	out, err := byToolName(asm)["agent_worker"].Invoke(bound, &interfaces.ToolInput{CallID: "c", ExecutionKey: "k", Args: map[string]any{"task": "2"}})
	require.NoError(t, err)
	require.True(t, out.Success, "%+v", out)
	waitChild(t, m, callKey("k"), background.StatusCompleted)

	status := func(ctx context.Context) map[string]any {
		out, err := byToolName(asm)["agent_worker_status"].Invoke(ctx, &interfaces.ToolInput{Args: map[string]any{"child_id": callKey("k")}})
		require.NoError(t, err)
		require.True(t, out.Success, "%+v", out)
		return out.Result.(map[string]any)
	}
	refs := replayRefs(t, status(bound)["refs"])
	require.Len(t, refs, 2)
	for _, ref := range refs {
		e, err := space.Resolve(bound, ref)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(e.Key, childPrefix("agent_worker", callKey("k"))), e.Key)
	}
	// 另一任务的同一前缀下也有条目，但不属于这个子工作。
	other := taskspace.WithTask(context.Background(), "other")
	_, err = writeEntries(space)(mustChild(t, other, "agent_worker", keyInstance(callKey("k"))), nil, "1")
	require.NoError(t, err)
	require.NotContains(t, status(other), "refs")
	require.NotContains(t, status(context.Background()), "refs")
}
