package mcpserver

import (
	"context"
	"errors"
	"syscall"

	"github.com/supatype/server/internal/modes"
)

// What a project whose gateway cannot be called looks like to an agent. The text
// is what the agent reads, so each says what to do next.
//
// A paused Supatype Cloud project has its gateway Deployment scaled to 0 while
// the Service stays, so a call to it is refused at once. This service does not
// wake a paused project: only a person's Resume in the dashboard does.
var (
	//lint:ignore ST1005 an agent reads this text as it is, so it is written as sentences
	ErrProjectPaused = errors.New("This project is paused. Resume it from the Supatype dashboard, then try again.")
	//lint:ignore ST1005 an agent reads this text as it is, so it is written as sentences
	ErrGatewayUnreachable = errors.New("Cannot reach the project's gateway. Check that the project is running, then try again.")
)

// dialFailure says what a failed call to the gateway means. A refused
// connection is a paused project only when the control plane says that project
// is paused (Cloud, where a project can be paused). Everything else is an
// unreachable gateway: a refusal for a project not reported paused, a failed
// status check, a timeout, a DNS failure, a reset. Self-host has no status
// source, so it never says paused.
func (u HTTPUpstream) dialFailure(ctx context.Context, req UpstreamRequest, err error) error {
	if u.Paused == nil || !isRefused(err) {
		return ErrGatewayUnreachable
	}
	tenant := Tenant(req.TenantHeaders.Get(modes.TenantHeader))
	if tenant != "" && u.Paused.IsPaused(ctx, tenant) {
		return ErrProjectPaused
	}
	return ErrGatewayUnreachable
}

// winsockRefused is Windows' WSAECONNREFUSED, which syscall.ECONNREFUSED does
// not match there. The service runs on Linux; this keeps its tests honest on a
// developer's Windows machine.
const winsockRefused syscall.Errno = 10061

func isRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == winsockRefused
}

// gatewayDown returns err as the bare paused or unreachable error when it is
// one, and nil otherwise, so a caller can show the agent the message alone.
func gatewayDown(err error) error {
	switch {
	case errors.Is(err, ErrProjectPaused):
		return ErrProjectPaused
	case errors.Is(err, ErrGatewayUnreachable):
		return ErrGatewayUnreachable
	}
	return nil
}
