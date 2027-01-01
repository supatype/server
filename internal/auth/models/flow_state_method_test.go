package models

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseCodeChallengeMethodTakesS256Only(t *testing.T) {
	for _, method := range []string{"s256", "S256"} {
		got, err := ParseCodeChallengeMethod(method)
		require.NoError(t, err, method)
		require.Equal(t, "s256", got.String())
	}
	for _, method := range []string{"plain", "PLAIN", "", "S512"} {
		_, err := ParseCodeChallengeMethod(method)
		require.Error(t, err, method)
	}
}
