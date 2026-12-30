package bodybudget

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const mib = 1 << 20

func fourMiB() *Budget {
	return New(Limits{Size: 4 * mib, PerUser: 2 * mib, PerProject: 3 * mib, Largest: mib})
}

func mustTake(t *testing.T, b *Budget, project, user string, n int64) *Share {
	t.Helper()
	s, ref := b.Take(project, user, n)
	if ref != nil {
		t.Fatalf("%s/%s refused %d bytes: %+v", project, user, n, ref)
	}
	return s
}

func refusedFor(t *testing.T, b *Budget, project, user string, n int64, want Refusal) {
	t.Helper()
	if _, ref := b.Take(project, user, n); ref == nil || *ref != want {
		t.Errorf("%s/%s asking %d: %+v, want %+v", project, user, n, ref, want)
	}
}

func assertNothingHeld(t *testing.T, b *Budget) {
	t.Helper()
	if len(b.held) != 0 {
		t.Errorf("held after everything was given back: %v", b.held)
	}
}

func TestEachLimitRefusesWithItsOwnNumber(t *testing.T) {
	b := New(Limits{Size: 4 * mib, PerUser: 2 * mib, PerProject: 4 * mib, Largest: mib})
	// A budget of one project names none, and its use is not counted twice.
	for _, user := range []string{"a", "b", "c"} {
		defer mustTake(t, b, "", user, mib).Release()
	}
	b = fourMiB()
	shares := []*Share{mustTake(t, b, "p", "a", mib), mustTake(t, b, "p", "a", mib)}
	refusedFor(t, b, "p", "a", 1, Refusal{OwnShare: true, Limit: 2 * mib})
	shares = append(shares, mustTake(t, b, "p", "b", mib/4))
	refusedFor(t, b, "p", "c", mib, Refusal{Limit: 3 * mib})
	refusedFor(t, b, "q", "a", mib, Refusal{Limit: 4 * mib})
	for _, s := range shares {
		s.Release()
		s.Release()
	}
	assertNothingHeld(t, b)
}

func TestLargeBodiesLeaveRoomForSmallOnes(t *testing.T) {
	for name, l := range map[string]Limits{
		"of the whole":     {Size: 4 * mib, PerUser: 2 * mib, PerProject: 8 * mib, Largest: mib},
		"of the project's": {Size: 8 * mib, PerUser: 2 * mib, PerProject: 4 * mib, Largest: mib},
	} {
		t.Run(name, func(t *testing.T) {
			b := New(l)
			for _, user := range []string{"a", "b", "c"} {
				mustTake(t, b, "p", user, mib)
			}
			refusedFor(t, b, "p", "d", smallBody+1, Refusal{Limit: 4 * mib})
			for range mib / smallBody {
				mustTake(t, b, "p", "e", smallBody)
			}
			refusedFor(t, b, "p", "f", smallBody, Refusal{Limit: 4 * mib})
		})
	}
}

func TestABudgetAlwaysHasRoomForOneLargestBody(t *testing.T) {
	b := New(Limits{Size: 10, PerUser: 1, PerProject: 1, Largest: mib})
	mustTake(t, b, "p", "a", mib).Release()
	if l := b.Limits(); l.PerUser != mib || l.PerProject <= mib || l.Size <= mib {
		t.Errorf("limits = %+v", l)
	}
}

// bodyOf is a request with a body, of a stated length or not.
func bodyOf(body string, length int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.ContentLength = length
	return r
}

func TestAnUnknownLengthCountsAsTheLargestUntilTheBodyIsRead(t *testing.T) {
	b := fourMiB()
	s := mustTake(t, b, "p", "a", -1)
	if b.held[everybody].all != mib || b.held[everybody].large != mib {
		t.Fatalf("used %d before the body is read, want the largest", b.held[everybody].all)
	}
	if got, err := s.Read(httptest.NewRecorder(), bodyOf("hello", -1)); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
	if b.held[everybody].all != 5 || b.held[everybody].large != 0 {
		t.Errorf("used %d and %d large after a body of 5 bytes", b.held[everybody].all, b.held[everybody].large)
	}
	s.Release()
	assertNothingHeld(t, b)
}

func TestABodyThatIsNotWhatItSaidIsAnError(t *testing.T) {
	b := fourMiB()
	for name, c := range map[string]struct {
		body   string
		length int64
		large  bool
	}{
		"cut short":          {"half", 8, false},
		"stated too large":   {"x", mib + 1, true},
		"unstated too large": {strings.Repeat("x", mib+1), -1, true},
	} {
		s := mustTake(t, b, "p", "a", 1)
		if _, err := s.Read(httptest.NewRecorder(), bodyOf(c.body, c.length)); err == nil || errors.Is(err, ErrTooLarge) != c.large {
			t.Errorf("%s: %v", name, err)
		}
		s.Release()
	}
	assertNothingHeld(t, b)
}

// A body of many small values takes many times its length once it is taken apart, so it counts for that, and
// one that would count for more than a user may hold has the user's share to itself.
func TestABodyCountsForWhatItsValuesTake(t *testing.T) {
	b := New(Limits{Size: 8 * mib, PerUser: 2 * mib, PerProject: 4 * mib, Largest: mib})
	text := []byte(`{"a":"` + strings.Repeat(`,{[\\\"`, 100<<10) + `"}`)
	s := mustTake(t, b, "p", "a", int64(len(text)))
	if ref := s.Weigh(text); ref != nil || b.held[everybody].all != int64(len(text))+64 {
		t.Errorf("one long text counts for %d of %d bytes, %+v", b.held[everybody].all, len(text), ref)
	}
	s.Release()
	dense := []byte("[" + strings.Repeat("{},", 100<<10) + "{}]")
	s = mustTake(t, b, "p", "a", int64(len(dense)))
	if ref := s.Weigh(dense); ref != nil || b.held[everybody].all != 2*mib {
		t.Errorf("a dense body counts for %d, %+v, want the user's share", b.held[everybody].all, ref)
	}
	refusedFor(t, b, "p", "a", 1, Refusal{OwnShare: true, Limit: 2 * mib})
	other := mustTake(t, b, "p", "b", int64(len(dense)))
	if ref := other.Weigh(dense); ref == nil || *ref != (Refusal{Limit: 4 * mib}) {
		t.Errorf("a second dense body beside it: %+v", ref)
	}
	other.Release()
	s.Release()
	assertNothingHeld(t, b)
}

func TestManyAtOnceNeverPassTheSize(t *testing.T) {
	b := fourMiB()
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			s, ref := b.Take("p", string(rune('a'+i%7)), 300<<10)
			if ref != nil {
				return
			}
			body, _ := s.Read(httptest.NewRecorder(), bodyOf(strings.Repeat("[", 2<<10), -1))
			_ = s.Weigh(body)
			s.Release()
		})
	}
	wg.Wait()
	assertNothingHeld(t, b)
}

// A client that takes a share and then sends nothing loses it, and the connection of one that sent its body
// in time stays readable for as long as the call takes.
func TestABodyMustArriveInTime(t *testing.T) {
	defer func(was time.Duration) { readTimeout = was }(readTimeout)
	readTimeout = 100 * time.Millisecond
	b := fourMiB()
	readErr, gone := make(chan error, 1), make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, _ := b.Take("p", "a", r.ContentLength)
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
		Refuse(w, r, func() { w.WriteHeader(http.StatusTooManyRequests); _, _ = w.Write([]byte("no")) })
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
		answer := make([]byte, 12)
		if _, err := io.ReadFull(conn, answer); err != nil || string(answer) != "HTTP/1.1 429" {
			t.Fatalf("%d bytes: answer %q, %v, before the body was sent", size, answer, err)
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
