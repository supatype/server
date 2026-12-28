package pgdial

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnectTimeout(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want time.Duration
	}{
		{"URL without one", "postgres://u:p@db:5432/app", 5 * time.Second},
		{"URL with one", "postgres://u:p@db:5432/app?connect_timeout=30", 30 * time.Second},
		{"keyword/value without one", "host=db user=u dbname=app", 5 * time.Second},
		{"keyword/value with one", "host=db user=u connect_timeout=2", 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGCONNECT_TIMEOUT", "")
			cfg, err := ParseConfig(tc.dsn)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.ConnectTimeout)

			pool, err := ParsePoolConfig(tc.dsn)
			require.NoError(t, err)
			assert.Equal(t, tc.want, pool.ConnConfig.ConnectTimeout)
		})
	}
}

// silentServer accepts connections and never answers, like a machine that stopped mid-handshake.
func silentServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return listener.Addr().String()
}

func TestConnectGivesUpOnASilentServer(t *testing.T) {
	t.Setenv("PGCONNECT_TIMEOUT", "")
	dsn := "postgres://u:p@" + silentServer(t) + "/app?sslmode=disable"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	started := time.Now()
	_, err := Connect(ctx, dsn)
	require.Error(t, err)
	assert.Less(t, time.Since(started), 10*time.Second)
}

func TestNewPoolRefusesAnUnreadableDSN(t *testing.T) {
	_, err := NewPool(context.Background(), "postgres://%zz")
	assert.Error(t, err)
	_, err = Connect(context.Background(), "postgres://%zz")
	assert.Error(t, err)
}
