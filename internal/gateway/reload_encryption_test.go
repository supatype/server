package gateway

import (
	"errors"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/conf"
)

// Each reload hands its database encryption settings on, so connection keys switch with the auth
// half and not only after a restart.
func TestReloadHandsOnTheEncryptionSettings(t *testing.T) {
	var got conf.DatabaseEncryptionConfiguration
	r := &apiReloader{encryption: func(cfg conf.DatabaseEncryptionConfiguration) error {
		got = cfg
		return nil
	}}
	want := conf.DatabaseEncryptionConfiguration{Encrypt: true, EncryptionKeyID: "k1"}
	r.followEncryption(want)
	if got.EncryptionKeyID != "k1" || !got.Encrypt {
		t.Fatalf("handed on %+v, want %+v", got, want)
	}
}

// A set the receiver refuses is logged as an error, and the reload carries on.
func TestReloadLogsRefusedEncryptionSettings(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	r := &apiReloader{encryption: func(conf.DatabaseEncryptionConfiguration) error { return errors.New("unusable") }}
	r.followEncryption(conf.DatabaseEncryptionConfiguration{Encrypt: true})
	entry := hook.LastEntry()
	if entry == nil || entry.Level != logrus.ErrorLevel {
		t.Fatalf("no error was logged for a refused set: %+v", entry)
	}
}

// A server with nothing outside the auth API to tell skips the step.
func TestReloadWithNoEncryptionReceiver(t *testing.T) {
	(&apiReloader{}).followEncryption(conf.DatabaseEncryptionConfiguration{Encrypt: true})
}
