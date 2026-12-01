// Decision: knows nothing about tickets, roles or models; whatever the
// speakers say stays data in the transcript, and only the caller's settled
// rule decides what a turn means.
package dialogue

import "context"

type Turn struct {
	Speaker string
	Text    string
}

type Speaker interface {
	Name() string
	Speak(ctx context.Context, transcript []Turn) (string, error)
}

type Exchange struct {
	Speakers []Speaker
	Seed     []Turn
	MaxTurns int
	Settled  func(Turn) bool
	OnTurn   func(Turn)
}

type Result struct {
	Transcript []Turn
	Settled    bool
}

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
