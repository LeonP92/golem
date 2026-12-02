package askwait

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/leonp92/golem/internal/blog"
)

const MaxRounds = 3

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func Ask(w *blog.Writer, from, to, question string) (string, error) {
	id := newID()
	e := blog.NewEntry(from, blog.TypeQuestion, question)
	e.ID = id
	e.Target = to
	return id, w.Append(e)
}

func PollForAnswer(logPath, questionID string) (*blog.Entry, error) {
	entries, err := blog.ReadAll(logPath)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].Type == blog.TypeAnswer && entries[i].InReplyTo == questionID {
			return &entries[i], nil
		}
	}
	return nil, nil
}

func WaitForAnswer(logPath, questionID string, timeout, pollInterval time.Duration) (answer string, found bool, err error) {
	deadline := time.Now().Add(timeout)
	for {
		entry, err := PollForAnswer(logPath, questionID)
		if err != nil {
			return "", false, err
		}
		if entry != nil {
			return entry.Message, true, nil
		}
		if time.Now().After(deadline) {
			return "", false, nil
		}
		time.Sleep(pollInterval)
	}
}

func RoundsSoFar(entries []blog.Entry, thread string) int {
	rounds := 0
	for _, e := range entries {
		if e.Type == blog.TypeAnswer && e.Target == thread {
			rounds++
		}
	}
	return rounds
}
