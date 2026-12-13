package events

import (
	"slices"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestEverySignatureStyleADefinitionMayNameHasACheckAndNoOtherDoes(t *testing.T) {
	for _, style := range spec.SignatureStyles {
		if _, ok := verifiers[style]; !ok {
			t.Errorf("style %q validates but Verify cannot check it", style)
		}
	}
	for style := range verifiers {
		if !slices.Contains(spec.SignatureStyles, style) {
			t.Errorf("style %q is checked but a definition may not name it", style)
		}
	}
}
