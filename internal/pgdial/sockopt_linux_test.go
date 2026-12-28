package pgdial

import (
	"context"
	"net"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// sockopt reads one socket option back from an open connection.
func sockopt(t *testing.T, conn net.Conn, level, option int) int {
	t.Helper()
	sc, ok := conn.(syscall.Conn)
	require.True(t, ok)
	raw, err := sc.SyscallConn()
	require.NoError(t, err)
	var value int
	var getErr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		value, getErr = unix.GetsockoptInt(int(fd), level, option)
	}))
	require.NoError(t, getErr)
	return value
}

func dialThrough(t *testing.T, dsn, network, addr string) net.Conn {
	t.Helper()
	cfg, err := ParseConfig(dsn)
	require.NoError(t, err)
	conn, err := cfg.DialFunc(context.Background(), network, addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestSocketOptions(t *testing.T) {
	addr := silentServer(t)
	for _, suffix := range []string{"", "?connect_timeout=30"} {
		t.Run("dsn"+suffix, func(t *testing.T) {
			conn := dialThrough(t, "postgres://u:p@"+addr+"/app"+suffix, "tcp", addr)

			assert.Equal(t, 1, sockopt(t, conn, unix.SOL_SOCKET, unix.SO_KEEPALIVE))
			assert.Equal(t, 5, sockopt(t, conn, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE))
			assert.Equal(t, 2, sockopt(t, conn, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL))
			assert.Equal(t, 3, sockopt(t, conn, unix.IPPROTO_TCP, unix.TCP_KEEPCNT))
			assert.Equal(t, 10000, sockopt(t, conn, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT))
		})
	}
}

func TestUnixSocketStillDials(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".s.PGSQL.5432")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	dialThrough(t, "host="+filepath.Dir(path)+" user=u dbname=app", "unix", path)
}
