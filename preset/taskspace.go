package preset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kart-io/goagent/constants"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/core/taskspace"
	agentErrors "github.com/kart-io/goagent/errors"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/tools"
	"github.com/kart-io/goagent/tools/policy"
	workspacetools "github.com/kart-io/goagent/tools/taskspace"
)

// ComponentTaskspace 是任务级工作区组件名。
const ComponentTaskspace = "taskspace"

// ToolTodoWrite 是维护待办清单的工具名，taskspace 组件提供。
const ToolTodoWrite = "todo_write"

// Todo 状态。
const (
	TodoPending    = "pending"
	TodoInProgress = "in_progress"
	TodoCompleted  = "completed"
)

// todosKey 是待办清单在当前写前缀下的 plan 键。
const todosKey = "todos"

// Todo 是模型用 todo_write 维护的一项任务。
type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// TaskspaceConfig 是 taskspace 组件的配置。组件把 Host.Taskspace 交给模型：workspace_list、workspace_read、
// workspace_write 读写条目，todo_write 把待办清单整表写到当前写前缀下 plan 类的 todos 键，进程重启后仍在。
// 工作区任务由宿主在运行的 ctx 上用 taskspace.WithTask 绑定，ctx 没有任务时这些工具一律拒绝。
type TaskspaceConfig struct{}

func init() {
	Register(Spec[TaskspaceConfig]{
		Name: ComponentTaskspace, Version: "1", Singleton: true,
		Build: func(_ context.Context, a *Assembler, _ *TaskspaceConfig) error {
			if a.host.Taskspace == nil {
				return errors.New("taskspace 组件需要 Host.Taskspace")
			}
			a.taskspace = a.host.Taskspace
			a.addOwnTools(append(workspacetools.Tools(a.taskspace), newTodoWriteTool(a.taskspace))...)
			// 这些工具只写任务工作区，没有外部副作用。
			rules := make([]policy.Rule, 0, 4)
			for _, name := range []string{constants.ToolWorkspaceList, constants.ToolWorkspaceRead, constants.ToolWorkspaceWrite, ToolTodoWrite} {
				rules = append(rules, policy.Rule{Tool: name, Decision: policy.Allow})
			}
			a.AddRules(rules, nil, false)
			return nil
		},
	})
}

// Todos 读取 ctx 当前写前缀下的待办清单，宿主可据此展示进度；没有写过时返回空。
// 清单被 workspace_write 写成非 JSON 时返回 KindInvalidInput。
func Todos(ctx context.Context, space taskspace.Space) ([]Todo, error) {
	prefix, ok := ownPrefix(ctx)
	if !ok {
		return nil, agentErrors.New(agentErrors.KindPermissionDenied, "当前工作区视图没有可写前缀")
	}
	e, err := space.Read(ctx, taskspace.ClassPlan, prefix+todosKey)
	if agentErrors.IsKind(err, agentErrors.KindNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var todos []Todo
	if err := json.Unmarshal([]byte(e.Body), &todos); err != nil {
		return nil, agentErrors.Wrapf(err, agentErrors.KindInvalidInput, "待办清单 %s 无法解析", e.Key)
	}
	return todos, nil
}

// ownPrefix 返回 ctx 视图中最短的写前缀，即本 Agent 自己的前缀：子 Agent 视图中更长的写前缀都在它之下。
func ownPrefix(ctx context.Context) (string, bool) {
	w := taskspace.ViewFrom(ctx).Write
	if len(w) == 0 {
		return "", false
	}
	own := w[0]
	for _, p := range w[1:] {
		if len(p) < len(own) {
			own = p
		}
	}
	return own, true
}

type todoWriteTool struct {
	*tools.BaseTool
	space taskspace.Space
}

func newTodoWriteTool(space taskspace.Space) interfaces.Tool {
	t := &todoWriteTool{space: space}
	t.BaseTool = tools.NewBaseTool(ToolTodoWrite,
		"维护本次任务的待办清单，每次传入完整清单替换旧清单。多步骤任务开始前先列出步骤，开始某步时标记为 in_progress（同一时间至多一项），完成后立即标记 completed。简单的单步任务不需要使用。",
		`{
			"type": "object",
			"properties": {
				"todos": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"content": {"type": "string", "description": "任务内容"},
							"status": {"type": "string", "enum": ["pending", "in_progress", "completed"]}
						},
						"required": ["content", "status"]
					}
				}
			},
			"required": ["todos"]
		}`, t.invoke)
	return t
}

func (t *todoWriteTool) invoke(ctx context.Context, input *interfaces.ToolInput) (*interfaces.ToolOutput, error) {
	todos, err := parseTodos(input.Args)
	if err != nil {
		return tools.NewToolErrorResponse(ToolTodoWrite).WithOperation("write").ValidationError(err.Error(), "field", "todos")
	}
	prefix, ok := ownPrefix(ctx)
	if !ok {
		return tools.Rejected("当前工作区视图没有可写前缀，不能写待办清单", nil), nil
	}
	body, err := json.Marshal(todos)
	if err != nil {
		return nil, err
	}
	_, err = t.space.Write(ctx, taskspace.Put{Class: taskspace.ClassPlan, Key: prefix + todosKey, Body: string(body), WriteKey: todoWriteKey(ctx, input)})
	if rejectable(err) {
		return tools.Rejected(rejectMessage(err), nil), nil
	}
	if err != nil {
		return nil, err
	}
	return todoOutput(todos), nil
}

// Reconcile 实现 tools.ReconcilableTool：中断的写入仍在条目账本中时返回它的结果，否则交给 Dispatcher 重跑。
func (t *todoWriteTool) Reconcile(ctx context.Context, input *interfaces.ToolInput) (*interfaces.ToolOutput, bool, error) {
	key := todoWriteKey(ctx, input)
	todos, err := parseTodos(input.Args)
	prefix, ok := ownPrefix(ctx)
	if key == "" || err != nil || !ok {
		// 这些情况下首次调用没有写入，重跑得到同样的结果。
		return nil, false, nil
	}
	_, found, err := t.space.Recall(ctx, taskspace.ClassPlan, prefix+todosKey, key)
	if agentErrors.IsKind(err, agentErrors.KindPermissionDenied) {
		return nil, false, nil
	}
	if err != nil || !found {
		return nil, false, err
	}
	return todoOutput(todos), true, nil
}

// rejectable 判断工作区写入错误能否作为拒绝结果交还模型。
func rejectable(err error) bool {
	switch agentErrors.KindOf(err) {
	case agentErrors.KindInvalidInput, agentErrors.KindPermissionDenied, agentErrors.KindRejected:
		return true
	}
	return false
}

// rejectMessage 只取错误说明，不带错误种类前缀，与 workspace_* 工具一致。
func rejectMessage(err error) string {
	var e *agentErrors.Error
	if errors.As(err, &e) && e.Message != "" {
		return e.Message
	}
	return err.Error()
}

// todoWriteKey 与 workspace_write 相同：只在可重放条件下取调用级执行键，ctx 中的执行键是运行键。
func todoWriteKey(ctx context.Context, input *interfaces.ToolInput) string {
	if !durable.HasJournal(ctx) || input.CallID == "" {
		return ""
	}
	return input.ExecutionKey
}

func parseTodos(args map[string]any) ([]Todo, error) {
	raw, ok := args["todos"].([]any)
	if !ok {
		return nil, errors.New("todos must be an array")
	}
	todos := make([]Todo, len(raw))
	inProgress := 0
	for i, item := range raw {
		m, _ := item.(map[string]any)
		content, _ := m["content"].(string)
		content = strings.TrimSpace(content)
		status, _ := m["status"].(string)
		if content == "" {
			return nil, fmt.Errorf("todos[%d].content must be a non-empty string", i)
		}
		switch status {
		case TodoInProgress:
			inProgress++
		case TodoCompleted, TodoPending:
		default:
			return nil, fmt.Errorf("todos[%d].status must be pending, in_progress or completed", i)
		}
		todos[i] = Todo{Content: content, Status: status}
	}
	if inProgress > 1 {
		return nil, errors.New("at most one todo can be in_progress")
	}
	return todos, nil
}

func todoOutput(todos []Todo) *interfaces.ToolOutput {
	counts := map[string]int{}
	for _, t := range todos {
		counts[t.Status]++
	}
	return &interfaces.ToolOutput{Success: true, Result: map[string]any{
		"total": len(todos), "completed": counts[TodoCompleted], "in_progress": counts[TodoInProgress],
	}}
}
