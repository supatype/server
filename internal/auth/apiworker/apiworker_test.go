package apiworker

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/supatype/server/internal/auth/mailer/templatemailer"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/testutil"
)

func TestWorkReleasesIdleConnectionsWhenStopped(t *testing.T) {
	const appName = "apiworker_release_idle_test"
	const inUse = 3

	config, err := conf.LoadGlobalKeepingEnv("../../../hack/test.env")
	require.NoError(t, err)
	config.DB.MaxPoolSize = 5
	config.IndexWorker.EnsureUserSearchIndexesExist = false
	config.IndexWorker.MaxUsersThreshold = 0
	observer, err := storage.Dial(config)
	require.NoError(t, err)
	defer observer.Close()

	config.DB.URL += "?application_name=" + appName
	db, err := storage.Dial(config)
	require.NoError(t, err)
	defer db.Close()

	open := func() int {
		var n int
		require.NoError(t, observer.RawQuery(
			"SELECT count(*) FROM pg_stat_activity WHERE application_name = ?", appName).First(&n))
		return n
	}
	noneOpen := func() bool { return open() == 0 }
	useAtOnce := func() {
		var eg errgroup.Group
		for range inUse {
			eg.Go(func() error { return db.RawQuery("SELECT pg_sleep(0.2)").Exec() })
		}
		require.NoError(t, eg.Wait())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	worker := New(config, templatemailer.NewCache(), db, logrus.NewEntry(logrus.StandardLogger()))
	go func() { stopped <- worker.Work(ctx) }()

	testutil.Eventually(t, "a running server to keep its connections open between requests", func() bool {
		useAtOnce()
		return open() >= inUse
	})

	cancel()
	require.ErrorIs(t, <-stopped, context.Canceled)
	testutil.Eventually(t, "a stopping server to let go of its idle connections", noneOpen)

	useAtOnce()
	testutil.Eventually(t, "a draining request to give its connection back", noneOpen)
}
