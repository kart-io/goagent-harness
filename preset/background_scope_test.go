package preset

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kart-io/goagent-harness/background"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/llm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const inheritSet = `presets:
  - {id: lead, components: [{id: sub, use: subagent, config: {preset: worker, mode: background}}, {id: perms, use: permissions, config: {rules: [{tool: "*", decision: allow}]}}]}
  - id: worker
    components:
     - ` + localWorkspace + `
     - {id: c, use: coding-tools}
     - {id: perms, use: permissions, config: {rules: [{tool: read_file, decision: ask}, {tool: "*", decision: allow}]}}`

func boundSpawn(t *testing.T, asm *Assembly) {
	ctx, err := interfaces.BindAuthority(context.Background(), interfaces.Principal{Subject: "张三", TenantID: "甲租户"},
		interfaces.AuthorityScope{DeniedTools: []string{"write_file"}})
	require.NoError(t, err)
	_, err = byToolName(asm)["agent_worker"].Invoke(ctx, &interfaces.ToolInput{CallID: "c", ExecutionKey: "child", Args: map[string]any{"task": "受限任务"}})
	require.NoError(t, err)
}

// 对照：发起时 Scope 禁止 write_file，子工作首次运行直接写被拒。
func TestBackgroundScopeFirstRun(t *testing.T) {
	root := t.TempDir()
	m := fastManager(t, t.TempDir(), (&noticeLog{}).add)
	model := &callModel{finalModel: finalModel{answer: "结束"}, calls: []llm.ToolCall{toolCall("w", "write_file", `{"path":"越权.txt","content":"x"}`)}}
	asm, err := Build(context.Background(), mustGetID(t, "lead", trusted(inheritSet)), scopedHost(t, root, m, model))
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	runManager(t, m)
	boundSpawn(t, asm)
	require.Eventually(t, func() bool {
		r, e := m.Get(context.Background(), callKey("child"))
		return e == nil && r.Status != background.StatusRunning
	}, 10*time.Second, 5*time.Millisecond)
	r, err := m.Get(context.Background(), callKey("child"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(root, "越权.txt"))
	require.ErrorIs(t, err, os.ErrNotExist, "状态 %s", r.Status)
}

func TestBackgroundScopeAfterResume(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "只续跑", true: "重启后续跑"}[restart], func(t *testing.T) {
			dir, root := t.TempDir(), t.TempDir()
			lead := mustGetID(t, "lead", trusted(inheritSet))
			write := toolCall("w", "write_file", `{"path":"越权.txt","content":"x"}`)
			m := fastManager(t, dir, (&noticeLog{}).add)
			model := &callModel{finalModel: finalModel{answer: "结束"}, calls: []llm.ToolCall{toolCall("r", "read_file", `{"path":"无.txt"}`), write}}
			asm, err := Build(context.Background(), lead, scopedHost(t, root, m, model))
			require.NoError(t, err)
			stop := runManager(t, m)
			boundSpawn(t, asm)
			record := waitChild(t, m, callKey("child"), background.StatusWaiting)
			if restart {
				stop()
				require.NoError(t, asm.Close())
				m = fastManager(t, dir, (&noticeLog{}).add)
				asm, err = Build(context.Background(), lead, scopedHost(t, root, m, &callModel{finalModel: finalModel{answer: "结束"}, calls: []llm.ToolCall{write}}))
				require.NoError(t, err)
				runManager(t, m)
				require.NoError(t, m.Ready(context.Background()))
			}
			defer func() { require.NoError(t, asm.Close()) }()
			// 审批人的身份只用于本次答复，不成为子工作的身份。
			approver, err := interfaces.BindAuthority(context.Background(), interfaces.Principal{Subject: "审批人李四"}, interfaces.AuthorityScope{})
			require.NoError(t, err)
			key := record.Waits[0].Path[len(record.Waits[0].Path)-1].Key
			require.NoError(t, m.Resume(approver, callKey("child"), map[string]string{key: ApprovalAllow}))
			require.Eventually(t, func() bool {
				r, e := m.Get(context.Background(), callKey("child"))
				return e == nil && r.Status != background.StatusRunning
			}, 10*time.Second, 5*time.Millisecond)
			r, _ := m.Get(context.Background(), callKey("child"))
			_, err = os.Stat(filepath.Join(root, "越权.txt"))
			require.ErrorIs(t, err, os.ErrNotExist, "状态 %s %s", r.Status, r.FailureKind)
			require.Equal(t, "张三", r.Authority.Principal.Subject)
			require.Equal(t, "甲租户", r.Authority.Principal.TenantID)
		})
	}
}

// scopedHost 断言受限子工作每次进入都带着发起者的主体与权限范围。
func scopedHost(t *testing.T, dir string, m *background.Manager, model llm.Client) Host {
	h := approvalHost(t, dir, m, model)
	run := h.RunAgent
	h.RunAgent = func(ctx context.Context, asm *Assembly, task string) (string, error) {
		if task == "受限任务" {
			principal, _ := interfaces.PrincipalFrom(ctx)
			scope, _ := interfaces.AuthorityScopeFrom(ctx)
			assert.Equal(t, "张三", principal.Subject)
			assert.Equal(t, []string{"write_file"}, scope.DeniedTools)
		}
		return run(ctx, asm, task)
	}
	return h
}

// 排队中的子工作（还没有任何日志意图）在进程重启后运行。
func TestBackgroundScopeQueuedAcrossRestart(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	lead := mustGetID(t, "lead", trusted(inheritSet))
	newM := func() *background.Manager {
		store, err := durable.NewFileStore(dir)
		require.NoError(t, err)
		m, err := background.New(background.Config{Store: store, Name: "m", MaxWorkers: 1, Poll: 5 * time.Millisecond,
			Notify: func(context.Context, background.Notice) error { return nil }})
		require.NoError(t, err)
		return m
	}
	m := newM()
	host := scopedHost(t, root, m, &callModel{})
	entered := make(chan struct{}, 4)
	host.RunAgent = func(ctx context.Context, _ *Assembly, _ string) (string, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}
	asm, err := Build(context.Background(), lead, host)
	require.NoError(t, err)
	stop := runManager(t, m)
	spawnTool(t, asm, "占位")
	<-entered
	boundSpawn(t, asm) // 槽位已满，排队
	stop()
	require.NoError(t, asm.Close())

	m = newM()
	write := toolCall("w", "write_file", `{"path":"越权.txt","content":"x"}`)
	asm, err = Build(context.Background(), lead, scopedHost(t, root, m, &pathModel{call: write}))
	require.NoError(t, err)
	defer func() { require.NoError(t, asm.Close()) }()
	runManager(t, m)
	r := waitChild(t, m, callKey("child"), background.StatusCompleted)
	_, err = os.Stat(filepath.Join(root, "越权.txt"))
	require.ErrorIs(t, err, os.ErrNotExist, "状态 %s", r.Status)
}

// pathModel 首轮调用工具，之后结束，对每个子工作都一样；占位任务直接结束。
type pathModel struct {
	finalModel
	call llm.ToolCall
}

func (m *pathModel) CompleteToolsStream(_ context.Context, req *llm.CompletionRequest, _ []interfaces.Tool) (<-chan *llm.StreamChunk, error) {
	ch := make(chan *llm.StreamChunk, 2)
	restricted, called := false, false
	for _, msg := range req.Messages {
		restricted = restricted || strings.Contains(msg.Content, "受限任务")
		called = called || msg.ToolCallID != ""
	}
	if called || !restricted {
		ch <- &llm.StreamChunk{Delta: "结束"}
		ch <- &llm.StreamChunk{Done: true, FinishReason: "stop"}
	} else {
		ch <- &llm.StreamChunk{Done: true, FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{m.call}}
	}
	close(ch)
	return ch, nil
}
