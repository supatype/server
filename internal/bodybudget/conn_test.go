package bodybudget

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// bufferedConn records the receive buffer it was given.
type bufferedConn struct {
	net.Conn
	size atomic.Int64
}

func (c *bufferedConn) SetReadBuffer(n int) error {
	c.size.Store(int64(n))
	return nil
}

func TestAConnectionIsHeldBackOnlyWhileItsBodyIsNotTakenIn(t *testing.T) {
	b := New(Limits{Shares: Shares{Size: 4 << 20, PerProject: 4 << 20, PerUser: 1 << 20}, Largest: 1 << 20, MaxWaiting: 4})
	first, second := &bufferedConn{}, &bufferedConn{}

	held, ref := b.Take(KeepConn(context.Background(), first), Ask{User: "a", Length: 1 << 20, Until: time.Now()})
	require.Nil(t, ref)
	defer held.Release()
	require.Zero(t, first.size.Load(), "a body with room comes at full speed")

	_, ref = b.Take(KeepConn(context.Background(), second), Ask{User: "a", Length: 1 << 20, Until: time.Now().Add(10 * time.Millisecond)})
	require.NotNil(t, ref)
	require.EqualValues(t, unreadBuffer, second.size.Load(), "one that waits unread does not fill the kernel's buffers")
}

func TestARefusedBodyIsDroppedThroughASmallBuffer(t *testing.T) {
	c := &bufferedConn{}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
	Refuse(httptest.NewRecorder(), r.WithContext(KeepConn(r.Context(), c)), func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) })
	require.EqualValues(t, unreadBuffer, c.size.Load())

	c = &bufferedConn{}
	b := New(Limits{Largest: 1 << 20})
	require.True(t, b.Drop(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")).WithContext(KeepConn(r.Context(), c)), &strings.Builder{}, 10))
	require.EqualValues(t, unreadBuffer, c.size.Load())
}

func TestTheConnectionUnderTLSIsTheOneHeldBack(t *testing.T) {
	c := &bufferedConn{}
	HoldBack(KeepConn(context.Background(), tls.Server(c, &tls.Config{MinVersion: tls.VersionTLS12})))
	require.EqualValues(t, unreadBuffer, c.size.Load())
	HoldBack(context.Background()) // a server without KeepConn has nothing to hold back
}

// A client that was told it may send more than the smaller buffer takes would send what was lost again only
// after seconds, so this uses real connections.
func TestABodyThatWaitedUnreadComesInTime(t *testing.T) {
	const waiting = 12
	b := New(Limits{Shares: Shares{Size: 4 << 20, PerProject: 4 << 20, PerUser: 4 << 20}, Largest: 1 << 20, MaxWaiting: waiting, Grace: 500 * time.Millisecond, Rate: 2 << 20})
	first := mustTake(t, b, Ask{User: "a", Length: 3 << 20})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		share, ref := b.Take(r.Context(), Ask{User: "a", Length: r.ContentLength, Until: time.Now().Add(10 * time.Second)})
		if ref != nil {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		defer share.Release()
		if _, err := share.Read(w, r); err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	srv.Config.ConnContext = KeepConn
	srv.Start()
	defer srv.Close()

	var calls sync.WaitGroup
	for range waiting {
		calls.Go(func() {
			resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(make([]byte, 1<<20)))
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want the body read in time", resp.StatusCode)
			}
		})
	}
	eventually(t, "all wait", func() bool { return waitingNow(b.bytes) == waiting })
	time.Sleep(2 * time.Second) // for the client to send all it may, and to wait longer each time it sends again
	first.Release()
	calls.Wait()
}
