package tgapprove

import (
	"context"

	"github.com/mhmdxsadk/latch/internal/approval"
)

// reviewable reports whether r goes to the review before the owner is asked:
// a change the agent asked for that needs approval. A request the server
// files itself (an undo that runs on timeout) and requests from other
// accounts are never reviewed; the owner is asked as usual.
func (a *Approver) reviewable(r approval.Request) bool {
	return a.o.Judge != nil && a.o.AgentUID != nil && *a.o.AgentUID == r.RequestedBy.UID &&
		r.NeedsApproval && !r.RunsOnTimeout
}

// startReview reviews r in the background: a review takes seconds and Poll
// holds the lock. The caller holds a.mu.
func (a *Approver) startReview(r approval.Request) {
	a.judging[r.ID] = &judged{}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.review(a.base, r)
	}()
}

// review asks the judge about r and acts on the verdict. A safe verdict
// approves the request as the bridge (ViaAuto) and puts its outcome in the
// chat; any other verdict, and any trouble on the way, leaves the request
// pending with a reason, and the next poll asks the owner.
func (a *Approver) review(ctx context.Context, r approval.Request) {
	v := a.o.Judge.Review(ctx, r)

	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.judging[r.ID]
	if j == nil {
		return
	}
	if ctx.Err() != nil {
		delete(a.judging, r.ID) // stopping: reviewed again at the next start
		return
	}
	ask := func(reason string) {
		j.done, j.reason = true, reason
	}
	if !v.Safe {
		a.o.Logger.Info("asking the owner", "id", r.ID, "action", r.Action, "resource", r.Resource.Name, "reason", v.Reason)
		ask(v.Reason)
		return
	}
	// The review took time. Approve only the request that was reviewed: it
	// must still be waiting and exactly as it was.
	cur, err := a.o.Admin.Get(ctx, r.ID)
	if err != nil || cur.Status != approval.StatusPending || fingerprint(cur) != fingerprint(r) {
		ask("")
		return
	}
	got, err := a.o.Admin.ApproveVia(ctx, r.ID, approval.ViaAuto)
	if err != nil {
		a.o.Logger.Warn("approving automatically failed", "id", r.ID, "err", err)
		ask("the automatic approval did not go through")
		return
	}
	a.o.Logger.Info("approved automatically", "id", r.ID, "action", r.Action, "resource", r.Resource.Name, "reason", v.Reason)
	delete(a.judging, r.ID)
	s := &shown{Auto: true, Final: false}
	text, _ := a.render(got, s)
	m, err := a.o.Bot.Send(ctx, a.o.Chat, text, nil)
	if err != nil {
		// The request runs anyway. Without a message there is nothing to
		// update, but the agent must still hear how it ended.
		a.o.Logger.Warn("announcing an automatic approval failed", "id", r.ID, "err", err)
	} else {
		s.Message, s.Text = m.MessageID, hashText(text)
	}
	a.state.Requests[r.ID] = s
	if err := a.saveLocked(); err != nil {
		a.o.Logger.Warn("saving the request state failed", "err", err)
	}
}
