package planning

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kart-io/goagent/codec/json"
	"github.com/kart-io/goagent/core/durable"
	"github.com/kart-io/goagent/workflow"
)

// planFlow 记录规划器收到的输入，并在每次答复后恢复同一个运行。
type planFlow struct {
	t     *testing.T
	c     Config
	d     Dependencies
	store durable.Store
	mu    sync.Mutex
	plans []PlanningInput
}

func newPlanFlow(t *testing.T) (*planFlow, State) {
	s, c, d := graphFixture(t)
	c.ConfirmPlan = true
	f := &planFlow{t: t, c: c, d: d}
	inner := d.Planner
	f.d.Planner = graphPlanner(func(ctx context.Context, in PlanningInput) (PlanDraft, error) {
		f.mu.Lock()
		f.plans = append(f.plans, in)
		f.mu.Unlock()
		return inner.Plan(ctx, in)
	})
	store, e := durable.NewFileStore(t.TempDir())
	require.NoError(t, e)
	f.store = store
	return f, s
}

func (f *planFlow) run(s State) *workflow.GraphSnapshot[State] {
	snap, e := compileFixture(f.t, f.c, f.d, f.store).Run(f.t.Context(), "root", s, "")
	require.ErrorIs(f.t, e, durable.ErrApprovalRequired)
	require.Len(f.t, snap.Interrupts, 1)
	return snap
}

func (f *planFlow) answer(snap *workflow.GraphSnapshot[State], v any) (*workflow.GraphSnapshot[State], error) {
	raw, e := json.Marshal(v)
	require.NoError(f.t, e)
	return compileFixture(f.t, f.c, f.d, f.store).Resume(f.t.Context(), "root", workflow.ResumeRequest{Key: snap.Interrupts[0].Key, Input: raw})
}

func planDigestOf(t *testing.T, snap *workflow.GraphSnapshot[State]) string {
	var info struct {
		Digest   string `json:"plan_digest"`
		Revision int    `json:"plan_revision"`
	}
	require.NoError(t, json.Unmarshal(snap.Interrupts[0].Info, &info))
	require.NotEmpty(t, info.Digest)
	return info.Digest
}

func TestConfirmPlanBlocksExecutionUntilApproved(t *testing.T) {
	f, s := newPlanFlow(t)
	snap := f.run(s)
	require.Empty(t, snap.State.Attempts, "确认前不能分配任何任务")
	require.Zero(t, snap.State.Waves)
	require.Equal(t, 1, snap.State.Plan.Revision)
	digest := planDigestOf(t, snap)

	done, e := f.answer(snap, map[string]any{"plan_digest": digest, "approved": true})
	require.NoError(t, e)
	require.Equal(t, "succeeded", done.State.Outcome.Status, done.State.Outcome.Reason)
	require.Equal(t, &PlanApproval{GoalDigest: done.State.GoalDigest, Revision: 1, PlanDigest: digest}, done.State.PlanApproval)
	require.Len(t, f.plans, 1)
}

func TestConfirmPlanRejectsMalformedAnswers(t *testing.T) {
	f, s := newPlanFlow(t)
	snap := f.run(s)
	digest := planDigestOf(t, snap)
	for name, answer := range map[string]map[string]any{
		"摘要不符":      {"plan_digest": "其它", "approved": true},
		"没有任何决定":    {"plan_digest": digest},
		"拒绝缺意见":     {"plan_digest": digest, "approved": false},
		"批准带意见":     {"plan_digest": digest, "approved": true, "reason": "好"},
		"修订稿同时批准":   {"plan_digest": digest, "approved": true, "revision": PlanDraft{}},
		"修订稿同时附带意见": {"plan_digest": digest, "reason": "x", "revision": PlanDraft{}},
	} {
		t.Run(name, func(t *testing.T) {
			_, e := f.answer(snap, answer)
			var rejected *workflow.ResumeRejectedError
			require.ErrorAs(t, e, &rejected)
		})
	}
	// 被拒绝的回答不改变等待，仍能用正确回答继续。
	done, e := f.answer(snap, map[string]any{"plan_digest": digest, "approved": true})
	require.NoError(t, e)
	require.Equal(t, "succeeded", done.State.Outcome.Status)
}

func TestConfirmPlanRejectionFeedsPlannerAndRequiresReconfirmation(t *testing.T) {
	f, s := newPlanFlow(t)
	snap := f.run(s)
	first := planDigestOf(t, snap)

	snap, e := f.answer(snap, map[string]any{"plan_digest": first, "approved": false, "reason": "先拆出调研任务"})
	require.ErrorIs(t, e, durable.ErrApprovalRequired)
	require.Len(t, f.plans, 2)
	require.Equal(t, "先拆出调研任务", f.plans[1].RejectionReason)
	require.Equal(t, 2, snap.State.Plan.Revision, "拒绝后的新计划是新修订")
	require.Empty(t, snap.State.Attempts)
	require.Nil(t, snap.State.PlanApproval)
	require.Equal(t, 1, snap.State.Replans)

	done, e := f.answer(snap, map[string]any{"plan_digest": planDigestOf(t, snap), "approved": true})
	require.NoError(t, e)
	require.Equal(t, "succeeded", done.State.Outcome.Status)
	require.Equal(t, 2, done.State.PlanApproval.Revision)
}

func TestConfirmPlanAcceptsHostRevision(t *testing.T) {
	f, s := newPlanFlow(t)
	snap := f.run(s)
	revised := PlanDraft{Tasks: cloneSlice(snap.State.Plan.Tasks, TaskSpec.clone), Groups: snap.State.Plan.Groups}
	revised.Tasks[0].Instruction = "由宿主改写的指令"

	snap, e := f.answer(snap, map[string]any{"plan_digest": planDigestOf(t, snap), "revision": revised})
	require.ErrorIs(t, e, durable.ErrApprovalRequired)
	require.Len(t, f.plans, 1, "宿主修订稿不经过规划器")
	require.Equal(t, 2, snap.State.Plan.Revision)
	require.Equal(t, "由宿主改写的指令", snap.State.Plan.Tasks[0].Instruction)
	require.Zero(t, snap.State.Replans, "宿主修订不消耗重规划额度")
	require.Empty(t, snap.State.Attempts, "修订后同样要重新确认")

	done, e := f.answer(snap, map[string]any{"plan_digest": planDigestOf(t, snap), "approved": true})
	require.NoError(t, e)
	require.Equal(t, "succeeded", done.State.Outcome.Status)
}

func TestConfirmPlanInvalidHostRevisionGoesBackToPlanner(t *testing.T) {
	f, s := newPlanFlow(t)
	snap := f.run(s)
	bad := PlanDraft{Tasks: []TaskSpec{{ID: "new:ghost", Instruction: "无成员", MemberID: "不存在"}}}

	_, e := f.answer(snap, map[string]any{"plan_digest": planDigestOf(t, snap), "revision": bad})
	require.ErrorIs(t, e, durable.ErrApprovalRequired)
	require.Len(t, f.plans, 2, "无效修订稿作为被拒候选交还规划器")
	require.NotEmpty(t, f.plans[1].RejectionReason)
	require.NotNil(t, f.plans[1].RejectedDraft)
	require.Equal(t, "new:ghost", f.plans[1].RejectedDraft.Tasks[0].ID)
}

func TestConfirmPlanRoundsAreBounded(t *testing.T) {
	f, s := newPlanFlow(t)
	f.c.MaxPlanRounds = 1
	snap := f.run(s)
	done, e := f.answer(snap, map[string]any{"plan_digest": planDigestOf(t, snap), "approved": false, "reason": "再想想"})
	require.NoError(t, e)
	require.Equal(t, "blocked", done.State.Outcome.Status)
	require.Contains(t, done.State.Outcome.Reason, "计划确认轮次")
	require.Empty(t, done.State.Attempts)
}

func TestSelectRefusesUnapprovedOrChangedPlan(t *testing.T) {
	s, c, _ := allocationFixture(t)
	c.ConfirmPlan = true
	g := planningGraph{cfg: c}
	ctx := t.Context()

	out, e := g.selectWave(ctx, s)
	require.NoError(t, e)
	require.Equal(t, "blocked", out.Outcome.Status)
	require.Contains(t, out.Outcome.Reason, "计划未获确认")

	d, e := digestJSON(*s.Plan)
	require.NoError(t, e)
	s.PlanApproval = &PlanApproval{GoalDigest: s.GoalDigest, Revision: s.Plan.Revision, PlanDigest: d}
	changed := s.Clone()
	changed.Plan.Tasks[0].Priority++
	out, e = g.selectWave(ctx, changed)
	require.NoError(t, e)
	require.Contains(t, out.Outcome.Reason, "计划未获确认", "批准绑定计划内容，计划变了即失效")

	// 不要求确认时行为不变。
	g.cfg.ConfirmPlan = false
	out, e = g.selectWave(ctx, s)
	require.Error(t, e, "没有运行身份时由分配本身报错，而不是计划确认")
	require.NotContains(t, e.Error(), "确认")
	_ = out
}

func TestReworkableOnlyForWriteMembers(t *testing.T) {
	_, c, _ := validationFixture()
	c.Version = "1"
	c.Members[0].Version, c.Members[0].ManifestDigest = "1", "m"
	c.Members[0].Reworkable = true
	_, e := NormalizeConfig(c)
	require.ErrorContains(t, e, "Reworkable")
	c.Members[0].EffectClass = "write"
	c.Members[0].Claims = []ResourceClaim{{Key: "ws", Mode: "write"}}
	_, e = NormalizeConfig(c)
	require.NoError(t, e)
}
