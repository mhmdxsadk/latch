package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/mhmdxsadk/latch/internal/review"
	"github.com/mhmdxsadk/latch/internal/tgchat"
)

// reviewMessages is how many of the owner's latest messages the reviewer sees.
const reviewMessages = 6

// newReviewer builds the automatic review for agent.review: a Docker Agent
// team with no tools, run as the agent's own account with the agent's own
// arguments (so it signs in the same way), one fresh session per review in a
// database file of its own, which is emptied at every start so it cannot
// grow without end. owner returns the owner's recent messages.
func newReviewer(a *AgentConfig, acct tgchat.Account, threadDir string, owner func(int) []string, log *slog.Logger) *review.Judge {
	db := ""
	if threadDir != "" {
		db = filepath.Join(threadDir, "review.db")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := acct.Remove(ctx, db, db+"-wal", db+"-shm"); err != nil {
			log.Warn("removing the old review sessions failed", "err", err)
		}
		cancel()
	}
	runner := &tgchat.ExecRunner{
		Command: a.Command, Config: a.Review.Config, ExtraArgs: a.Args, Account: &acct,
		MaxOutput: 8 << 10,
	}
	return &review.Judge{
		Ask: func(ctx context.Context, prompt string) (string, error) {
			id, err := sessionID()
			if err != nil {
				return "", err
			}
			return runner.Run(ctx, tgchat.Turn{Thread: id, DB: db, Message: prompt}, nil)
		},
		Owner:   func() []string { return owner(reviewMessages) },
		Timeout: time.Duration(a.Review.Timeout),
		Logger:  log,
	}
}

// sessionID is a random version 4 UUID, the shape of the agent's own session
// ids.
func sessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
