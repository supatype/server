package integrations

import (
	"context"
	"time"
)

const (
	// retryEvery is the least time between two attempts to bring the feature up after it came up off.
	retryEvery = time.Minute
	// failLogEvery is the least time between two logged failures, so a schema that stays missing does
	// not fill the log.
	failLogEvery = 10 * time.Minute
	// attemptTimeout bounds one retry, so a database that hangs on connect holds the request that
	// triggered it for at most this long. The pool does not keep this context once it is open.
	attemptTimeout = 10 * time.Second
)

// setOff records why the feature is off and whether that can clear without a config change.
func (s *Service) setOff(reason string, recoverable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = Unavailable
	s.reason = reason
	s.recoverable = recoverable
}

// shouldLogFailure reports whether a failure may be logged now, and counts it when it may.
func (s *Service) shouldLogFailure() bool {
	now := s.deps.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lastFailLog.IsZero() && now.Sub(s.lastFailLog) < failLogEvery {
		return false
	}
	s.lastFailLog = now
	return true
}

// maybeRetry tries to bring the feature up when a request finds it off for a reason that can clear
// by itself (a missing schema, a database that could not be opened or migrated). There is no timer:
// the request is the trigger. At most one attempt runs at a time and one starts per retryEvery; any
// other request returns at once and is answered from the state as it stands.
func (s *Service) maybeRetry() {
	if !s.claimAttempt() {
		return
	}
	ctx, cancel := context.WithTimeout(s.baseContext(), attemptTimeout)
	ok := s.attempt(ctx)
	cancel()
	s.mu.Lock()
	s.attempting = false
	s.mu.Unlock()
	if ok {
		s.Set()
	}
}

// claimAttempt reserves the one attempt slot when a retry is due.
func (s *Service) claimAttempt() bool {
	now := s.deps.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != Unavailable || !s.recoverable || s.attempting {
		return false
	}
	if !s.lastAttempt.IsZero() && now.Sub(s.lastAttempt) < retryEvery {
		return false
	}
	s.attempting = true
	s.lastAttempt = now
	return true
}

func (s *Service) baseContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctx
}
