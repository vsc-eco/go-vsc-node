package libp2p

import (
	"context"
	"errors"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

// fakeService panics in ParseMessage or ValidateMessage on demand.
type fakeService struct {
	panicParse, panicValidate, parseErr, verdict bool
}

func (f fakeService) Topic() string { return "t" }
func (f fakeService) ValidateMessage(context.Context, peer.ID, *pubsub.Message, string) bool {
	if f.panicValidate {
		var m map[string]int
		m["boom"]++ // nil map write: a real runtime panic
	}
	return f.verdict
}
func (f fakeService) HandleMessage(context.Context, peer.ID, string, SendFunc[string]) error {
	return nil
}
func (f fakeService) HandleRawMessage(context.Context, *pubsub.Message, SendFunc[string]) error {
	return nil
}
func (f fakeService) ParseMessage(data []byte) (string, error) {
	if f.panicParse {
		_ = data[len(data)+1] // index out of range
	}
	if f.parseErr {
		return "", errors.New("bad")
	}
	return string(data), nil
}
func (f fakeService) SerializeMessage(m string) []byte { return []byte(m) }

func TestGuardedValidator(t *testing.T) {
	msg := &pubsub.Message{Message: &pb.Message{Data: []byte("x")}}
	cases := []struct {
		name string
		svc  fakeService
		want bool
	}{
		{"valid message", fakeService{verdict: true}, true},
		{"validator says no", fakeService{verdict: false}, false},
		{"parse error", fakeService{parseErr: true, verdict: true}, false},
		{"parser panics", fakeService{panicParse: true, verdict: true}, false},
		{"validator panics", fakeService{panicValidate: true, verdict: true}, false},
	}
	for _, c := range cases {
		if got := guardedValidator[string]("t", c.svc)(context.Background(), "", msg); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
