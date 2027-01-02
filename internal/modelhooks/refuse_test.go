package modelhooks

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/jwtsecret"
)

// refusingStack is a hooked and validated table whose writes Refuse answers. It returns the handler
// and how often a function and the database were reached.
func refusingStack(t *testing.T, refuse func(*http.Request, string, Operation) *Refusal) (h http.Handler, functions, writes *int) {
	t.Helper()
	functions, writes = new(int), new(int)
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*functions++
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(fn.Close)
	entry := HookConfigEntry{Function: "fn"}
	mw := Middleware(Options{
		Dispatcher: NewDispatcher(nil, ""),
		Hooks: func(*http.Request) map[string]TableHooksView {
			return map[string]TableHooksView{"posts": {EventBeforeChange: entry, EventBeforeDelete: entry}}
		},
		Validators: func(*http.Request) map[string]TableValidatorsView {
			return map[string]TableValidatorsView{"posts": {"title": entry}}
		},
		ResolveURL: func(*http.Request, string) (string, error) { return fn.URL, nil },
		Claims:     func(*http.Request) *Claims { return nil },
		RequestID:  func(*http.Request) string { return "req-1" },
		Refuse:     refuse,
	})
	return mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*writes++
		w.WriteHeader(http.StatusCreated)
	})), functions, writes
}

var hookedWrites = []struct {
	name, method, path, body string
	op                       Operation
}{
	{"insert", http.MethodPost, "/posts", `{"title":"a"}`, OpInsert},
	{"upsert", http.MethodPut, "/posts?id=eq.1", `{"id":1,"title":"a"}`, OpInsert},
	{"update", http.MethodPatch, "/posts?id=eq.1", `{"title":"a"}`, OpUpdate},
	{"delete", http.MethodDelete, "/posts?id=eq.1", "", OpDelete},
	{"create_record", http.MethodPost, "/rpc/create_record", `{"model_table":"posts","data":{"title":"a"}}`, OpInsert},
	{"create_records", http.MethodPost, "/rpc/create_records", `{"model_table":"posts","data":[{"title":"a"}]}`, OpInsert},
}

func sendHooked(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Profile", "supatype")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// A hook may act on another service, so a caller the database is about to refuse must not reach one.
func TestARefusedWriteCallsNoHookAndNoValidator(t *testing.T) {
	for _, tc := range hookedWrites {
		t.Run(tc.name, func(t *testing.T) {
			var table string
			var op Operation
			h, functions, writes := refusingStack(t, func(_ *http.Request, tb string, o Operation) *Refusal {
				table, op = tb, o
				return &Refusal{Status: http.StatusForbidden, Body: json.RawMessage(`{"message":"no"}`)}
			})

			rr := sendHooked(h, tc.method, tc.path, tc.body)

			if rr.Code != http.StatusForbidden || rr.Body.String() != `{"message":"no"}` {
				t.Errorf("answer = %d %s, want the refusal as given", rr.Code, rr.Body)
			}
			if *functions != 0 || *writes != 0 {
				t.Errorf("functions called %d times and the database %d, want neither", *functions, *writes)
			}
			if table != "posts" || op != tc.op {
				t.Errorf("asked about %s on %s, want %s on posts", op, table, tc.op)
			}
		})
	}
}

func TestAWriteThatIsNotRefusedReachesItsHook(t *testing.T) {
	for _, tc := range hookedWrites {
		t.Run(tc.name, func(t *testing.T) {
			h, functions, writes := refusingStack(t, func(*http.Request, string, Operation) *Refusal { return nil })
			if rr := sendHooked(h, tc.method, tc.path, tc.body); rr.Code != http.StatusCreated {
				t.Fatalf("status = %d %s", rr.Code, rr.Body)
			}
			if *functions == 0 || *writes != 1 {
				t.Errorf("functions called %d times and the database %d, want both", *functions, *writes)
			}
		})
	}
}

func TestVerifiedClaims(t *testing.T) {
	secrets := jwtsecret.Just("right")
	token := func(secret string, expiry time.Time) string {
		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": "service_role", "exp": expiry.Unix()}).SignedString([]byte(secret))
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"role": "service_role"}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		token   string
		refused bool
	}{
		"no token":                {"", false},
		"a good token":            {token("right", time.Now().Add(time.Hour)), false},
		"just out of date":        {token("right", time.Now().Add(-10*time.Second)), false},
		"long out of date":        {token("right", time.Now().Add(-time.Hour)), true},
		"signed by somebody else": {token("wrong", time.Now().Add(time.Hour)), true},
		"not signed at all":       {unsigned, true},
		"not a token":             {"nonsense", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			claims, err := VerifiedClaims(writeAs(tc.token), secrets)
			if (err != nil) != tc.refused {
				t.Fatalf("error = %v, want refused %v", err, tc.refused)
			}
			if !tc.refused && tc.token != "" && claims["role"] != "service_role" {
				t.Errorf("claims = %v", claims)
			}
		})
	}
}
