package schedules

import (
	"bytes"
	"encoding/json"
	"io"
	"time"
)

// callBody is a call's body in parts, sent one after another, so that messages already in memory are
// not copied into one more buffer.
type callBody [][]byte

// Bytes joins the parts.
func (b callBody) Bytes() []byte { return bytes.Join(b, nil) }

func (b callBody) length() (n int64) {
	for _, part := range b {
		n += int64(len(part))
	}
	return n
}

func (b callBody) reader() io.ReadCloser {
	parts := make([]io.Reader, len(b))
	for i, part := range b {
		parts[i] = bytes.NewReader(part)
	}
	return io.NopCloser(io.MultiReader(parts...))
}

// batchBody is {"queue", "messages": [{"id", "attempt", "message", "sentAt"}]} around the messages'
// own bytes, which are the database's JSON.
func batchBody(queue string, messages []Message) (callBody, error) {
	name, err := json.Marshal(queue)
	if err != nil {
		return nil, err
	}
	body := callBody{[]byte(`{"queue":`), name, []byte(`,"messages":[`)}
	for i, m := range messages {
		head, tail, err := around(m.ID, m.Attempt, m.SentAt)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			head = append([]byte(","), head...)
		}
		message := []byte(m.Message)
		if len(message) == 0 {
			message = []byte("null")
		}
		body = append(body, head, message, tail)
	}
	return append(body, []byte(`]}`)), nil
}

// around is what one message's JSON has before and after the message itself.
func around(id string, attempt int, sentAt time.Time) (head, tail []byte, err error) {
	before, err := json.Marshal(struct {
		ID      string `json:"id"`
		Attempt int    `json:"attempt"`
	}{id, attempt})
	if err != nil {
		return nil, nil, err
	}
	after, err := json.Marshal(struct {
		SentAt time.Time `json:"sentAt"`
	}{sentAt})
	if err != nil {
		return nil, nil, err
	}
	head = append(before[:len(before)-1], `,"message":`...)
	after[0] = ','
	return head, after, nil
}
