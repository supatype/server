package appmcp

import "encoding/json"

// maxMember is the most of one member of a request that is kept: far more than an id or a method takes.
const maxMember = 512

// callScan reads the id and the method of a JSON-RPC request while its bytes pass by, and keeps nothing else.
// A request there is no room for can then be answered as the call it is. It looks at the whole of it, because
// the common SDKs write the id last, after the arguments.
type callScan struct {
	depth             int
	inString, escaped bool
	// member is the current member of the request's own object, as far as it is kept.
	member []byte
	id     json.RawMessage
	method string
}

// Write takes the next bytes. It never fails.
func (s *callScan) Write(p []byte) (int, error) {
	for _, c := range p {
		s.next(c)
	}
	return len(p), nil
}

func (s *callScan) next(c byte) {
	if s.inString {
		s.keep(c)
		s.inString = s.escaped || c != '"'
		s.escaped = c == '\\' && !s.escaped
		return
	}
	switch c {
	case '{', '[':
		if s.depth++; s.depth == 1 {
			return
		}
	case '}', ']':
		if s.depth--; s.depth == 0 {
			s.endMember()
			return
		}
	case ',':
		if s.depth == 1 {
			s.endMember()
			return
		}
	case '"':
		s.inString = true
	}
	s.keep(c)
}

func (s *callScan) keep(c byte) {
	if s.depth > 0 && len(s.member) <= maxMember {
		s.member = append(s.member, c)
	}
}

// endMember reads the member that has just ended. One that was too long to keep, or is not JSON, is nothing
// this looks for.
func (s *callScan) endMember() {
	member := s.member
	s.member = s.member[:0]
	if len(member) > maxMember {
		return
	}
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(append(append([]byte("{"), member...), '}'), &m) != nil {
		return
	}
	if m.ID != nil {
		s.id = m.ID
	}
	if m.Method != "" {
		s.method = m.Method
	}
}

// toolCallID is the id of the request, as it was written, when it is a tool call that wants an answer. An id
// is a text or a number.
func (s *callScan) toolCallID() (json.RawMessage, bool) {
	if s.method != "tools/call" || len(s.id) == 0 {
		return nil, false
	}
	first := s.id[0]
	return s.id, first == '"' || first == '-' || (first >= '0' && first <= '9')
}
