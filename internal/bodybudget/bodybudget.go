// Package bodybudget bounds the memory a process spends on request bodies it holds. Room is found before a
// body is read, so a flood of large requests waits, or is refused, while it is still in the network and not
// once it is on the heap.
package bodybudget

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// tinyBody is a request that takes no part of the budget: it weighs no more than the buffers of the
	// connection it comes on, and nothing others do may hold it up.
	tinyBody = 8 << 10
	// smallBody is a request that is never held up by large ones: most calls are far under it.
	smallBody = 64 << 10
	// smallPart is the part of the budget, one in so many, that large bodies may not use.
	smallPart = 4
	// entryWeight is what one value of a JSON body costs in memory, over its own bytes, once the body has
	// been taken apart. A MiB of tiny values takes 30 MiB that way.
	entryWeight = 64
	// dropTimeout is how long a refused body is read and dropped for.
	dropTimeout = time.Second
)

// Limits are the sizes of a budget.
type Limits struct {
	// Shares are for the bodies as they are sent.
	Shares
	// Values are for what the values of JSON bodies take on top, once taken apart. A body that would take
	// more than a user's part counts as that part, so it is served, alone.
	Values Shares
	// Largest is the most one body may weigh, and what a body of unknown length is counted as.
	Largest int64
	// MaxWaiting is how many bodies of one size may wait for room. An unread one still takes up to 128 KiB
	// of the container's memory in the connection's receive buffer.
	MaxWaiting int
	// MaxWaitingOfProject is how many of those one project's users may have. Zero is all of them.
	MaxWaitingOfProject int
	// Grace and Rate are how long a body may take to arrive once it has its room: Grace, and a second for
	// every Rate bytes. A client that sends slowly, or nothing, cannot sit on its room.
	Grace time.Duration
	Rate  int64
}

// Budget hands out shares of its size.
type Budget struct {
	limits        Limits
	bytes, values *pool
}

// New is an empty budget. A user or a project may always hold one body of the largest size.
func New(l Limits) *Budget {
	withSmall := l.Largest*smallPart/(smallPart-1) + 1
	l.Size, l.PerProject, l.PerUser = max(l.Size, withSmall), max(l.PerProject, withSmall), max(l.PerUser, l.Largest)
	l.Values.PerProject = max(l.Values.PerProject, l.Values.PerUser)
	l.Values.Size = max(l.Values.Size, l.Values.PerProject)
	if l.MaxWaitingOfProject < 1 {
		l.MaxWaitingOfProject = l.MaxWaiting
	}
	return &Budget{limits: l, bytes: newPool(l.Shares, l), values: newPool(l.Values, l)}
}

// Limits are the sizes in force.
func (b *Budget) Limits() Limits { return b.limits }

// Ask is a request asking for room.
type Ask struct {
	Project, User string
	// Length is the body's stated length, negative when it has none.
	Length int64
	// Until is when to stop waiting for room. The zero time asks for no wait.
	Until time.Time
}

// Share is a request's part of the budget. Release gives it back, once however often it is called.
type Share struct {
	budget *Budget
	ask    Ask
	// bytes and values are what it holds of the two pools. Nothing is held of one with no bytes.
	bytes, values hold
	once          sync.Once
}

// Take finds room for a body, waiting for it if it must.
func (b *Budget) Take(ctx context.Context, ask Ask) (*Share, *Refusal) {
	s := &Share{budget: b, ask: ask}
	if ask.Length >= 0 && ask.Length <= tinyBody {
		return s, nil
	}
	n := ask.Length
	if n < 0 {
		n = b.limits.Largest
	}
	h := s.holdOf(n, n > smallBody)
	if ref := b.bytes.take(ctx, h, ask.Until); ref != nil {
		return nil, ref
	}
	s.bytes = h
	return s, nil
}

func (s *Share) holdOf(n int64, large bool) hold {
	return hold{user: holder{project: s.ask.Project, user: s.ask.User}, project: holder{project: s.ask.Project}, bytes: n, large: large}
}

// Release gives the share back.
func (s *Share) Release() {
	s.once.Do(func() {
		if s.values.bytes > 0 {
			s.budget.values.give(s.values)
		}
		if s.bytes.bytes > 0 {
			s.budget.bytes.give(s.bytes)
		}
	})
}

// ErrTooLarge is a body over the largest the budget takes.
var ErrTooLarge = errors.New("bodybudget: the body is too large")

// Read reads the request's body whole, and makes the share what it turned out to weigh. The body has a limit
// on how long it may take to arrive. The HTTP server lifts it at the body's end, when it goes on to watch for a
// client that hangs up. A connection that takes no deadline has none.
func (s *Share) Read(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	defer func() { _ = r.Body.Close() }()
	most := s.budget.limits.Largest
	if r.ContentLength > most {
		return nil, ErrTooLarge
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.budget.limits.arrival(r.ContentLength)))
	if r.ContentLength >= 0 {
		body := make([]byte, r.ContentLength)
		_, err := io.ReadFull(r.Body, body)
		return body, err
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	n := int64(len(body))
	if n > most {
		return nil, ErrTooLarge
	}
	was := s.bytes
	s.bytes = s.holdOf(n, n > smallBody)
	s.budget.bytes.shrink(was, s.bytes)
	return body, err
}

// arrival is how long a body of n bytes may take to arrive.
func (l Limits) arrival(n int64) time.Duration {
	if n < 0 {
		n = l.Largest
	}
	return l.Grace + time.Duration(float64(n)/float64(max(l.Rate, 1))*float64(time.Second))
}

// Weigh finds room for what a JSON body will take once it is taken apart, over its own bytes: many small
// values take many times their length. It waits as Take does, until the same time. Holding the bytes while it
// waits is safe, because nobody who has room for values waits for bytes.
func (s *Share) Weigh(ctx context.Context, body []byte) *Refusal {
	if int64(len(body))*entryWeight <= smallBody {
		return nil
	}
	n := min(entryWeight*entries(body), s.budget.limits.Values.PerUser)
	if n <= smallBody {
		return nil
	}
	h := s.holdOf(n, false)
	if ref := s.budget.values.take(ctx, h, s.ask.Until); ref != nil {
		return ref
	}
	s.values = h
	return nil
}

// entries is how many values JSON text holds, give or take one for each object and array.
func entries(body []byte) (n int64) {
	inString := false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString && (c == ',' || c == '{' || c == '['):
			n++
		}
	}
	return n
}

// Drop reads the request's body into to, which keeps what it wants of it, for as long as a body may take to
// arrive. It reports whether the whole of it came, and was at most bytes long.
func (b *Budget) Drop(w http.ResponseWriter, r *http.Request, to io.Writer, most int64) bool {
	HoldBack(r.Context())
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(b.limits.arrival(most)))
	n, err := io.Copy(to, io.LimitReader(r.Body, most+1))
	return err == nil && n <= most
}

// Refuse sends the answer refuse writes to a request whose body there is no room for, and then drops the
// body as it arrives, until the client has seen the answer and closes. What nobody reads stays in the
// connection's receive buffer, which counts as this container's memory, and the HTTP server keeps the
// connection half a second longer: in a flood those buffers are more than the budget itself. Saying that the
// connection closes also keeps the server from waiting for the body before it sends the answer.
//
// The answer states its length, so it is whole as soon as it is sent. Without one it would end only after
// the body is dropped, and a proxy that is still sending the body by then (Kong) passes it on cut short.
func Refuse(w http.ResponseWriter, r *http.Request, refuse func(http.ResponseWriter)) {
	HoldBack(r.Context())
	conn := http.NewResponseController(w)
	answer := heldAnswer{ResponseWriter: w, status: http.StatusOK}
	refuse(&answer)
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Length", strconv.Itoa(answer.body.Len()))
	w.WriteHeader(answer.status)
	_, _ = w.Write(answer.body.Bytes()) // whoever has gone does not read it
	_ = conn.Flush()
	_ = conn.SetReadDeadline(time.Now().Add(dropTimeout))
	_, _ = io.Copy(io.Discard, r.Body) // whatever ends it, the call has its answer
}

// heldAnswer keeps an answer until its length is known.
type heldAnswer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (h *heldAnswer) WriteHeader(status int) { h.status = status }

func (h *heldAnswer) Write(p []byte) (int, error) { return h.body.Write(p) }
