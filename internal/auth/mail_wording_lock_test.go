package auth

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/mailer/templatemailer"
)

// Neither needs a database: they are what the template admin routes answer with.
func TestLockedMailWordingAnswers(t *testing.T) {
	var refused *apierrors.HTTPError
	require.True(t, errors.As(mailTemplateWriteError(templatemailer.ErrWordingLocked), &refused))
	require.Equal(t, http.StatusForbidden, refused.HTTPStatus)
	require.Equal(t, apierrors.ErrorCodeMailWordingLocked, refused.ErrorCode)
	require.Contains(t, refused.Message, "add your own email sender, or upgrade your plan")

	require.True(t, newMailTemplateResponse(templatemailer.AdminTemplate{Locked: true}).WordingLocked)
	require.False(t, newMailTemplateResponse(templatemailer.AdminTemplate{}).WordingLocked)
}
