package preset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kart-io/goagent/builder"
	"github.com/kart-io/goagent/builder/contextpolicy"
	"github.com/kart-io/goagent/constants"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/core/taskspace"
	agentErrors "github.com/kart-io/goagent/errors"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/llm"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

const testTask = "task-1"

// openSpace 在 dir 上打开任务工作区；同一 dir 再次打开相当于进程重启。
func openSpace(t *testing.T, dir string) taskspace.Space {
	t.Helper()
	store, err := durable.NewFileStore(dir)
	require.NoError(t, err)
	space, err := taskspace.New(store, taskspace.Config{})
	require.NoError(t, err)
	return space
}

func taskspaceAssembly(t *testing.T, space taskspace.Space, root, extra string, model llm.Client) *Assembly {
	t.Helper()
	asm, err := Build(context.Background(), mustGet(t, codingPreset(`, {id: ts, use: taskspace}`+extra)),
		Host{Root: root, ArtifactDir: t.TempDir(), CompactionModel: model, Taskspace: space})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	return asm
}

func runIn(t *testing.T, ctx context.Context, asm *Assembly, model *scriptModel, session, input string) (string, error) {
	t.Helper()
	agent, err := builder.Build(ctx, Configure(builder.Spec{Client: model, Identity: builder.IdentityConfig{SessionID: session}, Loop: builder.LoopConfig{MaxIterations: 8}}, asm))
	require.NoError(t, err)
	out, err := agent.AsRunnable().Invoke(ctx, input)
	if err != nil {
		return "", err
	}
	return fmt.Sprint(out.Result), nil
}

func todoArgs(items ...[2]string) map[string]any {
	todos := make([]any, len(items))
	for i, it := range items {
		todos[i] = map[string]any{"content": it[0], "status": it[1]}
	}
	return map[string]any{"todos": todos}
}

// T18：待办写入任务工作区，进程重启后仍在。
func TestTodoWriteSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := taskspace.WithTask(context.Background(), testTask)
	model := &scriptModel{turns: []scriptTurn{
		call("1", ToolTodoWrite, `{"todos":[{"content":"定位 bug","status":"completed"},{"content":"补测试","status":"in_progress"}]}`),
		say("好"),
	}}
	_, err := runIn(t, ctx, taskspaceAssembly(t, openSpace(t, dir), t.TempDir(), "", nil), model, "s", "修 bug")
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(model.request(1), func(m llm.Message) bool {
		return m.Role == "tool" && strings.Contains(m.Content, `"in_progress":1`)
	}), "todo_write succeeded")

	todos, err := Todos(ctx, openSpace(t, dir))
	require.NoError(t, err)
	require.Equal(t, []Todo{{"定位 bug", TodoCompleted}, {"补测试", TodoInProgress}}, todos)
}

func TestTodoWriteValidation(t *testing.T) {
	space := openSpace(t, t.TempDir())
	ctx := taskspace.WithTask(context.Background(), testTask)
	tool := newTodoWriteTool(space)
	_, err := tool.Invoke(ctx, &interfaces.ToolInput{Args: todoArgs([2]string{"a", TodoPending})})
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"two in progress", todoArgs([2]string{"a", TodoInProgress}, [2]string{"b", TodoInProgress}), "at most one todo can be in_progress"},
		{"unknown status", todoArgs([2]string{"a", "done"}), "todos[0].status must be pending, in_progress or completed"},
		{"blank content", todoArgs([2]string{" ", TodoPending}), "todos[0].content must be a non-empty string"},
		{"not an array", map[string]any{"todos": "a"}, "todos must be an array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tool.Invoke(ctx, &interfaces.ToolInput{Args: tc.args})
			require.ErrorContains(t, err, tc.want)
		})
	}
	todos, err := Todos(ctx, space)
	require.NoError(t, err)
	require.Equal(t, []Todo{{"a", TodoPending}}, todos, "invalid lists do not replace the current one")

	// 空清单是合法的整表替换。
	_, err = tool.Invoke(ctx, &interfaces.ToolInput{Args: todoArgs()})
	require.NoError(t, err)
	todos, err = Todos(ctx, space)
	require.NoError(t, err)
	require.Empty(t, todos)
}

// 子 Agent 的待办写在自己的前缀下，与父 Agent 的互不覆盖。
func TestTodoWriteUsesOwnPrefix(t *testing.T) {
	space := openSpace(t, t.TempDir())
	parent := taskspace.WithTask(context.Background(), testTask)
	prefix, err := taskspace.ChildPrefix("", "reviewer", "1")
	require.NoError(t, err)
	child, err := taskspace.WithView(parent, taskspace.View{Read: []string{""}, Write: []string{prefix}})
	require.NoError(t, err)

	tool := newTodoWriteTool(space)
	_, err = tool.Invoke(parent, &interfaces.ToolInput{Args: todoArgs([2]string{"父", TodoPending})})
	require.NoError(t, err)
	_, err = tool.Invoke(child, &interfaces.ToolInput{Args: todoArgs([2]string{"子", TodoInProgress})})
	require.NoError(t, err)

	e, err := space.Read(parent, taskspace.ClassPlan, prefix+todosKey)
	require.NoError(t, err)
	require.Equal(t, `[{"content":"子","status":"in_progress"}]`, e.Body)
	for _, tc := range []struct {
		ctx  context.Context
		want string
	}{{parent, "父"}, {child, "子"}} {
		todos, err := Todos(tc.ctx, space)
		require.NoError(t, err)
		require.Equal(t, []Todo{{tc.want, map[string]string{"父": TodoPending, "子": TodoInProgress}[tc.want]}}, todos)
	}

	// 视图同时带嵌套子 Agent 的前缀时，待办仍写在最短的自己的前缀下。
	nested, err := taskspace.ChildPrefix(prefix, "worker", "1")
	require.NoError(t, err)
	multi, err := taskspace.WithView(child, taskspace.View{Read: []string{""}, Write: []string{nested, prefix}})
	require.NoError(t, err)
	_, err = tool.Invoke(multi, &interfaces.ToolInput{Args: todoArgs([2]string{"子2", TodoCompleted})})
	require.NoError(t, err)
	e, err = space.Read(parent, taskspace.ClassPlan, prefix+todosKey)
	require.NoError(t, err)
	require.Equal(t, `[{"content":"子2","status":"completed"}]`, e.Body)
	_, err = space.Read(parent, taskspace.ClassPlan, nested+todosKey)
	require.True(t, agentErrors.IsKind(err, agentErrors.KindNotFound), "err=%v", err)
}

func TestTodoWriteRejectsWithoutWritableTask(t *testing.T) {
	space := openSpace(t, t.TempDir())
	readOnly, err := taskspace.WithView(taskspace.WithTask(context.Background(), testTask), taskspace.View{Read: []string{""}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"no task", context.Background(), "上下文未绑定任务"},
		{"read-only view", readOnly, "没有可写前缀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := newTodoWriteTool(space).Invoke(tc.ctx, &interfaces.ToolInput{Args: todoArgs([2]string{"a", TodoPending})})
			require.NoError(t, err)
			msg, ok := tools.RejectedResult(out)
			require.True(t, ok)
			require.Contains(t, msg, tc.want)
			require.NotContains(t, msg, "permission_denied", "the message carries no error kind prefix")
		})
	}
	_, err = Todos(readOnly, space)
	require.ErrorContains(t, err, "没有可写前缀")
}

// 中断的写入仍在账本中时 Reconcile 返回它的结果；没有日志或 CallID 时不认领，交给 Dispatcher 重跑。
func TestTodoWriteReconcile(t *testing.T) {
	space := openSpace(t, t.TempDir())
	journal, err := durable.NewFileStore(t.TempDir())
	require.NoError(t, err)
	ctx := durable.WithJournal(durable.WithExecutionKey(taskspace.WithTask(context.Background(), testTask), "run"), journal)
	tool := newTodoWriteTool(space).(tools.ReconcilableTool)
	input := &interfaces.ToolInput{Args: todoArgs([2]string{"a", TodoInProgress}), CallID: "c1", ExecutionKey: "run/c1"}
	_, found, err := tool.Reconcile(ctx, input)
	require.NoError(t, err)
	require.False(t, found, "nothing written yet")
	_, err = tool.Invoke(ctx, input)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		ctx   context.Context
		input *interfaces.ToolInput
		found bool
	}{
		{"written", ctx, input, true},
		{"other key", ctx, &interfaces.ToolInput{Args: input.Args, CallID: "c2", ExecutionKey: "run/c2"}, false},
		{"no journal", taskspace.WithTask(context.Background(), testTask), input, false},
		{"no call id", ctx, &interfaces.ToolInput{Args: input.Args, ExecutionKey: "run/c1"}, false},
		{"invalid args", ctx, &interfaces.ToolInput{Args: map[string]any{}, CallID: "c1", ExecutionKey: "run/c1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, found, err := tool.Reconcile(tc.ctx, tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.found, found)
			if found {
				require.Equal(t, map[string]any{"total": 1, "completed": 0, "in_progress": 1}, out.Result)
			}
		})
	}
	// 同一执行键重放写入不产生新版本。
	_, err = tool.Invoke(ctx, input)
	require.NoError(t, err)
	e, err := space.Read(ctx, taskspace.ClassPlan, todosKey)
	require.NoError(t, err)
	require.Equal(t, int64(1), e.Version)
}

func TestTaskspaceComponent(t *testing.T) {
	_, err := Build(context.Background(), mustGet(t, codingPreset(`, {id: ts, use: taskspace}`)), Host{Root: t.TempDir(), ArtifactDir: t.TempDir()})
	require.ErrorContains(t, err, "taskspace 组件需要 Host.Taskspace")

	asm := taskspaceAssembly(t, openSpace(t, t.TempDir()), t.TempDir(), "", nil)
	require.Subset(t, toolNames(asm), []string{"workspace_list", "workspace_read", "workspace_write", ToolTodoWrite})

	without, err := Build(context.Background(), mustGet(t, codingPreset("")), Host{Root: t.TempDir(), ArtifactDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, without.Close()) })
	for _, name := range []string{"workspace_write", ToolTodoWrite} {
		require.NotContains(t, toolNames(without), name, "no taskspace component, no taskspace tools")
	}
}

// failingSpace 的 List 失败，模拟存储出错。
type failingSpace struct{ taskspace.Space }

func (failingSpace) List(context.Context, taskspace.Class, string) ([]taskspace.Summary, error) {
	return nil, errors.New("disk gone")
}

// approvedFailingSpace 只在读获批计划时失败，待办与索引照常可读。
type approvedFailingSpace struct{ taskspace.Space }

func (s approvedFailingSpace) Read(ctx context.Context, c taskspace.Class, key string) (taskspace.Entry, error) {
	if strings.HasSuffix(key, taskspace.KeyApproved) {
		return taskspace.Entry{}, errors.New("disk gone")
	}
	return s.Space.Read(ctx, c, key)
}

func TestAnnotateTaskspace(t *testing.T) {
	space := openSpace(t, t.TempDir())
	ctx := taskspace.WithTask(context.Background(), testTask)
	write := func(ctx context.Context, p taskspace.Put) {
		t.Helper()
		_, err := space.Write(ctx, p)
		require.NoError(t, err)
	}
	_, err := newTodoWriteTool(space).Invoke(ctx, &interfaces.ToolInput{Args: todoArgs([2]string{"定位 bug", TodoCompleted}, [2]string{"补测试", TodoPending})})
	require.NoError(t, err)
	write(ctx, taskspace.Put{Class: taskspace.ClassPlan, Key: taskspace.KeyApproved, Body: strings.Repeat("计", 400), System: true})
	write(ctx, taskspace.Put{Class: taskspace.ClassNote, Key: "findings", Body: "正文不进附注"})

	stalled := compactable(llm.UserMessage(contextpolicy.SummaryPrefix+"旧"), planCall("1", "read_file", `{}`))
	thrash := fmt.Sprintf(thrashNote, 2)
	index := "工作区条目（正文用 workspace_read 读取）：\n- plan/todos v1\n- plan/approved v1\n- note/findings v1"
	own := "当前待办：\n- [completed] 定位 bug\n- [pending] 补测试\n\n获批计划（plan/approved v1）：\n" + strings.Repeat("计", 333) + truncatedMark
	readOnly, err := taskspace.WithView(ctx, taskspace.View{Read: []string{""}})
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		ctx   context.Context
		span  []llm.Message
		space taskspace.Space
		want  string
	}{
		{"no component", ctx, nil, nil, ""},
		{"no component stalled", ctx, stalled, nil, thrash},
		{"no task", context.Background(), stalled, space, thrash},
		{"workspace", ctx, nil, space, own + "\n\n" + index},
		{"stalled workspace", ctx, stalled, space, thrash + thrashNoteTaskspace + "\n\n" + own + "\n\n" + index},
		{"read-only view lists only", readOnly, nil, space, index},
		{"store error omits workspace", ctx, stalled, failingSpace{space}, thrash + thrashNoteTaskspace},
		{"approved read error omits workspace", ctx, stalled, approvedFailingSpace{space}, thrash + thrashNoteTaskspace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, annotate(tc.ctx, tc.span, tc.space))
		})
	}
}

// 模型用 workspace_write 把 plan/todos 写成非 JSON 后，附注只省略待办，索引照常列出。
func TestAnnotateBrokenTodos(t *testing.T) {
	space := openSpace(t, t.TempDir())
	ctx := taskspace.WithTask(context.Background(), testTask)
	_, err := space.Write(ctx, taskspace.Put{Class: taskspace.ClassPlan, Key: todosKey, Body: "先定位 bug，再补测试"})
	require.NoError(t, err)

	_, err = Todos(ctx, space)
	require.True(t, agentErrors.IsKind(err, agentErrors.KindInvalidInput), "err=%v", err)
	require.Equal(t, todosBrokenNote+"\n\n工作区条目（正文用 workspace_read 读取）：\n- plan/todos v1", annotate(ctx, nil, space))
}

// 条目索引只列最近的 indexNoteEntries 条，注明省略的条数；空工作区不加附注。
func TestAnnotateIndexLimit(t *testing.T) {
	space := openSpace(t, t.TempDir())
	ctx := taskspace.WithTask(context.Background(), testTask)
	require.Empty(t, annotate(ctx, nil, space))
	for i := range indexNoteEntries + 5 {
		_, err := space.Write(ctx, taskspace.Put{Class: taskspace.ClassNote, Key: fmt.Sprintf("n%02d", i), Body: "x"})
		require.NoError(t, err)
	}
	got := annotate(ctx, nil, space)
	require.NotContains(t, got, "note/n04 ")
	require.NotContains(t, got, "note/n04\n")
	require.Contains(t, got, "\n- note/n05 v1\n")
	require.True(t, strings.HasSuffix(got, "- note/n34 v1\n另有 5 条较早的条目未列出。"), got)
	require.Equal(t, indexNoteEntries, strings.Count(got, "\n- note/"))
}

// T16：重启后首次压缩的附注带着当前前缀的待办与条目索引。
func TestCompactionAnnotatesTaskspaceAfterRestart(t *testing.T) {
	dir := t.TempDir()
	root := bigRoot(t)
	ctx := taskspace.WithTask(context.Background(), testTask)
	first := &scriptModel{turns: []scriptTurn{
		call("t", ToolTodoWrite, `{"todos":[{"content":"读 big.txt","status":"in_progress"},{"content":"总结","status":"pending"}]}`),
		call("n", "workspace_write", `{"class":"note","key":"findings","body":"big.txt 很大"}`),
		say("记下了"),
	}}
	_, err := runIn(t, ctx, taskspaceAssembly(t, openSpace(t, dir), root, "", nil), first, "s1", "看看 big.txt")
	require.NoError(t, err)

	model := &scriptModel{turns: []scriptTurn{
		call("1", "read_file", `{"path":"big.txt"}`),
		call("2", "read_file", `{"path":"big.txt"}`),
		say("好"),
	}, summary: "读了 big.txt"}
	asm := taskspaceAssembly(t, openSpace(t, dir), root, `, {id: compact, use: compaction, config: {maxTokens: 300, keepTokens: 100}}`, model)
	_, err = runIn(t, ctx, asm, model, "s2", "继续")
	require.NoError(t, err)
	summary, ok := summaryIn(model.request(2))
	require.True(t, ok)
	require.True(t, strings.HasSuffix(summary.Content, "\n\n[附注]\n当前待办：\n- [in_progress] 读 big.txt\n- [pending] 总结\n\n"+
		"工作区条目（正文用 workspace_read 读取）：\n- plan/todos v1\n- note/findings v1"), summary.Content)
	require.NotContains(t, summary.Content, "big.txt 很大")
}

func planAssembly(t *testing.T, space taskspace.Space, approver tools.Approver) *Assembly {
	t.Helper()
	asm, err := Build(context.Background(), mustGet(t, codingPreset(`, {id: ts, use: taskspace}, {id: plan, use: plan-mode}`)),
		Host{Root: t.TempDir(), ArtifactDir: t.TempDir(), Approver: approver, Taskspace: space})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	return asm
}

// T17：获批计划写入 plan/approved，模型不能写；换会话、重启后再次获批得到新版本。
func TestExitPlanWritesApproved(t *testing.T) {
	dir := t.TempDir()
	ctx := taskspace.WithTask(context.Background(), testTask)
	model := &scriptModel{turns: []scriptTurn{
		call("1", constants.ToolWorkspaceList, `{}`),
		call("2", ToolExitPlanMode, `{"plan":"计划一"}`),
		call("3", constants.ToolWorkspaceWrite, `{"class":"plan","key":"approved","body":"伪造"}`),
		say("好"),
	}}
	_, err := runIn(t, ctx, planAssembly(t, openSpace(t, dir), &approvals{outcome: tools.ApprovalAllowedOnce}), model, "s1", "做")
	require.NoError(t, err)
	listed := model.request(1)
	require.Contains(t, listed[len(listed)-2].Content, `"entries"`, "workspace tools are allowed in plan mode")
	written := model.request(3)
	require.Contains(t, written[len(written)-2].Content, "只能由宿主写入", "the model cannot write the approved plan")

	space := openSpace(t, dir)
	e, err := space.Read(ctx, taskspace.ClassPlan, taskspace.KeyApproved)
	require.NoError(t, err)
	require.Equal(t, "计划一", e.Body)
	require.Equal(t, int64(1), e.Version)

	model = &scriptModel{turns: []scriptTurn{call("1", ToolExitPlanMode, `{"plan":"计划二"}`), say("好")}}
	_, err = runIn(t, ctx, planAssembly(t, space, &approvals{outcome: tools.ApprovalAllowedOnce}), model, "s2", "再做")
	require.NoError(t, err)
	e, err = openSpace(t, dir).Read(ctx, taskspace.ClassPlan, taskspace.KeyApproved)
	require.NoError(t, err)
	require.Equal(t, "计划二", e.Body)
	require.Equal(t, int64(2), e.Version)
}

func TestExitPlanRejections(t *testing.T) {
	bound := taskspace.WithTask(context.Background(), testTask)
	readOnly, err := taskspace.WithView(bound, taskspace.View{Read: []string{""}})
	require.NoError(t, err)
	big := strings.Repeat("a", 64<<10+1)
	deep, err := taskspace.WithView(bound, taskspace.View{Read: []string{""}, Write: []string{strings.Repeat("d", 250) + "/"}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		plan     string
		outcome  tools.ApprovalOutcome
		rejected string
		written  bool
		asked    int
	}{
		{"too large", bound, big, tools.ApprovalAllowedOnce, "plan mode is active", false, 0},
		{"too large without task", context.Background(), big, tools.ApprovalAllowedOnce, "", false, 1},
		{"not approved", bound, "p", tools.ApprovalRejected, "plan mode is active", false, 1},
		{"no task", context.Background(), "p", tools.ApprovalAllowedOnce, "", false, 1},
		{"read-only view", readOnly, "p", tools.ApprovalAllowedOnce, "", false, 1},
		{"approved", bound, "p", tools.ApprovalAllowedOnce, "", true, 1},
		{"exactly at limit", bound, big[1:], tools.ApprovalAllowedOnce, "", true, 1},
		{"key too long", deep, "p", tools.ApprovalAllowedOnce, "plan mode is active", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			space := openSpace(t, t.TempDir())
			model := &scriptModel{turns: []scriptTurn{
				call("1", ToolExitPlanMode, fmt.Sprintf(`{"plan":%q}`, tc.plan)),
				call("2", "write_file", `{"path":"a.txt","content":"x"}`),
				say("好"),
			}}
			approver := &approvals{outcome: tc.outcome}
			_, err := runIn(t, tc.ctx, planAssembly(t, space, approver), model, "s", "做")
			require.NoError(t, err)
			require.Len(t, approver.reasons, tc.asked, "approval requests")
			last := model.request(2)
			if tc.rejected == "" {
				require.NotContains(t, last[len(last)-2].Content, "plan mode is active", "plan mode was exited")
			} else {
				require.Contains(t, last[len(last)-2].Content, tc.rejected, "still in plan mode")
			}
			_, err = space.Read(taskspace.WithTask(context.Background(), testTask), taskspace.ClassPlan, taskspace.KeyApproved)
			require.Equal(t, tc.written, err == nil, "approved plan written: %v", err)
		})
	}
}

// T17：exit 中断后按写入键核对，已写入时直接退出、不重写。
func TestExitPlanReconcile(t *testing.T) {
	space := openSpace(t, t.TempDir())
	journal, err := durable.NewFileStore(t.TempDir())
	require.NoError(t, err)
	ctx := durable.WithJournal(durable.WithExecutionKey(tools.WithSessionID(taskspace.WithTask(context.Background(), testTask), "s"), "run"), journal)
	p := &planMode{initial: true, active: map[string]bool{}}
	a := &Assembler{taskspace: space}
	tool := p.exitTool(a).(tools.ReconcilableTool)
	input := &interfaces.ToolInput{Args: map[string]any{"plan": "计划"}, CallID: "c1", ExecutionKey: "run/c1"}
	_, found, err := tool.Reconcile(ctx, input)
	require.NoError(t, err)
	require.False(t, found, "nothing written yet")
	_, err = tool.Invoke(ctx, input)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		ctx   context.Context
		input *interfaces.ToolInput
		found bool
	}{
		{"written", ctx, input, true},
		{"other key", ctx, &interfaces.ToolInput{Args: input.Args, CallID: "c2", ExecutionKey: "run/c2"}, false},
		{"no journal", tools.WithSessionID(taskspace.WithTask(context.Background(), testTask), "s"), input, false},
		{"no call id", ctx, &interfaces.ToolInput{Args: input.Args, ExecutionKey: "run/c1"}, false},
		{"no task", durable.WithJournal(durable.WithExecutionKey(tools.WithSessionID(context.Background(), "s"), "run"), journal), input, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.set("s", true)
			out, found, err := tool.Reconcile(tc.ctx, tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.found, found)
			if found {
				require.Equal(t, planResult{PlanMode: planExited, Message: "计划已获批准，已退出计划模式，可以开始执行"}, out.Result)
				require.False(t, p.isActive("s"), "reconciling leaves plan mode")
			} else {
				require.Nil(t, out)
				require.True(t, p.isActive("s"), "unreconciled call stays in plan mode")
			}
		})
	}
	_, err = tool.Invoke(ctx, input)
	require.NoError(t, err)
	e, err := space.Read(ctx, taskspace.ClassPlan, taskspace.KeyApproved)
	require.NoError(t, err)
	require.Equal(t, int64(1), e.Version, "replaying the same execution key does not write again")
}

// 绕过 Dispatcher 预检直接调用时，写入被拒仍交还模型，不退出计划模式。
func TestExitPlanWriteRejected(t *testing.T) {
	p := &planMode{initial: true, active: map[string]bool{}}
	tool := p.exitTool(&Assembler{taskspace: openSpace(t, t.TempDir())})
	ctx := tools.WithSessionID(taskspace.WithTask(context.Background(), testTask), "s")
	p.set("s", true)
	out, err := tool.Invoke(ctx, &interfaces.ToolInput{Args: map[string]any{"plan": strings.Repeat("a", 64<<10+1)}})
	require.NoError(t, err)
	require.False(t, out.Success)
	require.True(t, p.isActive("s"))
}
