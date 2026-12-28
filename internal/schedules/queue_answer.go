package schedules

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// answer is what a queue handler's function may say. Every key is optional.
type answer struct {
	Ack   []*string      `json:"ack"`
	Retry []*answerEntry `json:"retry"`
	Dead  []*answerEntry `json:"dead"`
}

type answerEntry struct {
	ID     *string `json:"id"`
	After  string  `json:"after"`
	Reason string  `json:"reason"`
}

var errNotAnAnswer = errors.New("not an answer")

// parseAnswer reads an answer strictly: an object, whose lists hold what they say they hold.
func parseAnswer(body []byte) (answer, error) {
	var out answer
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		return out, errNotAnAnswer
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, errNotAnAnswer
	}
	for _, id := range out.Ack {
		if id == nil {
			return out, errNotAnAnswer
		}
	}
	for _, list := range [][]*answerEntry{out.Retry, out.Dead} {
		for _, e := range list {
			if e == nil || e.ID == nil {
				return out, errNotAnAnswer
			}
		}
	}
	return out, nil
}

// acks is what the answer asks for, in the order that decides a message named twice: a later entry
// replaces an earlier one, so dead wins over retry and retry over ack.
func (a answer) acks() []Ack {
	var out []Ack
	for _, id := range a.Ack {
		out = append(out, Ack{ID: *id, Kind: kindAck})
	}
	for _, e := range a.Retry {
		out = append(out, Ack{ID: *e.ID, Kind: kindRetry, After: e.After})
	}
	for _, e := range a.Dead {
		// Postgres text cannot hold a NUL, and one would refuse the whole settle.
		out = append(out, Ack{ID: *e.ID, Kind: kindDead, Reason: strings.ReplaceAll(e.Reason, "\x00", "")})
	}
	return out
}

// decide turns a call's outcome and answer into one ack per message of the batch. A message that is
// not named, and every message of a call that failed or could not be read, is retried. It also
// returns the run's result and how many entries named an id outside the batch.
func decide(res Result, body []byte, ids []string) ([]Ack, Result, int) {
	var named []Ack
	if res.Outcome == OutcomeOK {
		parsed, err := parseAnswer(body)
		if err != nil {
			res = Result{Outcome: OutcomeError, Reason: "the function's answer could not be read"}
		} else {
			named = parsed.acks()
		}
	}
	out := make([]Ack, len(ids))
	position := make(map[string]int, len(ids))
	for i, id := range ids {
		out[i], position[id] = Ack{ID: id, Kind: kindRetry}, i
	}
	ignored := 0
	for _, ack := range named {
		i, ok := position[ack.ID]
		if !ok {
			ignored++
			continue
		}
		out[i] = ack
	}
	return out, res, ignored
}
