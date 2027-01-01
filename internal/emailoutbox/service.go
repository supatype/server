package emailoutbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/emailrender"
	"github.com/supatype/server/internal/mailsend"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// LeaderLock names the advisory lock that makes one replica the sender.
const LeaderLock = "supatype.emails.leader"

const (
	defaultTick      = time.Second
	defaultRetention = 30
	batch            = 20
)

// Designs is the email schema: its database and the published designs.
type Designs interface {
	Pool() (*pgxpool.Pool, error)
	Live(ctx context.Context, name string) (emaildesigns.Published, error)
}

// Account is how this server sends. With Off set it sends nothing and records each email with that
// reason.
type Account struct {
	Sender mailsend.Sender
	Off    string
}

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now, read on every use so a push is followed.
	Manifest func() *proxy.RouteManifest
	Designs  Designs
	Leader   schedules.Leader
	// Secret reads the variable an email's fixed recipient is kept in.
	Secret func(name string) (string, bool)
	// PictureURL is the public address of a stored picture.
	PictureURL emailrender.PictureURL
	// PerHour and RetentionDays apply where the plan sets no limit.
	PerHour, RetentionDays int
	// Now, Tick and Jitter are the clock, how often the queue is read and how a retry's wait is spread.
	// Zero values are the real ones.
	Now    func() time.Time
	Tick   time.Duration
	Jitter func(time.Duration) time.Duration
}

// Service is the email queue of one server process.
type Service struct {
	deps Deps
	log  *logrus.Entry

	mu      sync.Mutex
	account Account

	// Used by the one goroutine running Step.
	election  schedules.Election
	lastPrune time.Time
}

// New builds the service. It sends nothing until Run, and until UseAccount gives it an account.
func New(deps Deps) *Service {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Tick <= 0 {
		deps.Tick = defaultTick
	}
	if deps.Jitter == nil {
		deps.Jitter = outbound.Jittered
	}
	return &Service{
		deps: deps, log: logrus.WithField("component", "emailoutbox"),
		account: Account{Off: "this server has no mail account yet"}, election: schedules.Election{Leader: deps.Leader},
	}
}

// UseAccount sets the mail account, at start and on each reload of the settings.
func (s *Service) UseAccount(a Account) {
	s.mu.Lock()
	s.account = a
	s.mu.Unlock()
}

func (s *Service) currentAccount() Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}

func (s *Service) now() time.Time { return s.deps.Now().UTC() }

func (s *Service) store() (store, error) {
	pool, err := s.deps.Designs.Pool()
	return store{pool}, err
}

// Watching is the tables whose changes can send an email.
func (s *Service) Watching() proxy.Emails { return s.deps.Manifest().Emails }

// Ready reports whether emails can be queued.
func (s *Service) Ready() bool {
	_, err := s.store()
	return err == nil
}

// Fold queues the emails a batch of changes asks for. While the store is starting it holds the change
// log. Once the store cannot be used it lets the log go on, because holding it would stop every other
// reader of it, and says how many emails that cost.
func (s *Service) Fold(ctx context.Context, txns []changelog.WebhookTxn) error {
	seeds := seedsFor(s.Watching(), txns)
	if len(seeds) == 0 {
		return nil
	}
	st, err := s.store()
	if errors.Is(err, emaildesigns.ErrStarting) {
		return err
	}
	if err != nil {
		s.log.WithError(err).WithField("emails", len(seeds)).Error("emails were not queued and will not be sent")
		return nil
	}
	return st.insert(ctx, seeds, s.now())
}

// Run sends what is due until ctx ends.
func (s *Service) Run(ctx context.Context) {
	defer s.election.Resign()
	if s.deps.Leader == nil {
		return
	}
	tick := time.NewTicker(s.deps.Tick)
	defer tick.Stop()
	for {
		if err := s.Step(ctx); err != nil && ctx.Err() == nil {
			s.log.WithError(err).Warn("the email queue could not be worked through")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Step is one pass of the leader: delete old emails and deal with each one that is due.
func (s *Service) Step(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return nil // The designs say why, and there is nothing in the queue.
	}
	if leads, err := s.election.Lead(ctx); err != nil || !leads {
		return err
	}
	if err := s.prune(ctx, st); err != nil {
		return err
	}
	return s.send(ctx, st, s.currentAccount(), s.perHour())
}

// send deals with the emails that are due. Once the project is at its hourly limit, each one not tried
// yet is marked as waiting.
func (s *Service) send(ctx context.Context, st store, account Account, limit int) error {
	room, err := s.room(ctx, st, account, limit)
	if err != nil {
		return err
	}
	due, err := st.due(ctx, s.now(), batch, room <= 0)
	if err != nil {
		return err
	}
	for i := range due {
		e := &due[i]
		if ctx.Err() != nil {
			return nil
		}
		if room <= 0 && !e.pastLimits() {
			continue
		}
		// Each email can take a while, and the lock can be lost meanwhile.
		if leads, err := s.election.Lead(ctx); err != nil || !leads {
			return err
		}
		before := e.takesPlace()
		err := s.handle(ctx, st, e, account)
		if errors.Is(err, errChanged) {
			continue // A person asked for it meanwhile, so it is read again on the next pass.
		}
		if err != nil {
			return err
		}
		room += before - e.takesPlace()
	}
	if room > 0 {
		return nil
	}
	return st.wait(ctx, fmt.Sprintf("the project reached its limit of %d emails an hour. This one goes out by itself when there is room", limit))
}

// room is how many more emails the project may send now. One that is being retried takes its place
// already, or every email queued while a provider is down would go out at once when it is back.
func (s *Service) room(ctx context.Context, st store, account Account, limit int) (int, error) {
	if account.Off != "" || limit <= 0 {
		return math.MaxInt, nil
	}
	sent, retrying, err := st.used(ctx, s.now().Add(-time.Hour))
	return limit - sent - retrying, err
}

func (s *Service) prune(ctx context.Context, st store) error {
	now := s.now()
	if now.Sub(s.lastPrune) < time.Minute {
		return nil
	}
	s.lastPrune = now
	days := defaultRetention
	if s.deps.RetentionDays > 0 {
		days = s.deps.RetentionDays
	}
	if limits := s.deps.Manifest().Limits; limits != nil && limits.EmailDeliveryRetentionDays > 0 {
		days = limits.EmailDeliveryRetentionDays
	}
	return st.prune(ctx, now.AddDate(0, 0, -days))
}

// handle takes one due email to its next status. An error is the database's and leaves the email due.
func (s *Service) handle(ctx context.Context, st store, e *Email, account Account) error {
	if account.Off != "" {
		return s.record(ctx, st, e, account.Off)
	}
	if !e.pastLimits() {
		why, err := s.overDay(ctx, st, e)
		if err != nil {
			return err
		}
		if why != "" {
			return st.finish(ctx, e, ending{status: StatusHeld, reason: why, finished: s.now()})
		}
	}
	return s.attempt(ctx, st, e, account.Sender)
}

// record keeps an email that will not be sent, drawn so that a person can see what it would have been.
func (s *Service) record(ctx context.Context, st store, e *Email, off string) error {
	refused, err := s.prepare(ctx, st, e)
	if err != nil {
		return err
	}
	if refused != "" {
		off += ". It could not have been sent: " + refused
	}
	return st.finish(ctx, e, ending{status: StatusRecorded, reason: off, finished: s.now()})
}

// overDay says that an address already got an email as often as it may in a day, or "".
func (s *Service) overDay(ctx context.Context, st store, e *Email) (string, error) {
	_, decl, declared := s.deps.Manifest().EmailNamed(e.Name)
	if !declared {
		return "", nil // Refused, with its reason, when it is drawn. So is one with no address.
	}
	limit := decl.PerAddressPerDay
	if limit <= 0 && decl.To.Env == "" {
		limit = ToOnePersonPerDay
	}
	to, refused := s.address(decl, e)
	if refused != "" || limit <= 0 {
		return "", nil
	}
	n, err := st.usedBy(ctx, s.now().Add(-24*time.Hour), e.Name, to)
	if err != nil || n < limit {
		return "", err
	}
	return fmt.Sprintf("this address already got this email as often as it may in a day, which is %d", limit), nil
}

// roomAt is when a project can send again, or nil when it can now or when that depends on retries.
func (s *Service) roomAt(ctx context.Context, st store, hour Hour) (*time.Time, error) {
	places := hour.Limit - hour.Retrying
	if places <= 0 {
		return nil, nil
	}
	sent, err := st.nthNewestSent(ctx, s.now().Add(-time.Hour), places)
	if err != nil || sent == nil {
		return nil, err
	}
	room := sent.Add(time.Hour)
	return &room, nil
}

// Hour is where the project stands against its hourly limit, for a person to read.
func (s *Service) Hour(ctx context.Context) (Hour, error) {
	st, err := s.store()
	if err != nil {
		return Hour{}, err
	}
	hour := Hour{Limit: s.perHour()}
	if hour.Sent, hour.Retrying, err = st.used(ctx, s.now().Add(-time.Hour)); err != nil {
		return Hour{}, err
	}
	if hour.Waiting, err = st.waiting(ctx); err != nil {
		return Hour{}, err
	}
	hour.RoomAt, err = s.roomAt(ctx, st, hour)
	return hour, err
}

func (s *Service) perHour() int {
	if limits := s.deps.Manifest().Limits; limits != nil && limits.EmailsPerHour > 0 {
		return limits.EmailsPerHour
	}
	return s.deps.PerHour
}

func (s *Service) attempt(ctx context.Context, st store, e *Email, sender mailsend.Sender) error {
	// Before the attempt is counted, so a database that cannot be read does not use the attempts up.
	refused, err := s.prepare(ctx, st, e)
	if err != nil {
		return err
	}
	started := s.now()
	if err := st.claim(ctx, e, started); err != nil {
		return err
	}
	end := s.ending(e, s.deliver(ctx, e, sender, refused), started)
	// The email may have gone out, so writing that down does not stop with the server.
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.log.WithFields(logrus.Fields{"email": e.Name, "delivery": e.ID, "attempt": e.Attempts, "status": end.status}).Info("email handled")
	return st.finish(saving, e, end)
}

func (s *Service) deliver(ctx context.Context, e *Email, sender mailsend.Sender, refused string) mailsend.Result {
	if e.cycleAttempts > outbound.MaxAttempts {
		// Only an email whose last attempt ended with the server gets here.
		refused = "the server stopped while it was sending this, so it may have been sent"
	}
	if refused != "" {
		return mailsend.Result{Outcome: outbound.Final, Reason: refused}
	}
	return sender.Send(ctx, mailsend.Message{
		To: *e.Recipient, Subject: *e.Subject, HTML: *e.html, Text: *e.plain,
		// A new cycle is a new email: a person asked for it to be sent again.
		IdempotencyKey: fmt.Sprintf("%s:%d", e.ID, e.cycle),
	})
}

func (s *Service) ending(e *Email, result mailsend.Result, started time.Time) ending {
	end := ending{
		status: StatusFailed, reason: result.Reason, providerID: result.ProviderID,
		started: started, finished: s.now(),
	}
	switch {
	case result.Outcome == outbound.Delivered:
		end.status, end.reason = StatusSent, ""
	case result.Outcome == outbound.Retry && e.cycleAttempts < outbound.MaxAttempts:
		next := end.finished.Add(outbound.Backoff(e.cycleAttempts, result.RetryAfter, s.deps.Jitter))
		end.status, end.next = StatusRetrying, &next
	}
	return end
}

// prepare draws an email that is not drawn yet and keeps what it drew. refused is why it can never be
// sent, and an error is one that may pass.
func (s *Service) prepare(ctx context.Context, st store, e *Email) (refused string, err error) {
	if e.DesignVersion != nil {
		return "", st.written(ctx, e)
	}
	if refused, err = s.compose(ctx, e); err != nil || refused != "" {
		return refused, err
	}
	return "", st.keep(ctx, e)
}

// compose fills in who an email goes to and what it says, as prepare describes.
func (s *Service) compose(ctx context.Context, e *Email) (refused string, err error) {
	_, decl, ok := s.deps.Manifest().EmailNamed(e.Name)
	if !ok {
		return "the project no longer declares this email", nil
	}
	to, refused := s.address(decl, e)
	if refused != "" {
		return refused, nil
	}
	e.Recipient = &to
	design, err := s.deps.Designs.Live(ctx, e.Name)
	if errors.Is(err, emaildesigns.ErrNotPublished) {
		return err.Error(), nil
	}
	if err != nil {
		return "", err
	}
	return s.draw(e, decl, design), nil
}

// address is who an email goes to: the record's own address, kept when the email was queued, or the
// fixed one as it is set now. refused says why there is none.
func (s *Service) address(decl proxy.ModelEmail, e *Email) (to, refused string) {
	if decl.To.Env == "" {
		if e.Recipient == nil || *e.Recipient == "" {
			return "", "the record has no address"
		}
		return *e.Recipient, ""
	}
	to, set := s.deps.Secret(decl.To.Env)
	if to = strings.TrimSpace(to); !set || to == "" {
		return "", fmt.Sprintf("the variable %s, which holds the address, is not set", decl.To.Env)
	}
	return to, ""
}

func (s *Service) draw(e *Email, decl proxy.ModelEmail, design emaildesigns.Published) (refused string) {
	options := emailrender.Options{Values: map[string]any{}, PictureURL: s.deps.PictureURL}
	for tag := range decl.Details {
		options.Tags = append(options.Tags, tag)
		if value, ok := e.details[tag]; ok {
			options.Values[tag] = value
		}
	}
	drawn, err := emailrender.Render(design.Design, options)
	if err != nil {
		return "the design could not be drawn: " + err.Error()
	}
	e.DesignVersion, e.Subject, e.html, e.plain = &design.Version, &drawn.Subject, &drawn.HTML, &drawn.Text
	return ""
}

// Filter picks a page of history.
type Filter struct {
	Name, Status string
	Limit        int
	Before       int64
}

// SendAgain sends a finished email once more, or a held or waiting one for the first time, because a
// person asked. The limits do not apply to it.
func (s *Service) SendAgain(ctx context.Context, id string) (Email, error) {
	st, err := s.find(id)
	if err != nil {
		return Email{}, err
	}
	return st.again(ctx, id)
}

// Get is one email with what was written in it.
func (s *Service) Get(ctx context.Context, id string) (Detail, error) {
	st, err := s.find(id)
	if err != nil {
		return Detail{}, err
	}
	return st.one(ctx, id)
}

func (s *Service) find(id string) (store, error) {
	st, err := s.store()
	if err == nil && uuid.FromStringOrNil(id) == uuid.Nil {
		err = ErrNotFound
	}
	return st, err
}
