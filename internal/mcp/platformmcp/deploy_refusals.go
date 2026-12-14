package platformmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// deployRefusalBody is a deploy route's refusal: a code, a message, and for a failed compile where.
type deployRefusalBody struct {
	Error       string       `json:"error"`
	Message     string       `json:"message"`
	Diagnostics []diagnostic `json:"diagnostics"`
}

type diagnostic struct {
	File    string `json:"file"`
	Line    *int   `json:"line"`
	Message string `json:"message"`
}

// deployRefusal is the error for a refused deploy call. A code the contract names reaches the agent with
// its message, and what to do next; a refusal every route shares (a bad proof, a project outside the
// grant) is told as the other platform tools tell it. Any other code, such as one the schema engine
// raised, reaches the agent as itself with its message.
func deployRefusal(a answer) error {
	var b deployRefusalBody
	_ = json.Unmarshal(a.body, &b)
	advice, known := deployAdvice[b.Error]
	if !known && isSharedRefusal(a.status, b.Error) {
		return refusalFor(a)
	}
	if !known {
		advice = unlistedAdvice
	}
	parts := []string{b.Error + ":"}
	if b.Message != "" {
		parts = append(parts, b.Message)
	}
	for _, d := range b.Diagnostics {
		parts = append(parts, diagnosticText(d))
	}
	parts = append(parts, advice)
	return refusal{denied: a.status < http.StatusInternalServerError, message: strings.Join(parts, " ")}
}

// unlistedAdvice follows a refusal code the deploy contract does not list.
const unlistedAdvice = "Tell the user what the message says. Do not send the same call again unchanged."

// isSharedRefusal says whether a refusal is one the account checks every platform tool passes through make,
// which refusalFor tells as the other tools tell it.
func isSharedRefusal(status int, code string) bool {
	if _, data := dataRefusals[code]; data {
		return true
	}
	switch code {
	case "", "invalid_proof", "not_granted", "ambiguous_project":
		return true
	}
	return status == http.StatusUnauthorized
}

func diagnosticText(d diagnostic) string {
	if d.Line == nil {
		return fmt.Sprintf("[%s: %s]", d.File, d.Message)
	}
	return fmt.Sprintf("[%s line %d: %s]", d.File, *d.Line, d.Message)
}
