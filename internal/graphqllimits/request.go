package graphqllimits

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// maxBody is the largest GraphQL request read for checking. A query is text; a body past this
// is refused rather than forwarded unread.
const maxBody = 1 << 20

var errNoQuery = errors.New("the request has no GraphQL query")

// QueryOf returns the GraphQL query text of req, however PostgREST would take it: a JSON body,
// a form body, or (GET) the query string. The body is put back so it can still be forwarded.
// An empty request returns "" and no error, so upstream can answer it in its own words.
func QueryOf(req *http.Request) (string, error) {
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		return req.URL.Query().Get("query"), nil
	}
	if req.Body == nil || req.Body == http.NoBody {
		return "", nil
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || len(raw) > maxBody {
		return "", errors.New("the GraphQL request is too large to check")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	mediaType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if mediaType == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			return "", errors.New("the GraphQL request body could not be read")
		}
		return form.Get("query"), nil
	}
	return queryFromJSON(raw)
}

func queryFromJSON(raw []byte) (string, error) {
	var body struct {
		Query *string `json:"query"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", errors.New("the GraphQL request body is not a JSON object")
	}
	if body.Query == nil {
		return "", errNoQuery
	}
	return *body.Query, nil
}

// IsJSONResponse reports whether a response is worth reading for rows to cap.
func IsJSONResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Encoding") == "" &&
		strings.Contains(resp.Header.Get("Content-Type"), "json")
}
