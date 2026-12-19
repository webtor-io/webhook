package services

import (
	"testing"

	"github.com/nats-io/nats.go"
)

type fakeJS struct {
	nats.JetStreamContext
	subj string
	data []byte
	err  error
}

func (f *fakeJS) Publish(subj string, data []byte, _ ...nats.PubOpt) (*nats.PubAck, error) {
	f.subj, f.data = subj, data
	if f.err != nil {
		return nil, f.err
	}
	return &nats.PubAck{Stream: "common"}, nil
}

func TestPublishUserUpdatedJS(t *testing.T) {
	js := &fakeJS{}
	if err := publishUserUpdatedJS(js, UserUpdated{UserID: "u-1", Source: "pass", Event: "pass.ended"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"email":"","source":"pass","event":"pass.ended","user_id":"u-1"}`; js.subj != "user.updated" || string(js.data) != want {
		t.Errorf("published %q %s, want user.updated %s", js.subj, js.data, want)
	}
	if err := publishUserUpdatedJS(&fakeJS{err: nats.ErrTimeout}, UserUpdated{UserID: "u-1"}); err == nil {
		t.Error("no ack must be an error")
	}
}
