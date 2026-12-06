package tgapprove

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhmdxsadk/latch/internal/approval"
	"github.com/mhmdxsadk/latch/internal/review"
	"github.com/mhmdxsadk/latch/internal/tgapi"
)

type fakeJudge struct {
	calls   atomic.Int32
	verdict review.Verdict
	block   chan struct{} // when set, a review waits for it to close
}

func (f *fakeJudge) Review(context.Context, approval.Request) review.Verdict {
	f.calls.Add(1)
	if f.block != nil {
		<-f.block
	}
	return f.verdict
}

// withJudge makes the agent's account the harness requester (uid 1000) and
// puts j in front of the owner.
func (h *harness) withJudge(j Judge) {
	h.t.Helper()
	uid := uint32(1000)
	h.a.o.AgentUID, h.a.o.AgentName, h.a.o.Judge = &uid, "keeper", j
}

// settle waits for the reviews that are running.
func (h *harness) settle() { h.a.wg.Wait() }

func TestSafeChangeRunsWithoutATap(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Safe: true, Reason: "the owner asked for it"}}
	h.withJudge(j)
	r := h.submit(h.stop("jellyfin"))
	h.poll()
	h.settle()
	h.store.Wait()
	if h.runs.Load() != 1 {
		t.Fatalf("runs = %d, the safe change did not run", h.runs.Load())
	}
	got, _ := h.store.Get(r.ID)
	if got.DecidedVia != approval.ViaAuto || got.Status != approval.StatusDone {
		t.Fatalf("decided via %q, status %s", got.DecidedVia, got.Status)
	}
	sent := h.tg.Sent()
	if len(sent) != 1 || sent[0].Keyboard != nil || !strings.HasPrefix(sent[0].Text, "Approved, working on it: stop container jellyfin (approved automatically)") {
		t.Fatalf("%+v", sent)
	}
	h.poll()
	sent = h.tg.Sent()
	if len(sent) != 1 || sent[0].Text != "Done: stopped container jellyfin (approved automatically)" {
		t.Fatalf("after the run: %+v", sent)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.finished) != 1 || h.finished[0].DecidedVia != approval.ViaAuto {
		t.Errorf("the agent was not told once: %+v", h.finished)
	}
	if j.calls.Load() != 1 {
		t.Errorf("reviewed %d times", j.calls.Load())
	}
}

func TestRiskyChangeAsksWithTheReason(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Reason: "the owner did not ask for this."}}
	h.withJudge(j)
	r := h.submit(h.stop("db"))
	h.poll()
	h.settle()
	if n := len(h.tg.Sent()); n != 0 {
		t.Fatalf("shown before the review ended: %d", n)
	}
	h.poll()
	h.poll()
	sent := h.tg.Sent()
	if len(sent) != 1 {
		t.Fatalf("%+v", sent)
	}
	if want := "Stop container db?\nAsking you: the owner did not ask for this.\npull: false"; sent[0].Text != want {
		t.Errorf("message %q, want %q", sent[0].Text, want)
	}
	if len(sent[0].Keyboard) != 1 || sent[0].Keyboard[0][0].Text != "Approve" {
		t.Fatalf("keyboard %+v", sent[0].Keyboard)
	}
	if h.runs.Load() != 0 {
		t.Error("a risky change ran")
	}
	if j.calls.Load() != 1 {
		t.Errorf("reviewed %d times", j.calls.Load())
	}
	// The owner decides as usual.
	if got := h.press(sent[0], sent[0].Keyboard[0][0].Data); got != "Approved request 1." {
		t.Fatalf("answer %q", got)
	}
	got, _ := h.store.Get(r.ID)
	if got.DecidedVia != approval.ViaTelegram {
		t.Errorf("decided via %q", got.DecidedVia)
	}
	// The reason survives a restart of the bridge.
	h.submit(h.stop("db2"))
	h.poll()
	h.settle()
	h.poll()
	h.a = h.approver()
	h.poll()
	for _, m := range h.tg.Sent() {
		if strings.Contains(m.Text, "db2") && !strings.Contains(m.Text, "Asking you:") {
			t.Errorf("the reason was lost: %q", m.Text)
		}
	}
}

func TestSlowReviewIsNotStartedTwiceAndShowsNothing(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Safe: true}, block: make(chan struct{})}
	h.withJudge(j)
	h.submit(h.stop("jellyfin"))
	h.poll()
	h.poll()
	h.poll()
	if n := len(h.tg.Sent()); n != 0 {
		t.Fatalf("shown while the review ran: %d", n)
	}
	close(j.block)
	h.settle()
	if j.calls.Load() != 1 {
		t.Errorf("reviewed %d times", j.calls.Load())
	}
	h.store.Wait()
	if h.runs.Load() != 1 {
		t.Errorf("runs = %d", h.runs.Load())
	}
}

func TestOnlyTheAgentsRequestsAreReviewed(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Safe: true}}
	h.withJudge(j)
	other := uint32(2000)
	h.a.o.AgentUID = &other // the requests below come from uid 1000
	h.submit(h.stop("db"))
	u := undoAction{h.stop("web")}
	u.kind, u.undo = "file_restore", 10*time.Minute
	h.a.o.AgentUID = &other
	h.submit(u)
	h.poll()
	h.settle()
	if j.calls.Load() != 0 {
		t.Fatalf("reviewed %d requests that are not the agent's", j.calls.Load())
	}
	uid := uint32(1000)
	h.a.o.AgentUID = &uid
	undo := undoAction{action{kind: "file_restore", name: "x", mode: approval.Always, runs: &h.runs}}
	undo.undo = time.Minute
	h.submit(undo)
	h.poll()
	h.settle()
	if j.calls.Load() != 0 {
		t.Errorf("the server's own undo request was reviewed")
	}
	if h.runs.Load() != 0 {
		t.Errorf("something ran without the owner: %d", h.runs.Load())
	}
}

func TestAutomaticApprovalTellsTheAgentEvenWhenTheChatMessageFails(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Safe: true}}
	h.withJudge(j)
	h.a.o.Bot = failingSend{h.a.o.Bot}
	h.submit(h.stop("jellyfin"))
	h.poll()
	h.settle()
	h.store.Wait()
	h.poll()
	h.poll()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.finished) != 1 || h.finished[0].Status != approval.StatusDone {
		t.Fatalf("the agent was not told: %+v", h.finished)
	}
}

type failingSend struct{ Bot }

func (failingSend) Send(context.Context, int64, tgapi.Text, tgapi.Keyboard) (tgapi.Message, error) {
	return tgapi.Message{}, errors.New("telegram is down")
}

func TestAutomaticallyApprovedRequestCountsAsFiled(t *testing.T) {
	h := newHarness(t)
	j := &fakeJudge{verdict: review.Verdict{Safe: true}}
	h.withJudge(j)
	since := time.Now().Add(-time.Second)
	h.submit(h.stop("jellyfin"))
	h.poll()
	h.settle()
	h.store.Wait()
	if !h.a.Filed(context.Background(), since) {
		t.Error("an automatically approved change was not the turn's reply")
	}
	if h.a.Filed(context.Background(), time.Now().Add(time.Second)) {
		t.Error("an earlier request counted for a later turn")
	}
}

func TestAutomaticApprovalOfAChangedRequestIsRefused(t *testing.T) {
	h := newHarness(t)
	// The request is denied on the server while the review runs.
	j := &fakeJudge{verdict: review.Verdict{Safe: true}, block: make(chan struct{})}
	h.withJudge(j)
	r := h.submit(h.stop("jellyfin"))
	h.poll()
	if _, err := h.store.Deny(context.Background(), r.ID, approval.Decider{Via: approval.ViaCLI}); err != nil {
		t.Fatal(err)
	}
	close(j.block)
	h.settle()
	h.store.Wait()
	if h.runs.Load() != 0 {
		t.Fatal("a denied request ran")
	}
}
