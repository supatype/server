package keyspace

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/supatype/server/internal/testutil"
)

// messageFake is a connected client that hears one message and says what it was asked to listen on.
type messageFake struct {
	connectedFake
	channel string
}

func (m *messageFake) SubscribeMessages(_ context.Context, channel string, onSubscribed func(), onMessage func(string)) error {
	m.channel = channel
	onSubscribed()
	onMessage("payload")
	return nil
}

// With no keyspace there is nothing to listen to, and nothing is called back.
func TestUnavailableClientSubscribeMessagesAndClose(t *testing.T) {
	c := Unavailable()
	called := false
	err := c.SubscribeMessages(context.Background(), "ch", func() { called = true }, func(string) { called = true })
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("SubscribeMessages: %v, want ErrUnavailable", err)
	}
	if called {
		t.Error("a callback ran for a subscription that was never made")
	}
	c.Close()
}

// The redialing client answers ErrNotConnected until its dial succeeds, and is the connection's after.
func TestRedialingSubscribeMessages(t *testing.T) {
	live := &messageFake{}
	g := &gatedDialer{live: live}
	r := newRedialing(g.dial, time.Millisecond, time.Millisecond, func() {})
	t.Cleanup(r.Close)

	if err := r.SubscribeMessages(context.Background(), "ch", func() {}, func(string) {}); !errors.Is(err, ErrNotConnected) {
		t.Errorf("SubscribeMessages before connecting = %v, want ErrNotConnected", err)
	}

	g.open.Store(true)
	testutil.Eventually(t, "the redial to connect", r.Available)
	var subscribed bool
	var got string
	if err := r.SubscribeMessages(context.Background(), "ch", func() { subscribed = true }, func(p string) { got = p }); err != nil {
		t.Fatalf("SubscribeMessages once connected = %v", err)
	}
	if !subscribed || got != "payload" || live.channel != "ch" {
		t.Errorf("subscribed=%v payload=%q channel=%q, want the live client's subscription passed through", subscribed, got, live.channel)
	}
}

// A first dial that fails is reported once, and the client that comes with the error keeps trying and
// answers as not connected until it gets through.
func TestDialReportsAFailedFirstDialAndHandsBackARedialingClient(t *testing.T) {
	c, err := Dial("127.0.0.1:1", Auth{Keys: LayoutScoped})
	if err == nil {
		t.Fatal("a dial to an address nothing answers on reported no error")
	}
	t.Cleanup(c.Close)
	if c.Available() {
		t.Error("a client whose dial failed is available")
	}
	if _, err := c.GetBytes(context.Background(), "k"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("GetBytes = %v, want ErrNotConnected", err)
	}
	if c.Layout() != LayoutScoped {
		t.Errorf("Layout = %v, want the login's layout", c.Layout())
	}
}

// The layout a connection names its keys in is the one its login was given.
func TestAConnectionReportsItsLoginsLayout(t *testing.T) {
	for _, layout := range []KeyLayout{LayoutLegacy, LayoutScoped} {
		if got := (&conn{keys: layout}).Layout(); got != layout {
			t.Errorf("Layout = %v, want %v", got, layout)
		}
	}
}

// A first dial that succeeds is the connection itself, with nothing to announce later.
func TestDialWithReturnsTheConnectionWhenTheFirstDialWorks(t *testing.T) {
	live := &connectedFake{}
	c, err := dialWith(func() (Client, error) { return live, nil }, LayoutScoped, time.Hour, time.Hour, func() { t.Error("announced a connection nobody was waiting for") })
	if err != nil || c != Client(live) {
		t.Fatalf("got %v, %v; want the live client and no error", c, err)
	}
}

// Once a refused dial gets through, the client is the connection and says so, naming the address.
func TestARedialThatGetsThroughIsAnnouncedWithItsAddress(t *testing.T) {
	g := &gatedDialer{live: &connectedFake{}}
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	announce := announceConnected("10.0.0.7:6379")
	done := make(chan struct{})
	c, err := dialWith(g.dial, LayoutScoped, time.Millisecond, time.Millisecond, func() { announce(); close(done) })
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("first dial error = %v, want the refusal", err)
	}
	t.Cleanup(c.Close)
	g.open.Store(true)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the redial never connected")
	}
	entry := hook.LastEntry()
	if entry == nil || entry.Data["addr"] != "10.0.0.7:6379" || entry.Level != logrus.InfoLevel {
		t.Errorf("logged %+v, want one info line naming the address", entry)
	}
}
