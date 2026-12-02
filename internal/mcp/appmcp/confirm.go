package appmcp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// Confirmation of a destructive call by input request (SEP-2322, protocol 2026-07-28). A tool that
// needs the person's yes calls ts.confirm. The call is let through when the arguments carry
// confirm: true; otherwise a client that can ask the person is sent one form question and a signed
// requestState, and the retry that carries the answer is let through only when that state is this
// caller's, for this tool and these arguments, and has not expired. A client that cannot ask gets
// the refusal that asks for confirm: true, so nothing that works without elicitation stops working.
const (
	confirmVersion = 1
	confirmTTL     = 5 * time.Minute
	confirmLabel   = "app-mcp-confirm/v1"
	// confirmInputID is the id of the one input request, and the key its answer comes back under.
	confirmInputID = "confirm"
	confirmField   = "confirm"
	// resultAwaiting is the audit result of a call that asked the person and has not run.
	resultAwaiting = "awaiting_confirmation"
	// elicitProtocol is the first protocol version that carries input requests.
	elicitProtocol = "2026-07-28"
)

// confirmOutcome is what a confirmation settled.
type confirmOutcome int

const (
	// confirmGiven says the person agreed: run the call.
	confirmGiven confirmOutcome = iota + 1
	// confirmDeclined says the person said no: answer without running.
	confirmDeclined
)

// callInput is what one tools/call carried beyond its arguments, read from the request.
type callInput struct {
	// canElicit is set when the session speaks 2026-07-28 or later and declared form elicitation.
	canElicit bool
	responses sdk.InputResponseMap
	state     string
}

type callInputKey struct{}

// withCallInput puts what the request carried where a tool's run function can read it.
func withCallInput(ctx context.Context, req *sdk.CallToolRequest) context.Context {
	in := callInput{}
	if req.Params != nil {
		in.responses, in.state = req.Params.InputResponses, req.Params.RequestState
	}
	if req.Session != nil {
		in.canElicit = canElicitForm(req.Session.InitializeParams())
	}
	return context.WithValue(ctx, callInputKey{}, in)
}

func callInputOf(ctx context.Context) callInput {
	in, _ := ctx.Value(callInputKey{}).(callInput)
	return in
}

// canElicitForm is true for a session on 2026-07-28 or later whose client declared form elicitation.
// An empty elicitation capability means form, as in the SDK. The version strings are dates, so they
// compare as text.
func canElicitForm(p *sdk.InitializeParams) bool {
	if p == nil || p.Capabilities == nil || p.Capabilities.Elicitation == nil {
		return false
	}
	e := p.Capabilities.Elicitation
	return p.ProtocolVersion >= elicitProtocol && (e.Form != nil || e.URL == nil)
}

// confirmPayload is what a requestState signs.
type confirmPayload struct {
	V        int    `json:"v"`
	Sub      string `json:"sub"`
	ClientID string `json:"client_id"`
	Tool     string `json:"tool"`
	ArgsHash string `json:"args_hash"`
	Exp      int64  `json:"exp"`
}

// pendingInput is the error a run function returns to answer with an input request instead of a
// result. invoke turns it into the result; it is not a failure.
type pendingInput struct{ result *sdk.CallToolResult }

func (pendingInput) Error() string { return "waiting for the person to confirm" }

// confirm settles whether a call the person must agree to may run. prompt is the question shown.
// The error is a pendingInput when the client was asked, or the refusal when it cannot be asked.
func (ts toolSet) confirm(ctx context.Context, c mcpserver.Caller, tool string, a toolArgs, prompt string) (confirmOutcome, error) {
	var given bool
	if err := a.decode(confirmField, &given); err != nil {
		return 0, err
	}
	if given {
		return confirmGiven, nil
	}
	in := callInputOf(ctx)
	key, hasKey := confirmKey(ts, c)
	hash, err := confirmArgsHash(a)
	if err != nil {
		return 0, err
	}
	want := confirmPayload{V: confirmVersion, Sub: c.Sub, ClientID: c.ClientID, Tool: tool, ArgsHash: hash}
	if answer, answered := in.responses[confirmInputID]; answered {
		if !hasKey || !stateMatches(key, in.state, want, ts.clock()) {
			return 0, errors.New("this confirmation is not valid for this call or has expired: call again to be asked afresh")
		}
		return outcomeOf(answer)
	}
	if !in.canElicit || !hasKey {
		return 0, errors.New("this cannot be undone: ask the user, then call again with confirm: true")
	}
	want.Exp = ts.clock().Add(confirmTTL).Unix()
	return 0, pendingInput{result: &sdk.CallToolResult{
		InputRequests: sdk.InputRequestMap{confirmInputID: &sdk.ElicitParams{
			Mode: "form", Message: prompt, RequestedSchema: confirmFormSchema,
		}},
		RequestState: sealConfirm(key, want),
	}}
}

// confirmFormSchema is the one question: a yes.
var confirmFormSchema = schema{
	"type":       "object",
	"properties": schema{confirmField: schema{"type": "boolean", "title": "Confirm"}},
	"required":   []string{confirmField},
}

// outcomeOf reads the person's answer. Only an accept with confirm true runs the call.
func outcomeOf(answer sdk.InputResponse) (confirmOutcome, error) {
	res, ok := answer.(*sdk.ElicitResult)
	if !ok {
		return 0, errors.New("the answer to the confirmation is not a form answer: call again to be asked afresh")
	}
	if res.Action != "accept" {
		return confirmDeclined, nil
	}
	if yes, _ := res.Content[confirmField].(bool); !yes {
		return confirmDeclined, nil
	}
	return confirmGiven, nil
}

// declined is the answer to a call the person said no to. It is not an error: the agent asked and
// was told no, and stops.
func declined(what string) map[string]any {
	return map[string]any{"declined": true, "note": "The person said no, so " + what + " was not done."}
}

// confirmKey is the key requestState is signed with: the tenant's gateway key run through the
// confirm label, so the gateway key itself, and the cursor key, sign nothing else.
func confirmKey(ts toolSet, c mcpserver.Caller) ([]byte, bool) {
	if ts.keys == nil {
		return nil, false
	}
	key := ts.keys.KeyFor(string(c.Tenant))
	if key == "" {
		return nil, false
	}
	return sign([]byte(key), []byte(confirmLabel)), true
}

// confirmArgsHash identifies the arguments a confirmation was asked for, without confirm itself. The
// values are decoded and re-encoded so key order and spacing do not matter. Numbers are kept as the digits
// the caller wrote (json.Number), not read as float64, so two integer ids above 2^53 that differ only in
// their low bits do not hash alike (review L3).
//
// What the hash and the state bind is the caller, client, tool, arguments and a 5 minute expiry. The state
// is not single-use: within those 5 minutes the same caller, through the same client, can send the same
// state and answer again and run the same call again. That is accepted by design. The confirmation is a
// guard against an agent acting without asking the person, not an authorisation control: the caller could
// as well send confirm: true, and holds every right the call needs without it.
func confirmArgsHash(a toolArgs) (string, error) {
	canon := make(map[string]any, len(a))
	for name, raw := range a {
		if name == confirmField {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return "", fmt.Errorf("%s is not valid JSON", name)
		}
		canon[name] = v
	}
	// A map of decoded JSON values always encodes, and sorts its keys.
	body, _ := json.Marshal(canon)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func sealConfirm(key []byte, p confirmPayload) string {
	// confirmPayload holds only strings and numbers.
	body, _ := json.Marshal(p)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(body) + "." + enc.EncodeToString(sign(key, body))
}

// stateMatches is true when the token is signed with key, is for the call in want (the same
// caller, tool and arguments) and has not expired.
func stateMatches(key []byte, token string, want confirmPayload, now time.Time) bool {
	body64, sig64, found := strings.Cut(token, ".")
	if !found {
		return false
	}
	enc := base64.RawURLEncoding
	body, errBody := enc.DecodeString(body64)
	sig, errSig := enc.DecodeString(sig64)
	if errBody != nil || errSig != nil || !hmac.Equal(sig, sign(key, body)) {
		return false
	}
	var got confirmPayload
	if err := json.Unmarshal(body, &got); err != nil || got.V != confirmVersion {
		return false
	}
	return got.Sub == want.Sub && got.ClientID == want.ClientID && got.Tool == want.Tool &&
		got.ArgsHash == want.ArgsHash && now.Unix() < got.Exp
}
