package gateway

import (
	"bytes"
	"io"
	"net/http"
	"strconv"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/graphqllimits"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/utilities"
)

// graphQLLimits is the GraphQL settings in force for this request, read from the store each
// time so a change in Studio applies at once. A store that cannot be read enforces the defaults
// rather than nothing.
func (d *Deps) graphQLLimits(req *http.Request) graphqllimits.Limits {
	cfg, err := d.APIStore.Get(req.Context())
	gql := apiconfig.DefaultApiConfig().GraphQL
	if err == nil {
		gql = cfg.GraphQL
	}
	return graphqllimits.Limits{Introspection: gql.Introspection, MaxDepth: gql.MaxQueryDepth, MaxRows: gql.MaxRows}
}

// refuseGraphQL answers a query that breaks a limit, in the shape a GraphQL client reads.
func refuseGraphQL(w http.ResponseWriter, r *graphqllimits.Refusal) {
	utilities.WriteJSON(w, http.StatusBadRequest, map[string]any{
		"errors": []map[string]any{{
			"message":    r.Message,
			"extensions": map[string]string{"code": r.Code},
		}},
	})
}

// checkGraphQLRequest refuses a query that breaks the introspection or depth setting. It returns
// true when the request may go on.
func checkGraphQLRequest(w http.ResponseWriter, req *http.Request, l graphqllimits.Limits) bool {
	query, err := graphqllimits.QueryOf(req)
	if err != nil {
		refuseGraphQL(w, &graphqllimits.Refusal{Code: graphqllimits.CodeInvalidQuery, Message: err.Error()})
		return false
	}
	if query == "" {
		return true
	}
	if r := graphqllimits.Check(query, l); r != nil {
		refuseGraphQL(w, r)
		return false
	}
	return true
}

// graphQLRowCap returns a proxy option that caps the connections in a successful response at
// the row setting. It chains onto whatever response hook is already set.
func graphQLRowCap(maxRows int) func(*proxy.ProxyOpts) {
	return func(o *proxy.ProxyOpts) {
		inner := o.ModifyResponse
		o.ModifyResponse = func(resp *http.Response) error {
			if inner != nil {
				if err := inner(resp); err != nil {
					return err
				}
			}
			if maxRows <= 0 || !graphqllimits.IsJSONResponse(resp) {
				return nil
			}
			raw, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			capped := graphqllimits.CapRows(raw, maxRows)
			resp.Body = io.NopCloser(bytes.NewReader(capped))
			resp.ContentLength = int64(len(capped))
			resp.Header.Set("Content-Length", strconv.Itoa(len(capped)))
			return nil
		}
	}
}
