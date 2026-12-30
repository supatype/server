package conf

import (
	"testing"

	"github.com/supatype/server/internal/envparse"

	"github.com/stretchr/testify/require"
)

func TestMailWordingIsUnlockedUnlessThePlatformSaysOtherwise(t *testing.T) {
	var unset MailerConfiguration
	require.NoError(t, envparse.Process("supatype_mailer", &unset))
	require.False(t, unset.WordingLocked)

	t.Setenv("SUPATYPE_MAILER_WORDING_LOCKED", "true")
	var set MailerConfiguration
	require.NoError(t, envparse.Process("supatype_mailer", &set))
	require.True(t, set.WordingLocked)
}
