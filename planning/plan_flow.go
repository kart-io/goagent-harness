package planning

import (
	"context"
	"fmt"

	"github.com/kart-io/goagent/codec/json"
	"github.com/kart-io/goagent/core/durable"
)

// planApproved 判断当前计划修订是否已获确认；确认绑定目标摘要、修订号与计划摘要。
func planApproved(s State) (bool, error) {
	if s.Plan == nil || s.PlanApproval == nil {
		return false, nil
	}
	d, e := digestJSON(*s.Plan)
	if e != nil {
		return false, e
	}
	a := s.PlanApproval
	return a.GoalDigest == s.GoalDigest && a.Revision == s.Plan.Revision && a.PlanDigest == d, nil
}

// planAnswer 是宿主对计划确认的回答：批准、附意见拒绝、或提交修订稿，三者恰有其一。
type planAnswer struct {
	Digest   string     `json:"plan_digest"`
	Approved *bool      `json:"approved"`
	Reason   string     `json:"reason"`
	Revision *PlanDraft `json:"revision"`
}

func (a planAnswer) check(digest string, c Config) error {
	if a.Digest != digest {
		return invalid("确认信息与当前计划不符")
	}
	switch {
	case a.Revision != nil:
		if a.Approved != nil || a.Reason != "" {
			return invalid("提交修订稿时不能同时批准或拒绝")
		}
		return withinStateLimit(*a.Revision, c)
	case a.Approved == nil:
		return invalid("必须批准、拒绝或提交修订稿")
	case !*a.Approved && !nonempty(a.Reason):
		return invalid("拒绝计划必须附意见")
	case *a.Approved && a.Reason != "":
		return invalid("批准不带意见")
	}
	return nil
}

// confirmPlan 在每个新的计划修订执行前等待宿主回答，见 Config.ConfirmPlan。
func (f planningGraph) confirmPlan(ctx context.Context, s State) (State, error) {
	if s.Plan == nil {
		return s, fmt.Errorf("缺少待确认的计划")
	}
	if s.PlanRounds >= f.cfg.MaxPlanRounds {
		return blocked(s, "计划确认轮次已达上限"), nil
	}
	s.PlanRounds++
	d, e := digestJSON(*s.Plan)
	if e != nil {
		return s, e
	}
	info, e := json.Marshal(map[string]any{"goal_digest": s.GoalDigest, "plan_revision": s.Plan.Revision, "plan_digest": d, "plan": s.Plan})
	if e != nil {
		return s, e
	}
	raw, e := durable.Await(ctx, durable.WaitToken[json.RawMessage](fmt.Sprintf("plan/confirm/%d", s.PlanRounds)), json.RawMessage(info), func(raw json.RawMessage) error {
		var a planAnswer
		if e := DecodeCandidate(raw, &a); e != nil {
			return e
		}
		return a.check(d, f.cfg)
	})
	if e != nil {
		return s, e
	}
	var a planAnswer
	if e = DecodeCandidate(raw, &a); e != nil {
		return s, e
	}
	switch {
	case a.Revision != nil:
		draft := a.Revision.clone()
		s.Candidate = &draft
		s.PendingAction = "validate"
	case *a.Approved:
		s.PlanApproval = &PlanApproval{GoalDigest: s.GoalDigest, Revision: s.Plan.Revision, PlanDigest: d}
		s.PendingAction = "select"
	default:
		s.ValidationError = boundedText(a.Reason)
		s.PendingAction = "revise"
	}
	return s, nil
}
