package bodybudget

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const mib = 1 << 20

// budget has room for 4 MiB, with no part of it kept from anybody but by its shares.
func budget(mutate ...func(*Limits)) *Budget {
	l := Limits{Shares: Shares{Size: 4 * mib, PerProject: 3 * mib, PerUser: 2 * mib}, Values: Shares{PerUser: 2 * mib}, Largest: mib, MaxWaiting: 32, Grace: time.Minute}
	for _, m := range mutate {
		m(&l)
	}
	return New(l)
}

func ask(project, user string, n int64) Ask { return Ask{Project: project, User: user, Length: n} }

// patient is an ask that waits longer than any test.
func patient(project, user string, n int64) Ask {
	a := ask(project, user, n)
	a.Until = time.Now().Add(time.Minute)
	return a
}

func mustTake(t *testing.T, b *Budget, a Ask) *Share {
	t.Helper()
	s, ref := b.Take(t.Context(), a)
	if ref != nil {
		t.Fatalf("%+v refused: %+v", a, ref)
	}
	return s
}

func refusedFor(t *testing.T, b *Budget, a Ask, want Refusal) {
	t.Helper()
	if _, ref := b.Take(t.Context(), a); ref == nil || *ref != want {
		t.Errorf("%+v: %+v, want %+v", a, ref, want)
	}
}

func (p *pool) state() (held, waiting int, all, large int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.held), p.small.waiting + p.large.waiting, p.held[everybody].all, p.held[everybody].large
}

func waitingNow(p *pool) int { _, n, _, _ := p.state(); return n }

func assertEmpty(t *testing.T, b *Budget) {
	t.Helper()
	for name, p := range map[string]*pool{"bytes": b.bytes, "values": b.values} {
		if held, waiting, _, _ := p.state(); held+waiting+len(p.small.turns)+len(p.large.turns) != 0 {
			t.Errorf("%s: %d holders and %d waiting left behind", name, held, waiting)
		}
	}
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

// bodyOf is a request with a body, of a stated length or not.
func bodyOf(body string, length int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.ContentLength = length
	return r
}

// A client that takes a share and then sends nothing loses it, and the connection of one that sent its body
// in time stays readable for as long as the call takes.
func TestABodyMustArriveInTime(t *testing.T) {
	const readTimeout = 100 * time.Millisecond
	b := budget(func(l *Limits) { l.Grace, l.Rate = readTimeout, 1<<40 })
	readErr, gone := make(chan error, 1), make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, _ := b.Take(r.Context(), ask("p", "a", r.ContentLength))
		defer s.Release()
		_, err := s.Read(w, r)
		readErr <- err
		select {
		case <-r.Context().Done():
			gone <- true
		case <-time.After(3 * readTimeout):
			gone <- false
		}
	}))
	defer srv.Close()
	if resp, err := http.Post(srv.URL, "text/plain", strings.NewReader("in time")); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	if err := <-readErr; err != nil || <-gone {
		t.Errorf("a body in time: read %v, or its call was cut off", err)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nonly this"))
	select {
	case err := <-readErr:
		if err == nil {
			t.Error("a body that never came was read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a body that never came is still waited for")
	}
	<-gone
}

// A refused body must not stay in the connection's buffer: that is this container's memory too.
func TestARefusedBodyIsReadAndDropped(t *testing.T) {
	left := make(chan int64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &countedBody{ReadCloser: r.Body}
		r.Body = body
		Refuse(w, r, func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests); _, _ = io.WriteString(w, "no") })
		left <- r.ContentLength - body.n
	}))
	defer srv.Close()
	for _, size := range []int{100 << 10, mib} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
		// The answer must end without waiting for the body: a proxy that is still sending cuts off one that does not.
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%d bytes: %v before the body was sent", size, err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(dropTimeout / 2))
		if got, err := io.ReadAll(resp.Body); err != nil || string(got) != "no" || resp.ContentLength != 2 || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%d bytes: answer %d %q of %d, %v, before the body was sent", size, resp.StatusCode, got, resp.ContentLength, err)
		}
		_, _ = conn.Write(make([]byte, size))
		if n := <-left; n != 0 {
			t.Errorf("%d of %d bytes were left unread", n, size)
		}
		_ = conn.Close()
	}
}

type countedBody struct {
	io.ReadCloser
	n int64
}

func (c *countedBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}

func TestADroppedBodyPassesByWhole(t *testing.T) {
	b := budget()
	for n, whole := range map[int]bool{100: true, 101: false} {
		var seen strings.Builder
		if got := b.Drop(httptest.NewRecorder(), bodyOf(strings.Repeat("x", n), int64(n)), &seen, 100); got != whole {
			t.Errorf("%d bytes of at most 100: whole %v", n, got)
		}
	}
}
