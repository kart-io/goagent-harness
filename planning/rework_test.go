package planning

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// reworkFixture 把成员改成写成员，并让审查者对前 retries 次尝试要求重试。
func reworkFixture(t *testing.T, reworkable bool, retries int) (State, Config, Dependencies, *[]Assignment) {
	s, c, d := graphFixture(t)
	c.Members[0].EffectClass = "write"
	c.Members[0].Claims = []ResourceClaim{{Key: "workspace", Mode: "write"}}
	c.Members[0].Reworkable = reworkable
	var seen []Assignment
	exec := d.Executor
	d.Executor = graphExecutor(func(ctx context.Context, a Assignment) (TaskResult, error) {
		seen = append(seen, a.clone())
		return exec.Execute(ctx, a)
	})
	accept := d.Reviewer
	var asked int
	d.Reviewer = graphReviewer(func(ctx context.Context, in ReviewInput) (Review, error) {
		if in.Final || asked >= retries {
			return accept.Review(ctx, in)
		}
		asked++
		a := in.Assignment
		artifact := in.Results[0].Artifacts[0]
		return Review{SubjectDigest: in.SubjectDigest, Verdict: "retry", Reason: "数值错误", Criteria: []CriterionResult{{CriterionID: "local", Status: "fail"}},
			Issues: []Issue{{ID: "i", Category: "value_mismatch", Severity: "error", TaskID: a.Task.ID, AttemptKey: a.AttemptKey, ArtifactID: artifact.ID, Location: "/", Reason: "第 3 行的数值应为 42"}},
			Repair: &RepairDecision{Action: "retry", IssueIDs: []string{"i"}, TargetTaskIDs: []string{a.Task.ID}}}, nil
	})
	return s, c, d, &seen
}

func TestWriteTaskReworksOnceWithReviewNotes(t *testing.T) {
	s, c, d, seen := reworkFixture(t, true, 1)
	out := runFixture(t, s, c, d)
	require.Equal(t, "succeeded", out.Outcome.Status, out.Outcome.Reason)

	first, second := (*seen)[0], (*seen)[1]
	require.Equal(t, first.Task.ID, second.Task.ID)
	require.True(t, first.Reworkable, "第一次尝试可以被要求返工")
	require.Empty(t, first.ReviewNotes)
	require.False(t, second.Reworkable, "返工只有一次")
	require.NotEqual(t, first.AttemptKey, second.AttemptKey, "返工是新的尝试")
	require.Equal(t, first.Fingerprint, second.Fingerprint, "任务契约没变，指纹不变")
	require.Equal(t, []ReviewNote{{Category: "value_mismatch", Severity: "error", Location: "/", Reason: "第 3 行的数值应为 42"}}, second.ReviewNotes)
	require.Len(t, out.Attempts, 3, "第一个任务两次、第二个任务一次")
	require.Equal(t, "rejected", out.Attempts[0].Status)
	require.Equal(t, "accepted", out.Attempts[1].Status)
}

func TestWriteTaskReworkIsBoundedToOne(t *testing.T) {
	s, c, d, seen := reworkFixture(t, true, 5)
	out := runFixture(t, s, c, d)
	require.Equal(t, "blocked", out.Outcome.Status)
	require.Len(t, *seen, 2, "第二次尝试再被要求重试时无效，整单终止")
	require.Len(t, out.Attempts, 2)
	require.Empty(t, out.Accepted)
}

func TestWriteTaskWithoutReworkableStaysStopped(t *testing.T) {
	s, c, d, seen := reworkFixture(t, false, 1)
	out := runFixture(t, s, c, d)
	require.Equal(t, "blocked", out.Outcome.Status)
	require.Len(t, *seen, 1, "未声明可返工的写成员保持原行为")
	require.False(t, (*seen)[0].Reworkable)
}

func TestReworkNeedsAnotherAttemptInBudget(t *testing.T) {
	s, c, d, seen := reworkFixture(t, true, 1)
	c.MaxTaskAttempts = 1
	out := runFixture(t, s, c, d)
	require.Equal(t, "blocked", out.Outcome.Status)
	require.Len(t, *seen, 1)
	require.False(t, (*seen)[0].Reworkable, "没有剩余尝试额度时不提供返工")
}

func TestReviewNotesAreBounded(t *testing.T) {
	long := strings.Repeat("长", 400)
	var issues []Issue
	for range 40 {
		issues = append(issues, Issue{Category: "value_mismatch", Severity: "error", Reason: long})
	}
	task := TaskSpec{ID: "t-000001", Generation: 1}
	s := State{Attempts: []Attempt{{TaskID: "t-000001", Generation: 1, Number: 1, Review: &Review{Verdict: "retry", Issues: issues}}}}

	notes := reviewNotes(s, task, 2)
	require.NotEmpty(t, notes)
	total := 0
	for _, n := range notes {
		require.LessOrEqual(t, len(n.Reason), maxReviewNoteReason)
		require.True(t, strings.ToValidUTF8(n.Reason, "") == n.Reason, "截断不能留下半个字符")
		total += len(n.Category) + len(n.Severity) + len(n.CriterionID) + len(n.Location) + len(n.Reason)
	}
	require.LessOrEqual(t, total, maxReviewNoteBytes)
	require.LessOrEqual(t, len(notes), maxReviewNotes)

	// 只取上一次尝试的意见，不跨任务、不跨代次、不取非重试裁决。
	require.Nil(t, reviewNotes(s, task, 3))
	require.Nil(t, reviewNotes(s, TaskSpec{ID: "t-000002", Generation: 1}, 2))
	require.Nil(t, reviewNotes(s, TaskSpec{ID: "t-000001", Generation: 2}, 2))
	s.Attempts[0].Review.Verdict = "replan"
	require.Nil(t, reviewNotes(s, task, 2))
}
