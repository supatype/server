package pacing

import (
	"io"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestARequestBodyIsSentAsItIs(t *testing.T) {
	r, err := requestBody(spec.RequestSpec{Body: []byte(`{"q":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	if string(got) != `{"q":1}` {
		t.Fatalf("want the body unchanged, got %s", got)
	}
	if r, _ := requestBody(spec.RequestSpec{}); r != nil {
		t.Fatalf("no body means no reader, got %v", r)
	}
}
