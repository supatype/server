// Package pgdial is the only place Postgres connections are configured to dial.
//
// When a database's machine dies without closing its TCP connections, the kernel by default
// resends unacknowledged data for about 15 minutes and the connection hangs that long. The
// settings here fail it within seconds, so the caller can connect to the new primary.
package pgdial

import (
	"context"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	keepAliveIdle     = 5 * time.Second
	keepAliveInterval = 2 * time.Second
	keepAliveCount    = 3

	// userTimeout is how long sent data may go unacknowledged before the connection fails.
	userTimeout = 10 * time.Second

	// connectTimeout applies when the DSN sets no connect_timeout, or sets it to 0.
	connectTimeout = 5 * time.Second
)

var dialer = net.Dialer{
	KeepAliveConfig: net.KeepAliveConfig{
		Enable:   true,
		Idle:     keepAliveIdle,
		Interval: keepAliveInterval,
		Count:    keepAliveCount,
	},
	Control: control,
}

// control sets the TCP options Go has no field for. Unix sockets have none.
func control(network, _ string, conn syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return nil
	}
	return setUserTimeout(conn, userTimeout)
}

func configure(cfg *pgx.ConnConfig) {
	cfg.DialFunc = dialer.DialContext
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = connectTimeout
	}
}

// ParseConfig stands in for pgx.ParseConfig.
func ParseConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	configure(cfg)
	return cfg, nil
}

// ParsePoolConfig stands in for pgxpool.ParseConfig.
func ParsePoolConfig(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	configure(cfg.ConnConfig)
	return cfg, nil
}

// Connect stands in for pgx.Connect.
func Connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// NewPool stands in for pgxpool.New.
func NewPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := ParsePoolConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}
