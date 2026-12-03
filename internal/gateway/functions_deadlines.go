package gateway

// The deadlines a plan puts on a function call, read from the tenant's manifest on every request so
// a plan change applies without a restart.
//
// Two clocks run. The first-byte deadline is how long the worker has to start answering (response
// headers), and runs on the proxy transport. The whole-call deadline is how long the call may last
// in total, body and streams included, and runs on the request context, so a stream still going at
// that point is cut. A limit that is absent or zero leaves today's behaviour: two minutes to
// headers, no cap on the body.

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/utilities"
)

// functionsOpts is the proxy options for one functions call under the manifest's limits.
func functionsOpts(m *proxy.RouteManifest) proxy.ProxyOpts {
	opts := proxy.ProxyOpts{RequestTimeout: defaultUpstreamHTTPTimeout, OnError: functionsUpstreamError}
	if m != nil {
		if firstByte := m.Limits.FunctionsFirstByte(); firstByte > 0 {
			opts.RequestTimeout = firstByte
		}
	}
	return opts
}

// withCallDeadline ends the call at the manifest's whole-call deadline, if it sets one.
func withCallDeadline(m *proxy.RouteManifest, next http.Handler) http.Handler {
	var limits *proxy.RouteLimits
	if m != nil {
		limits = m.Limits
	}
	timeout := limits.FunctionsTimeout()
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		next.ServeHTTP(w, req.WithContext(ctx))
	})
}

// functionsUpstreamError answers a call the worker did not answer: 504 when a deadline ran out,
// 502 when the worker could not be reached or dropped the connection.
func functionsUpstreamError(w http.ResponseWriter, req *http.Request, err error) {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		utilities.WriteJSON(w, http.StatusGatewayTimeout, map[string]string{
			"code":    "function_timeout",
			"message": "The function did not answer in time.",
		})
		return
	}
	logrus.WithError(err).WithField("path", req.URL.Path).Warn("functions: worker unavailable")
	utilities.WriteJSON(w, http.StatusBadGateway, map[string]string{
		"code":    "function_worker_unavailable",
		"message": "The function worker could not be reached. Try again shortly.",
	})
}
