package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/supatype/server/internal/rowcache"
	"github.com/supatype/server/internal/utilities"
)

// ReconcileRowCache re-reads the route manifest, applies it, and brings the row cache's registrations in
// line with it, answering what that did.
type ReconcileRowCache func(ctx context.Context) (rowcache.Outcome, error)

// mountRowCacheReconcile serves POST /cache/rowcache/reconcile.
//
// No body, on purpose. The tables that may be registered are a ceiling the schema declares, and a
// caller that could name them would be able to widen its own ceiling. What the call does is make the
// server look again: the manifest on disk is the source, not the copy in memory, which a push can leave
// stale where file events do not arrive (a bind mount on Docker Desktop).
//
// 200 with the outcome (registered, unregistered, skipped, each omitted when empty) when it ran, and
// `unavailable: true` in place of those when this database has no row cache, which is a supported
// deployment. 500 with `error` when the manifest could not be read or the reconcile failed. 503 on a
// gateway with no database of its own, which has nothing to register.
func mountRowCacheReconcile(mux *http.ServeMux, reconcile ReconcileRowCache) {
	mux.HandleFunc("/cache/rowcache/reconcile", only(http.MethodPost, rowCacheReconcileHandler(reconcile)))
}

func rowCacheReconcileHandler(reconcile ReconcileRowCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if reconcile == nil {
			writeErr(w, http.StatusServiceUnavailable, "this gateway has no database of its own, so it registers no row cache")
			return
		}
		outcome, err := reconcile(r.Context())
		switch {
		case errors.Is(err, rowcache.ErrUnavailable):
			utilities.WriteJSON(w, http.StatusOK, rowCacheReconcile{Unavailable: true})
		case err != nil:
			utilities.WriteJSON(w, http.StatusInternalServerError, rowCacheReconcile{Error: err.Error()})
		default:
			utilities.WriteJSON(w, http.StatusOK, rowCacheReconcile{Outcome: outcome})
		}
	}
}

// RowCacheSync reconciles the named set in the named schema, taking its turn behind any pass in progress.
type RowCacheSync func(ctx context.Context, schema string, tables []string) (rowcache.Outcome, error)

// rowCacheAccess is how a PATCH reaches the row cache: through sync when the server has a lifecycle, and
// straight to the database otherwise.
type rowCacheAccess struct {
	db   rowcache.DB
	sync RowCacheSync
}

func (a rowCacheAccess) reconcile(ctx context.Context, schema string, tables []string) (rowcache.Outcome, error) {
	if a.sync != nil {
		return a.sync(ctx, schema, tables)
	}
	return rowcache.Reconcile(ctx, a.db, schema, tables)
}
