package main

import (
	"errors"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// stuckToken is an mqtt.Token that never completes. paho v1.4.3 can leave
// such a token behind when a QoS 0 publish is dropped while the connection is
// torn down; an unbounded token.Wait() on it blocks the caller forever (the
// "bridge stops publishing until restart" wedge).
type stuckToken struct{}

func (stuckToken) Wait() bool {
	<-make(chan struct{}) // never returns - mirrors the production hang
	return true
}

func (stuckToken) WaitTimeout(time.Duration) bool { return false }

func (stuckToken) Done() <-chan struct{} { return make(chan struct{}) }

func (stuckToken) Error() error { return nil }

// fastErrorToken completes immediately with an error.
type fastErrorToken struct{ err error }

func (fastErrorToken) Wait() bool                     { return true }
func (fastErrorToken) WaitTimeout(time.Duration) bool { return true }
func (fastErrorToken) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (t fastErrorToken) Error() error { return t.err }

// fakeClient implements the paho Client interface just enough for publish().
// The embedded interface panics if an unmocked method is ever called.
type fakeClient struct {
	mqtt.Client
	token mqtt.Token
	open  bool
}

func (f *fakeClient) Publish(topic string, qos byte, retained bool, payload interface{}) mqtt.Token {
	return f.token
}

func (f *fakeClient) IsConnectionOpen() bool { return f.open }

// TestPublishBoundedWaitOnStuckToken is the regression test for the wedge:
// with a connection that paho reports as open, publish() must return in
// bounded time even if the publish token never completes.
func TestPublishBoundedWaitOnStuckToken(t *testing.T) {
	am := &aquareaMQTT{mqttClient: &fakeClient{token: stuckToken{}, open: true}}
	done := make(chan struct{})
	go func() {
		am.publish(map[string]string{"aquarea/test/state/value": "on"})
		close(done)
	}()
	select {
	case <-done:
		// returned - the wait is bounded, as required
	case <-time.After(30 * time.Second):
		t.Fatal("publish() did not return: blocked on a token that never completes (MQTT wedge regression)")
	}
}

// TestPublishReturnsOnFastErrorToken checks the error path is unaffected: a
// token that completes quickly with an error must not hold publish() up.
func TestPublishReturnsOnFastErrorToken(t *testing.T) {
	am := &aquareaMQTT{mqttClient: &fakeClient{token: fastErrorToken{err: errors.New("boom")}, open: true}}
	start := time.Now()
	am.publish(map[string]string{"aquarea/test/state/value": "on"})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("publish() took %v on a fast-completing token, want < 1s", elapsed)
	}
}

// TestPublishSkipsWaitWhenConnectionClosed checks the IsConnectionOpen guard:
// with no open connection the (never completing) token must not be waited on.
func TestPublishSkipsWaitWhenConnectionClosed(t *testing.T) {
	am := &aquareaMQTT{mqttClient: &fakeClient{token: stuckToken{}, open: false}}
	start := time.Now()
	am.publish(map[string]string{"aquarea/test/state/value": "on"})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("publish() took %v with connection closed, want < 1s", elapsed)
	}
}

// fakeMessage implements the paho Message interface for handleSubscription.
type fakeMessage struct {
	topic   string
	payload []byte
}

func (m fakeMessage) Duplicate() bool   { return false }
func (m fakeMessage) Qos() byte         { return 0 }
func (m fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Topic() string     { return m.topic }
func (m fakeMessage) MessageID() uint16 { return 0 }
func (m fakeMessage) Payload() []byte   { return m.payload }
func (m fakeMessage) Ack()              {}

// TestHandleSubscriptionForwardsCommand checks the normal path: a set command
// is forwarded to the aquarea side unchanged.
func TestHandleSubscriptionForwardsCommand(t *testing.T) {
	ch := make(chan aquareaCommand, 1)
	am := &aquareaMQTT{commandChannel: ch}
	am.handleSubscription(nil, fakeMessage{topic: "aquarea/dev1/settings/Operation/set", payload: []byte("Power: Off")})
	select {
	case cmd := <-ch:
		if cmd.deviceID != "dev1" || cmd.setting != "Operation" || cmd.value != "Power: Off" {
			t.Fatalf("unexpected command: %+v", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("set command was not forwarded")
	}
}

// TestHandleSubscriptionDropsWhenQueueFull is the regression guard for the
// drop path: with the command queue full, handleSubscription must return
// immediately (dropping the command) instead of blocking - it runs on
// paho's router goroutine, where a block wedges all message dispatch.
func TestHandleSubscriptionDropsWhenQueueFull(t *testing.T) {
	ch := make(chan aquareaCommand, 2)
	ch <- aquareaCommand{deviceID: "a"}
	ch <- aquareaCommand{deviceID: "b"} // queue now full
	am := &aquareaMQTT{commandChannel: ch}

	done := make(chan struct{})
	go func() {
		am.handleSubscription(nil, fakeMessage{topic: "aquarea/dev1/settings/Operation/set", payload: []byte("x")})
		close(done)
	}()
	select {
	case <-done:
		// returned - the send was non-blocking, as required
	case <-time.After(5 * time.Second):
		t.Fatal("handleSubscription blocked on a full command queue (paho router wedge regression)")
	}
	if len(ch) != 2 {
		t.Fatalf("queue length = %d, want 2 (the dropped command must not be enqueued)", len(ch))
	}
}
