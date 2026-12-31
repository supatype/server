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
		values, err := url.ParseQuery(req.URL.RawQuery)
		if err != nil {
			return "", errors.New("the GraphQL request could not be read")
		}
		return singleQuery(values)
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
		return singleQuery(form)
	}
	return queryFromJSON(raw)
}

// singleQuery reads the query argument of a form or query string, refusing a repeated one: which
// value upstream would take cannot be assumed to match the one checked here.
func singleQuery(values url.Values) (string, error) {
	queries := values["query"]
	if len(queries) > 1 {
		return "", errors.New("the GraphQL request names more than one query")
	}
	if len(queries) == 0 {
		return "", nil
	}
	return queries[0], nil
}

func queryFromJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return "", errors.New("the GraphQL request body is not a JSON object")
	}
	var query *string
	seenQuery := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", errors.New("the GraphQL request body is not a JSON object")
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", errors.New("the GraphQL request body is not a JSON object")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return "", errors.New("the GraphQL request body is not a JSON object")
		}
		if !strings.EqualFold(key, "query") {
			continue
		}
		if key != "query" || seenQuery {
			return "", errors.New("the GraphQL request names more than one query")
		}
		seenQuery = true
		trimmed := bytes.TrimSpace(value)
		if bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", errors.New("the GraphQL query must be a string")
		}
		query = &text
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return "", errors.New("the GraphQL request body is not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("the GraphQL request body is not a JSON object")
	}
	if query == nil {
		return "", errNoQuery
	}
	return *query, nil
}

// IsJSONResponse reports whether a response is worth reading for rows to cap.
func IsJSONResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Encoding") == "" &&
		strings.Contains(resp.Header.Get("Content-Type"), "json")
}
