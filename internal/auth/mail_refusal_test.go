package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
)

func TestSendEmailErrorClassifiesARefusedRecipient(t *testing.T) {
	refused := &textproto.Error{Code: 550, Msg: "Invalid `to` field. Please use our testing email address instead of real ones."}

	for name, err := range map[string]error{
		"bare":    refused,
		"wrapped": fmt.Errorf("sending: %w", refused),
	} {
		t.Run(name, func(t *testing.T) {
			got := sendEmailError(err, "Error sending confirmation email")
			var herr *apierrors.HTTPError
			require.True(t, errors.As(got, &herr))
			require.Equal(t, http.StatusUnprocessableEntity, herr.HTTPStatus)
			require.Equal(t, string(apierrors.ErrorCodeEmailAddressNotDeliverable), herr.ErrorCode)
			require.Contains(t, herr.Message, "refused by the email provider")
			require.NotContains(t, herr.Message, "testing email", "the provider's own text is not echoed to the client")
			require.ErrorIs(t, herr.InternalError, refused, "the provider reply is kept for the log")
		})
	}
}

func TestSendEmailErrorKeepsA500ForEverythingElse(t *testing.T) {
	for name, err := range map[string]error{
		"sender refused":      &textproto.Error{Code: 550, Msg: "The example.com domain is not verified"},
		"transient":           &textproto.Error{Code: 451, Msg: "Invalid recipient, try later"},
		"authentication":      &textproto.Error{Code: 535, Msg: "recipient auth failed"},
		"not an smtp error":   errors.New("dial tcp: connection refused"),
		"permanent reply 5xx": &textproto.Error{Code: 500, Msg: "no such user"},
	} {
		t.Run(name, func(t *testing.T) {
			got := sendEmailError(err, "Error sending confirmation email")
			var herr *apierrors.HTTPError
			require.True(t, errors.As(got, &herr))
			require.Equal(t, http.StatusInternalServerError, herr.HTTPStatus)
			require.Equal(t, "Error sending confirmation email", herr.Message)
		})
	}
}
