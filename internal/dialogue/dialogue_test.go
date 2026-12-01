package dialogue

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fake struct {
	name  string
	say   []string
	err   error
	calls int
	saw   int // transcript length at the last call
}

func (f *fake) Name() string { return f.name }
func (f *fake) Speak(_ context.Context, tr []Turn) (string, error) {
	f.saw = len(tr)
	if f.err != nil {
		return "", f.err
	}
	s := f.say[f.calls%len(f.say)]
	f.calls++
	return s, nil
}

func TestConverseAlternatesAndStopsWhenSettled(t *testing.T) {
	a, b := &fake{name: "a", say: []string{"claim"}}, &fake{name: "b", say: []string{"counter", "agreed"}}
	var seen []string
	res, err := Converse(context.Background(), Exchange{
		Speakers: []Speaker{a, b}, Seed: []Turn{{Speaker: "seed", Text: "start"}}, MaxTurns: 6,
		Settled: func(t Turn) bool { return t.Text == "agreed" },
		OnTurn:  func(t Turn) { seen = append(seen, t.Speaker+":"+t.Text) },
	})
	if err != nil || !res.Settled {
		t.Fatalf("settled=%v err=%v", res.Settled, err)
	}
	if got := strings.Join(seen, ","); got != "a:claim,b:counter,a:claim,b:agreed" {
		t.Errorf("turn order = %s", got)
	}
	if len(res.Transcript) != 5 || b.saw != 4 {
		t.Errorf("transcript %d, last speaker saw %d; each speaker must see everything before it", len(res.Transcript), b.saw)
	}
}

func TestConverseCapsTurns(t *testing.T) {
	a := &fake{name: "a", say: []string{"x"}}
	res, err := Converse(context.Background(), Exchange{Speakers: []Speaker{a}, MaxTurns: 3})
	if err != nil || res.Settled || len(res.Transcript) != 3 {
		t.Errorf("settled=%v turns=%d err=%v, want unsettled after 3", res.Settled, len(res.Transcript), err)
	}
}

func TestConverseReturnsSpeakerErrorWithTranscript(t *testing.T) {
	boom := errors.New("boom")
	a, b := &fake{name: "a", say: []string{"hi"}}, &fake{name: "b", err: boom}
	res, err := Converse(context.Background(), Exchange{Speakers: []Speaker{a, b}, MaxTurns: 4})
	if !errors.Is(err, boom) || len(res.Transcript) != 1 {
		t.Errorf("err=%v turns=%d, want boom after 1 turn", err, len(res.Transcript))
	}
}
