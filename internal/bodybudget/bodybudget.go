// Package bodybudget bounds the memory a process spends on request bodies it holds. A share is taken
// before a body is read, so a flood of large requests is refused while it is still in the network and not
// once it is on the heap.
package bodybudget

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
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

// readTimeout is how long a body may take to arrive once its share is taken, so a client that sends slowly
// cannot sit on it. A variable for the test.
var readTimeout = 10 * time.Second

// Limits are the sizes of a budget, in bytes.
type Limits struct {
	// Size is all of it.
	Size int64
	// PerUser is the most one user may hold, and PerProject the most one project's users may.
	PerUser, PerProject int64
	// Largest is the most one body may weigh, and what a body of unknown length is counted as.
	Largest int64
}

// Budget hands out shares of its size.
type Budget struct {
	limits Limits

	mu sync.Mutex
	// held is what each user, each project and everybody together hold. Only those with a share are in it.
	held map[holder]use
}

// holder is a user of a project, or the project itself when user is empty, or everybody.
type holder struct {
	project, user string
	everybody     bool
}

var everybody = holder{everybody: true}

// use is what a holder's shares weigh: all of them, and those of the bodies that are not small.
type use struct{ all, large int64 }

// fits reports whether n more bytes keep the holder within limit, of which large bodies may not use the last
// part.
func (u use) fits(n int64, large bool, limit int64) bool {
	return u.all+n <= limit && (!large || u.large+n <= limit-limit/smallPart)
}

// New is an empty budget. A user or a project may always hold one body of the largest size.
func New(l Limits) *Budget {
	withSmall := l.Largest*smallPart/(smallPart-1) + 1
	l.Size, l.PerProject, l.PerUser = max(l.Size, withSmall), max(l.PerProject, withSmall), max(l.PerUser, l.Largest)
	return &Budget{limits: l, held: map[holder]use{}}
}

// Limits are the sizes in force.
func (b *Budget) Limits() Limits { return b.limits }

// Refusal says which limit a request ran into, and its size.
type Refusal struct {
	// OwnShare is true when the user's own share decided it.
	OwnShare bool
	Limit    int64
}

// Share is a request's part of the budget. Release gives it back, once however often it is called.
type Share struct {
	budget        *Budget
	user, project holder
	bytes         int64
	large         bool
	once          sync.Once
}

// Take reserves length bytes for a user of a project. A negative length is an unknown one.
func (b *Budget) Take(project, user string, length int64) (*Share, *Refusal) {
	if length < 0 {
		length = b.limits.Largest
	}
	s := &Share{budget: b, user: holder{project: project, user: user}, project: holder{project: project}, bytes: length, large: length > smallBody}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ref := b.roomLocked(s, length); ref != nil {
		return nil, ref
	}
	b.addLocked(s, length)
	return s, nil
}

// roomLocked is why n more bytes for s do not fit, or nil when they do.
func (b *Budget) roomLocked(s *Share, n int64) *Refusal {
	switch {
	case b.held[s.user].all+n > b.limits.PerUser:
		return &Refusal{OwnShare: true, Limit: b.limits.PerUser}
	case !b.held[s.project].fits(n, s.large, b.limits.PerProject):
		return &Refusal{Limit: b.limits.PerProject}
	case !b.held[everybody].fits(n, s.large, b.limits.Size):
		return &Refusal{Limit: b.limits.Size}
	}
	return nil
}

func (b *Budget) addLocked(s *Share, n int64) {
	for _, h := range []holder{s.user, s.project, everybody} {
		u := b.held[h]
		u.all += n
		if s.large {
			u.large += n
		}
		if b.held[h] = u; u == (use{}) {
			delete(b.held, h)
		}
	}
}

// Release gives the share back.
func (s *Share) Release() {
	s.once.Do(func() {
		s.budget.mu.Lock()
		defer s.budget.mu.Unlock()
		s.budget.addLocked(s, -s.bytes)
	})
}

// ErrTooLarge is a body over the largest the budget takes.
var ErrTooLarge = errors.New("bodybudget: the body is too large")

// Read reads the request's body whole, and makes the share what it turned out to weigh. The body has a limit
// on how long it may take to arrive. The HTTP server lifts it at the body's end, when it goes on to watch for a
// client that hangs up. A connection that takes no deadline has none.
func (s *Share) Read(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(readTimeout))
	defer func() { _ = r.Body.Close() }()
	most := s.budget.limits.Largest
	if r.ContentLength > most {
		return nil, ErrTooLarge
	}
	if r.ContentLength >= 0 {
		body := make([]byte, r.ContentLength)
		_, err := io.ReadFull(r.Body, body)
		return body, err
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	if int64(len(body)) > most {
		return nil, ErrTooLarge
	}
	s.become(int64(len(body)))
	return body, err
}

// Weigh counts what a JSON body will take once it is taken apart: many small values take many times their
// length. A body of more than a user's whole share is counted as that share, so it is served, alone.
func (s *Share) Weigh(body []byte) *Refusal {
	weight := min(int64(len(body))+entryWeight*entries(body), s.budget.limits.PerUser)
	if weight <= smallBody {
		return nil
	}
	return s.become(weight)
}

// become makes the share n bytes. It fails, and changes nothing, when it would grow and there is no room.
func (s *Share) become(n int64) *Refusal {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	was, wasLarge := s.bytes, s.large
	b.addLocked(s, -was)
	s.large = n > smallBody
	ref := b.roomLocked(s, n)
	if ref != nil && n > was {
		n, s.large = was, wasLarge
	} else {
		ref = nil
	}
	s.bytes = n
	b.addLocked(s, n)
	return ref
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

// Refuse sends the answer refuse writes to a request whose body there is no room for, and then drops the
// body as it arrives, until the client has seen the answer and closes. What nobody reads stays in the
// connection's receive buffer, which counts as this container's memory, and the HTTP server keeps the
// connection half a second longer: in a flood those buffers are more than the budget itself. Saying that the
// connection closes also keeps the server from waiting for the body before it sends the answer.
func Refuse(w http.ResponseWriter, r *http.Request, refuse func()) {
	conn := http.NewResponseController(w)
	w.Header().Set("Connection", "close")
	refuse()
	_ = conn.Flush()
	_ = conn.SetReadDeadline(time.Now().Add(dropTimeout))
	_, _ = io.Copy(io.Discard, r.Body) // whatever ends it, the call has its answer
}
