package v0hooks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/hooks/hookshttp"
	"github.com/supatype/server/internal/conf"
)

// The log names a hook by its scheme, host and path. What else its address holds may be a secret.
func TestLogsNameAHookWithoutItsSecrets(t *testing.T) {
	answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer answers.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	level := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	defer logrus.SetLevel(level)
	hook := logtest.NewGlobal()
	defer logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))

	secretly := func(base string) string {
		return strings.Replace(base, "://", "://user-secret:pass-secret@", 1) + "/auth/hook?key=query-secret#fragment-secret"
	}
	for name, uri := range map[string]string{
		"answers": secretly(answers.URL), "does not answer": secretly(closed.URL),
		"unsupported": secretly("ftp://127.0.0.1"), "unreadable": secretly("https://127.0.0.1:port-secret"),
	} {
		t.Run(name, func(t *testing.T) {
			hook.Reset()
			config := &conf.GlobalConfiguration{}
			config.Hook.SendSMS = conf.ExtensibilityPointConfiguration{Enabled: true, URI: uri}
			manager := NewManager(config, hookshttp.New(hookshttp.WithTimeout(time.Second), hookshttp.WithBackoff(time.Millisecond)), nil)
			r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", nil)
			err := manager.InvokeHook(nil, r, &SendSMSInput{}, &SendSMSOutput{})
			if err != nil {
				require.NotContains(t, err.Error(), "secret")
			}
			named := false
			for _, entry := range hook.AllEntries() {
				line, lerr := entry.String()
				require.NoError(t, lerr)
				require.NotContains(t, line, "secret")
				named = named || strings.Contains(line, "/auth/hook")
			}
			require.Equal(t, strings.HasSuffix(name, "answer") || name == "answers", named, "the log still says which hook")
		})
	}
}
