package models

import (
	"context"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// A stored hash the server will not check is a fault to fix, so it is logged, naming the user and
// neither the hash nor the password.
func TestAHashOverTheCostLimitsIsLogged(t *testing.T) {
	hook := logtest.NewGlobal()
	defer logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	hash := "$argon2id$v=19$m=65536,t=99,p=1$c29tZXNhbHQ$c29tZWhhc2g"
	user := &User{ID: uuid.Must(uuid.NewV4()), EncryptedPassword: &hash}

	valid, _, err := user.Authenticate(context.Background(), nil, "a password", nil, false, "")
	require.NoError(t, err)
	require.False(t, valid)

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	require.Equal(t, logrus.WarnLevel, entry.Level)
	require.Equal(t, user.ID, entry.Data["user_id"])
	line, err := entry.String()
	require.NoError(t, err)
	for _, secret := range []string{"a password", "c29tZXNhbHQ", "c29tZWhhc2g"} {
		require.NotContains(t, line, secret)
	}

	hook.Reset()
	usual := "$argon2id$v=19$m=64,t=2,p=1$c29tZXNhbHQ$c29tZWhhc2g"
	user.EncryptedPassword = &usual
	_, _, err = user.Authenticate(context.Background(), nil, "a password", nil, false, "")
	require.NoError(t, err)
	require.Empty(t, hook.AllEntries(), "a wrong password is not a fault")
}
