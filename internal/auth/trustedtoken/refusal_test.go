package trustedtoken

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRefusalMessageNamesTheReasonAndAnyCause(t *testing.T) {
	require.Equal(t, "token refused: expired", (&Refusal{Reason: ReasonExpired}).Error())

	cause := errors.New("clock is off")
	r := refuse(ReasonNotYetValid, cause)
	require.Equal(t, "token refused: not_yet_valid: clock is off", r.Error())
	require.ErrorIs(t, r, cause, "the cause stays reachable through the refusal")
	require.Nil(t, (&Refusal{Reason: ReasonExpired}).Unwrap())
}
