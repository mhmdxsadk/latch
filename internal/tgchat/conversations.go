package tgchat

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mhmdxsadk/latch/internal/textsafe"
	"github.com/mhmdxsadk/latch/internal/tgapi"
	"github.com/mhmdxsadk/latch/internal/tgapprove"
)

// A thread is a Docker Agent session plus what this package keeps for
// it: the messages on the owner's screen (so a settle can clear them) and a
// transcript (so resuming can show them again). The screen always belongs to
// the active thread. A thread is meant to solve one issue and
// then be settled: /settle closes it and clears the screen, the next message
// starts a new thread, and /threads lists it under the settled ones, from
// where the owner can reopen it. A thread the owner has not written to for
// IdleAfter counts as settled too, and the next message starts a new one.
// Telegram only deletes messages younger than 48 hours, so the screen also
// clears itself ClearAfter after its oldest message (expire), settling the
// thread when the owner has been quiet. At most MaxThreads threads are kept,
// open and settled; the least recently used ones beyond that are deleted,
// database and transcript included.

const (
	// MaxThreads is how many threads are kept.
	MaxThreads = 10
	// IdleAfter is how long a thread can go without a message from
	// the owner before it counts as settled.
	IdleAfter = 3 * 24 * time.Hour
	// ClearAfter is how old the oldest message on the screen may get before
	// the bridge clears the screen by itself. Telegram refuses to delete
	// messages from 48 hours ago, and the bridge looks every checkEvery, so
	// this leaves room to catch up after a restart.
	ClearAfter = 46 * time.Hour
	// settleQuiet is how long the owner must have been quiet for the
	// automatic clearing to settle the thread too. A request filed for the
	// owner lives one hour, so a quieter thread has none waiting.
	settleQuiet = 2 * time.Hour
	// checkEvery is how often the bridge looks at the age of the screen.
	checkEvery = 5 * time.Minute
	// titleLen is the longest thread title.
	titleLen = 40
	// maxScreen bounds the message ids remembered per thread.
	maxScreen = 2000
	// maxHistory and maxEntry bound a transcript.
	maxHistory = 60
	maxEntry   = 16 << 10
	// replayChars is how much of a transcript is shown when resuming.
	replayChars = 12000
)

// uuid is the shape of a thread id; ids become file names.
var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type thread struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Started  time.Time `json:"started"`
	LastUsed time.Time `json:"last_used,omitzero"`
	// Settled is when the owner closed it. Reopening
	// clears it.
	Settled time.Time `json:"settled,omitzero"`
	// Messages are the ids of the messages on the owner's screen.
	Messages []int64 `json:"messages,omitempty"`
}

// entry is one line of a transcript.
type entry struct {
	From string `json:"from"` // "owner" or "agent"
	Text string `json:"text"` // the owner's text, or the agent's Markdown
}

func (s thread) used() time.Time {
	if s.LastUsed.IsZero() {
		return s.Started
	}
	return s.LastUsed
}

// isSettled reports whether s is closed: settled on purpose, or quiet for
// IdleAfter.
func (c *Chat) isSettled(s thread) bool {
	return !s.Settled.IsZero() || c.o.Now().Sub(s.used()) >= IdleAfter
}

func (s thread) label(loc *time.Location) string {
	t := s.Title
	if t == "" {
		t = "untitled"
	}
	return t + " (" + s.Started.In(loc).Format("Jan 2 15:04") + ")"
}

// title makes a short one-line title from text.
func title(text string) string {
	t := strings.Join(strings.Fields(textsafe.Line(strings.ReplaceAll(text, "\n", " "))), " ")
	if utf8.RuneCountInString(t) > titleLen {
		r := []rune(t)
		t = strings.TrimSpace(string(r[:titleLen])) + "..."
	}
	return t
}

// dbFor is the Docker Agent database of thread id: its own file, or ""
// for the agent's shared default database (when no thread directory is set).
func (c *Chat) dbFor(id string) string {
	if c.o.ThreadDir == "" || id == "" {
		return ""
	}
	return filepath.Join(c.o.ThreadDir, id+".db")
}

// track remembers messages on the owner's screen as part of the active
// thread, so a settle can delete them.
func (c *Chat) track(ids ...int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Without an active thread the messages are loose; the next
	// thread takes them over.
	list := &c.index.Loose
	if s := c.currentLocked(); s != nil {
		list = &s.Messages
	}
	for _, id := range ids {
		if id != 0 {
			*list = append(*list, id)
			if c.index.ScreenSince.IsZero() {
				c.index.ScreenSince = c.o.Now().UTC()
			}
		}
	}
	if over := len(*list) - maxScreen; over > 0 {
		*list = slices.Clone((*list)[over:])
	}
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
}

// post sends t to the owner and remembers the message.
func (c *Chat) post(ctx context.Context, t tgapi.Text, kb tgapi.Keyboard) (tgapi.Message, error) {
	m, err := c.o.Bot.Send(ctx, c.o.Chat, t, kb)
	if err == nil {
		c.track(m.MessageID)
	}
	return m, err
}

func (c *Chat) isActive(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.index.Active == id
}

// exists reports whether thread id is still kept.
func (c *Chat) exists(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.index.Threads, func(s thread) bool { return s.ID == id })
}

// stopRunning stops the running turn and drops the waiting ones. It returns
// how many were dropped and whether a turn was running.
func (c *Chat) stopRunning() (dropped int, running bool) {
drain:
	for {
		select {
		case j := <-c.queue:
			dropped++
			c.discard(j.images)
		default:
			break drain
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
		running = true
	}
	return dropped, running
}

// --- transcripts ---

func (c *Chat) historyPath(id string) string {
	if c.o.HistoryDir == "" || !uuid.MatchString(id) {
		return ""
	}
	return filepath.Join(c.o.HistoryDir, id+".json")
}

func (c *Chat) loadHistory(id string) []entry {
	p := c.historyPath(id)
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p) //nolint:gosec // built from a validated id under the state directory
	if err != nil {
		return nil
	}
	var h []entry
	if json.Unmarshal(b, &h) != nil {
		return nil
	}
	return h
}

// OwnerMessages returns up to n of the owner's latest messages in the active
// thread, oldest first. The automatic review reads them to see what the
// owner asked for. It returns nothing without an active thread.
func (c *Chat) OwnerMessages(n int) []string {
	c.mu.Lock()
	id := c.index.Active
	c.mu.Unlock()
	if id == "" || n <= 0 {
		return nil
	}
	c.hmu.Lock()
	h := c.loadHistory(id)
	c.hmu.Unlock()
	var out []string
	for _, e := range h {
		if e.From == "owner" {
			out = append(out, e.Text)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// appendHistory adds a line to thread id's transcript, unless the
// thread was deleted meanwhile.
func (c *Chat) appendHistory(id, from, text string) {
	p := c.historyPath(id)
	if p == "" || strings.TrimSpace(text) == "" || !c.exists(id) {
		return
	}
	c.hmu.Lock()
	defer c.hmu.Unlock()
	h := c.loadHistory(id)
	if len(text) > maxEntry {
		text = text[:maxEntry]
		for len(text) > 0 && text[len(text)-1]&0xC0 == 0x80 { // keep valid UTF-8
			text = text[:len(text)-1]
		}
		text += "\n..."
	}
	h = append(h, entry{From: from, Text: text})
	if len(h) > maxHistory {
		h = h[len(h)-maxHistory:]
	}
	b, err := json.Marshal(h)
	if err == nil {
		err = tgapprove.WriteFile(p, b)
	}
	if err != nil {
		c.o.Logger.Warn("saving the thread history failed", "err", err)
	}
}

// replay shows a thread's earlier messages again: the owner's in a
// quote, the agent's answers as they were. Only the most recent part is
// shown.
func (c *Chat) replay(ctx context.Context, id string) {
	c.hmu.Lock()
	h := c.loadHistory(id)
	c.hmu.Unlock()
	if len(h) == 0 {
		return
	}
	// The newest entries that fit replayChars, oldest first.
	start, total := len(h), 0
	for start > 0 && total+len(h[start-1].Text) <= replayChars {
		start--
		total += len(h[start].Text)
	}
	if start == len(h) {
		start = len(h) - 1 // the newest entry alone is longer: show its start
	}
	var parts []tgapi.Text
	if start > 0 {
		parts = append(parts, note("Earlier messages are not shown."))
	}
	for _, e := range h[start:] {
		switch e.From {
		case "owner":
			var b tgapi.Builder
			parts = append(parts, b.Quote(tgapi.Plain(strings.TrimSpace(e.Text)), len(e.Text) > 600).Done())
		default:
			parts = append(parts, tgapi.SplitText(Markdown(e.Text), tgapi.MaxText)...)
		}
	}
	// Pack the parts into as few messages as fit.
	var cur tgapi.Builder
	flush := func() {
		if cur.Len() > 0 {
			if _, err := c.post(ctx, cur.Done(), nil); err != nil {
				c.o.Logger.Warn("showing the history failed", "err", err)
			}
			cur = tgapi.Builder{}
		}
	}
	for _, p := range parts {
		if cur.Len() > 0 && cur.Len()+2+p.Len() > tgapi.MaxText {
			flush()
		}
		if cur.Len() > 0 {
			cur.Plain("\n\n")
		}
		cur.Text(p)
	}
	flush()
}

// --- clearing the screen ---

// clearScreen deletes messages from the owner's chat, plus the finished
// requests' messages. Requests still waiting stay: they have buttons. It
// returns how many messages Telegram would not delete (older than 48 hours).
func (c *Chat) clearScreen(ctx context.Context, ids []int64) (failed int) {
	if c.o.Finished != nil {
		ids = append(ids, c.o.Finished()...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for chunk := range slices.Chunk(ids, tgapi.MaxDelete) {
		if err := c.o.Bot.DeleteMessages(ctx, c.o.Chat, chunk); err == nil {
			continue
		}
		// One message that cannot be deleted can fail the whole call: go
		// one by one so the rest still go.
		for _, id := range chunk {
			if err := c.o.Bot.DeleteMessages(ctx, c.o.Chat, []int64{id}); err != nil {
				failed++
			}
		}
	}
	return failed
}

// --- keeping only the recent threads ---

// pruneLocked removes the threads beyond MaxThreads, least recently
// used first, never the active one, and returns them so their files can be
// deleted.
func (c *Chat) pruneLocked() []thread {
	var victims []thread
	for len(c.index.Threads) > MaxThreads {
		oldest := -1
		for i, s := range c.index.Threads {
			if s.ID == c.index.Active {
				continue
			}
			if oldest < 0 || s.used().Before(c.index.Threads[oldest].used()) {
				oldest = i
			}
		}
		if oldest < 0 {
			break
		}
		victims = append(victims, c.index.Threads[oldest])
		c.index.Threads = slices.Delete(c.index.Threads, oldest, oldest+1)
	}
	return victims
}

// dropThreads deletes the files of threads that were pruned.
func (c *Chat) dropThreads(ctx context.Context, victims []thread) {
	for _, s := range victims {
		c.removeDB(ctx, c.dbFor(s.ID))
		if p := c.historyPath(s.ID); p != "" {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				c.o.Logger.Warn("removing a thread history failed", "err", err)
			}
		}
	}
}

// removeDB deletes a thread's database file and the files SQLite
// keeps beside it.
func (c *Chat) removeDB(ctx context.Context, db string) {
	if db == "" || c.o.Remove == nil {
		return
	}
	if err := c.o.Remove(ctx, []string{db, db + "-wal", db + "-shm", db + "-journal"}); err != nil {
		c.o.Logger.Warn("removing a thread database failed", "err", err)
	}
}

// --- starting, settling and switching ---

// rollOver leaves the active thread when the owner has been quiet for
// IdleAfter, so the next message starts a new one. Its messages are too old
// for Telegram to delete, so they are no longer tracked.
func (c *Chat) rollOver() {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.currentLocked()
	if cur == nil || c.o.Now().Sub(cur.used()) < IdleAfter {
		return
	}
	cur.Messages = nil
	c.index.Active = ""
	c.index.ScreenSince = time.Time{}
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
}

// begin notes that the owner wrote text to the agent. It returns the
// thread the message belongs to, starting one if there is none, and
// the threads pruned to make room, which the caller deletes.
func (c *Chat) begin(text string) (id string, victims []thread) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.currentLocked()
	if s == nil {
		c.newLocked()
		victims = c.pruneLocked()
		s = c.currentLocked() // pruning moves the threads in the list
	}
	if s.Title == "" {
		s.Title = title(text)
	}
	s.LastUsed = c.o.Now().UTC()
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
	return s.ID, victims
}

// newLocked starts a thread and makes it the active one. It takes
// over the loose messages on the screen.
func (c *Chat) newLocked() {
	now := c.o.Now().UTC()
	c.index.Threads = append(c.index.Threads, thread{ID: newID(), Started: now, LastUsed: now})
	s := &c.index.Threads[len(c.index.Threads)-1]
	c.index.Active = s.ID
	s.Messages, c.index.Loose = c.index.Loose, nil
}

// currentLocked is the active thread, or nil when there is none.
func (c *Chat) currentLocked() *thread {
	for i := range c.index.Threads {
		if c.index.Threads[i].ID == c.index.Active {
			return &c.index.Threads[i]
		}
	}
	return nil
}

// screenLocked takes the ids on the owner's screen out of the index: the
// active thread's messages and the loose ones.
func (c *Chat) screenLocked() []int64 {
	ids := slices.Clone(c.index.Loose)
	c.index.Loose = nil
	c.index.ScreenSince = time.Time{}
	if cur := c.currentLocked(); cur != nil {
		ids = append(ids, cur.Messages...)
		cur.Messages = nil
	}
	return ids
}

// settle closes the active thread and clears the screen, which is everything
// the owner and the bot said in it. The next message starts a new thread, so
// there is nothing to open: with no active thread it only clears the screen.
// The settled thread stays and can be opened again with /threads.
func (c *Chat) settle(ctx context.Context, cmdMessage int64) {
	c.mu.Lock()
	text := "New thread."
	if cur := c.currentLocked(); cur != nil {
		cur.Settled = c.o.Now().UTC()
		text = "Settled: " + cur.label(c.o.Location)
	}
	screen := append(c.screenLocked(), cmdMessage)
	c.index.Active = ""
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
	c.mu.Unlock()

	c.stopRunning()
	if c.clearScreen(ctx, screen) > 0 {
		text += " Telegram only deletes messages from the last 48 hours, so some older ones stay."
	}
	c.status(ctx, text)
}

// expire clears the screen before its oldest message is 48 hours old, the
// age at which Telegram stops deleting it. The thread is settled too when the
// owner has been quiet for settleQuiet, because its next message would start
// the next topic anyway; otherwise the thread goes on with an empty screen.
// It waits while a turn runs or answers are held, and looks again at the next
// check.
func (c *Chat) expire(ctx context.Context) {
	c.mu.Lock()
	now := c.o.Now().UTC()
	if c.index.ScreenSince.IsZero() || now.Sub(c.index.ScreenSince) < ClearAfter ||
		c.cancel != nil || len(c.queue) > 0 || len(c.held) > 0 {
		c.mu.Unlock()
		return
	}
	text := "Cleared."
	cur := c.currentLocked()
	settle := cur != nil && now.Sub(cur.used()) >= settleQuiet
	if settle {
		cur.Settled = now
		text = "Settled: " + cur.label(c.o.Location)
	}
	screen := c.screenLocked()
	if settle {
		c.index.Active = ""
	}
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
	c.mu.Unlock()

	failed := c.clearScreen(ctx, screen)
	c.o.Logger.Info("cleared the screen before Telegram's 48 hours", "settled", settle, "kept", failed)
	if failed > 0 {
		text += " Telegram only deletes messages from the last 48 hours, so some older ones stay."
	}
	c.status(ctx, text)
}

// status shows text as the chat's one status note. Telegram deletes nothing
// older than 48 hours, so a note sent each time would pile up on screen, one
// per thread. The note is edited in place instead, and a new one is sent only
// when there is none yet or Telegram no longer has it. It is not tracked, so
// clearing the screen leaves it in place.
func (c *Chat) status(ctx context.Context, text string) {
	c.mu.Lock()
	id := c.index.Status
	c.mu.Unlock()
	if id != 0 {
		err := c.o.Bot.Edit(ctx, c.o.Chat, id, note(text), nil)
		if err == nil {
			return
		}
		c.o.Logger.Debug("editing the status note failed; sending a new one", "err", err)
	}
	m, err := c.o.Bot.Send(ctx, c.o.Chat, note(text), nil)
	if err != nil {
		c.o.Logger.Warn("sending failed", "err", err)
		return
	}
	c.mu.Lock()
	c.index.Status = m.MessageID
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
	c.mu.Unlock()
}

// threadList sends the kept threads as buttons: the open ones, then
// the settled ones, each newest first.
func (c *Chat) threadList(ctx context.Context) {
	c.mu.Lock()
	list := slices.Clone(c.index.Threads)
	active := c.index.Active
	c.mu.Unlock()
	if len(list) == 0 {
		c.say(ctx, "No threads yet. Send a message to start one.")
		return
	}
	slices.SortStableFunc(list, func(a, b thread) int {
		if sa, sb := c.isSettled(a), c.isSettled(b); sa != sb {
			if sa {
				return 1
			}
			return -1
		}
		return b.used().Compare(a.used())
	})
	var kb tgapi.Keyboard
	for _, s := range list {
		text := s.label(c.o.Location)
		if s.ID == active {
			text = "* " + text
		}
		if c.isSettled(s) {
			text += " - settled"
		}
		kb = append(kb, []tgapi.Button{{Text: text, Data: "s:" + s.ID}})
	}
	if _, err := c.post(ctx, note("Pick a thread:"), kb); err != nil {
		c.o.Logger.Warn("sending failed", "err", err)
	}
}

// HandlePress handles a thread button. It reports
// false for other buttons.
func (c *Chat) HandlePress(ctx context.Context, cb tgapi.CallbackQuery) bool {
	id, ok := strings.CutPrefix(cb.Data, "s:")
	if !ok {
		return false
	}
	c.rollOver()
	var listMessage int64
	if cb.Message != nil {
		listMessage = cb.Message.MessageID
	}
	if err := c.o.Bot.Answer(ctx, cb.ID, ""); err != nil {
		c.o.Logger.Warn("answering a button failed", "err", err)
	}
	label, switched, found := c.resume(ctx, id, listMessage)
	switch {
	case !found:
		c.say(ctx, "That thread is no longer in the list.")
	case !switched:
		c.say(ctx, "Back in: "+label) // already the active thread: nothing was cleared
	}
	return true
}

// resume makes thread id the active one, open again if it was
// settled: it clears the screen, says "Back in" in the status note and shows
// the thread's earlier messages. It reports whether it switched (not when id
// is already the active thread) and whether id exists.
func (c *Chat) resume(ctx context.Context, id string, extra int64) (label string, switched, ok bool) {
	c.mu.Lock()
	i := slices.IndexFunc(c.index.Threads, func(s thread) bool { return s.ID == id })
	if i < 0 {
		c.mu.Unlock()
		return "", false, false
	}
	if c.index.Active == id {
		c.mu.Unlock()
		return c.index.Threads[i].label(c.o.Location), false, true
	}
	screen := append(c.screenLocked(), extra)
	target := &c.index.Threads[i]
	target.Messages = nil
	target.Settled = time.Time{}
	target.LastUsed = c.o.Now().UTC()
	c.index.Active = id
	label = target.label(c.o.Location)
	if err := c.saveLocked(); err != nil {
		c.o.Logger.Warn("saving the chat state failed", "err", err)
	}
	c.mu.Unlock()

	c.stopRunning()
	c.clearScreen(ctx, screen)
	c.status(ctx, "Back in: "+label)
	c.replay(ctx, id)
	return label, true, true
}
