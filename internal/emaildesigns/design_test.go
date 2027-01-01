package emaildesigns

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestTheStoredDesignShape(t *testing.T) {
	good := []string{
		`{"subject":"","settings":{},"blocks":[]}`,
		`{"subject":"Hi {{name}}","settings":{"background":"#A0b1C2","font":"arial","width":480},"blocks":[{"type":"text","data":{}}]}`,
		`{"subject":"s","settings":{"width":680},"blocks":[{"type":"columns","data":{"left":[1]}}]}`,
	}
	for _, raw := range good {
		if err := checkShape(json.RawMessage(raw)); err != nil {
			t.Errorf("checkShape(%s) = %v", raw, err)
		}
	}
	bad := []string{
		``, `null`, `[]`, `"x"`, `{`,
		`{"settings":{},"blocks":[]}`,
		`{"subject":1,"settings":{},"blocks":[]}`,
		`{"subject":null,"settings":{},"blocks":[]}`,
		`{"subject":"s","blocks":[]}`,
		`{"subject":"s","settings":null,"blocks":[]}`,
		`{"subject":"s","settings":{}}`,
		`{"subject":"s","settings":{},"blocks":null}`,
		`{"subject":"s","settings":{},"blocks":{}}`,
		`{"subject":"s","settings":{},"blocks":[],"extra":1}`,
		`{"subject":"s","settings":{"colour":"#000000"},"blocks":[]}`,
		`{"subject":"s","settings":{"background":"red"},"blocks":[]}`,
		`{"subject":"s","settings":{"background":"#fff"},"blocks":[]}`,
		`{"subject":"s","settings":{"font":""},"blocks":[]}`,
		`{"subject":"s","settings":{"width":479},"blocks":[]}`,
		`{"subject":"s","settings":{"width":681},"blocks":[]}`,
		`{"subject":"s","settings":{"width":600.5},"blocks":[]}`,
		`{"subject":"s","settings":{"width":"600"},"blocks":[]}`,
		`{"subject":"s","settings":{},"blocks":[{"data":{}}]}`,
		`{"subject":"s","settings":{},"blocks":[{"type":"text"}]}`,
		`{"subject":"s","settings":{},"blocks":[{"type":"text","data":[]}]}`,
		`{"subject":"s","settings":{},"blocks":[{"type":"text","data":{},"id":"1"}]}`,
		`{"subject":"s","settings":{},"blocks":[null]}`,
		`{"subject":"s","settings":{},"blocks":[]} {}`,
		`{"subject":"` + strings.Repeat("a", MaxDesignBytes) + `","settings":{},"blocks":[]}`,
	}
	for _, raw := range bad {
		if err := checkShape(json.RawMessage(raw)); !errors.Is(err, ErrInvalidDesign) {
			t.Errorf("checkShape(%.80s) = %v, want an invalid design", raw, err)
		}
	}
}
