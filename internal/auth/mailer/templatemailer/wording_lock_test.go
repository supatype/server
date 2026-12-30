package templatemailer

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// send is the subject and body typ's next email would be sent with.
func (r *replica) send(t *testing.T, typ string) (string, string) {
	t.Helper()
	ent, err := r.m.entry(context.Background(), r.m.cfg, typ)
	require.NoError(t, err)
	subject, body, err := ent.execute(new(bytes.Buffer), map[string]any{})
	require.NoError(t, err)
	return subject, body
}

// A replica with the wording both saved and configured, as a project has that wrote its own while on
// its own sender.
func customisedReplica(t *testing.T) (*replica, *fakeStore) {
	t.Helper()
	store := &fakeStore{rows: map[string]SavedTemplate{}}
	r := newReplica(store)
	r.m.cfg.Mailer.Subjects.Recovery = "Configured subject"
	r.m.cfg.Mailer.Templates.Recovery = "<p>Configured body</p>"
	_, err := r.m.AdminTemplateSave(context.Background(), ConfirmationTemplate, "Saved subject", "<p>Saved body</p>")
	require.NoError(t, err)
	return r, store
}

func TestLockedWordingSendsTheDefaults(t *testing.T) {
	r, _ := customisedReplica(t)
	subject, _ := r.send(t, ConfirmationTemplate)
	require.Equal(t, "Saved subject", subject)
	subject, _ = r.send(t, RecoveryTemplate)
	require.Equal(t, "Configured subject", subject)

	r.m.cfg.Mailer.WordingLocked = true
	for _, typ := range []string{ConfirmationTemplate, RecoveryTemplate} {
		subject, body := r.send(t, typ)
		require.Equal(t, getEmailContentConfig(defaultTemplateSubjects, typ, ""), subject)
		require.NotContains(t, body, "Saved body")
		require.NotContains(t, body, "Configured body")
	}

	// Unlocked again, the wording the project kept is back.
	r.m.cfg.Mailer.WordingLocked = false
	subject, _ = r.send(t, ConfirmationTemplate)
	require.Equal(t, "Saved subject", subject)
}

func TestLockedWordingRefusesASaveAndShowsTheDefaults(t *testing.T) {
	r, store := customisedReplica(t)
	r.m.cfg.Mailer.WordingLocked = true

	_, err := r.m.AdminTemplateSave(context.Background(), ConfirmationTemplate, "New subject", "<p>New body</p>")
	require.ErrorIs(t, err, ErrWordingLocked)
	require.Equal(t, "Saved subject", store.rows[ConfirmationTemplate].Subject)

	shown, err := r.m.AdminTemplateSnapshot(context.Background(), ConfirmationTemplate)
	require.NoError(t, err)
	require.True(t, shown.Locked)
	require.Nil(t, shown.SavedAt)
	require.Equal(t, getEmailContentConfig(defaultTemplateSubjects, ConfirmationTemplate, ""), shown.Subject)
	require.Equal(t, getEmailContentConfig(defaultTemplateBodies, ConfirmationTemplate, ""), shown.Body)
}
