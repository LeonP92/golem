// Package dialogue runs a bounded, turn-taking exchange between agents.
// It knows nothing about tickets, roles or models: a caller supplies the
// speakers, the seed turns, a cap and a rule for when the exchange has
// settled. Whatever the speakers say stays data in the transcript; only the
// caller's settled rule decides what a turn means.
package dialogue

import "context"

// Turn is one thing a speaker said.
type Turn struct {
	Speaker string
	Text    string
}

// Speaker produces its next turn from the transcript so far.
type Speaker interface {
	Name() string
	Speak(ctx context.Context, transcript []Turn) (string, error)
}

// Exchange configures one run.
type Exchange struct {
	// Speakers take turns in order, starting with Speakers[0].
	Speakers []Speaker
	// Seed is the transcript the exchange starts from.
	Seed []Turn
	// MaxTurns caps how many turns the speakers add.
	MaxTurns int
	// Settled reports whether the turn just spoken ends the exchange.
	Settled func(Turn) bool
	// OnTurn, when set, sees each turn as it is spoken.
	OnTurn func(Turn)
}

// Result is how an exchange ended.
type Result struct {
	Transcript []Turn
	// Settled is true when Exchange.Settled ended it, false when MaxTurns did.
	Settled bool
}

// Converse runs the exchange. A speaker error ends it and is returned with
// the transcript so far.
func Converse(ctx context.Context, x Exchange) (Result, error) {
	res := Result{Transcript: append([]Turn(nil), x.Seed...)}
	for i := 0; i < x.MaxTurns && len(x.Speakers) > 0; i++ {
		s := x.Speakers[i%len(x.Speakers)]
		text, err := s.Speak(ctx, res.Transcript)
		if err != nil {
			return res, err
		}
		t := Turn{Speaker: s.Name(), Text: text}
		res.Transcript = append(res.Transcript, t)
		if x.OnTurn != nil {
			x.OnTurn(t)
		}
		if x.Settled != nil && x.Settled(t) {
			res.Settled = true
			break
		}
	}
	return res, nil
}
