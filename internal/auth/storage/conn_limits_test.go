package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

func TestConnLimitsKeepIdleConnectionsWhenUnset(t *testing.T) {
	tests := []struct {
		name         string
		cfg          conf.DBConfiguration
		wantIdle     int
		wantIdleTime time.Duration
	}{
		{"unset follows the pool size", conf.DBConfiguration{MaxPoolSize: 10}, 10, defaultConnMaxIdleTime},
		{"unset with an unlimited pool keeps a few", conf.DBConfiguration{}, defaultMaxIdleConns, defaultConnMaxIdleTime},
		{"a set size is kept", conf.DBConfiguration{MaxPoolSize: 10, MaxIdlePoolSize: 3}, 3, defaultConnMaxIdleTime},
		{"a negative size still means none", conf.DBConfiguration{MaxPoolSize: 10, MaxIdlePoolSize: -1}, -1, defaultConnMaxIdleTime},
		{"a set idle time is kept", conf.DBConfiguration{MaxPoolSize: 10, ConnMaxIdleTime: time.Minute}, 10, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cl := newConnLimitsFromConfig(&tc.cfg)
			require.Equal(t, tc.cfg.MaxPoolSize, cl.MaxOpenConns)
			require.Equal(t, tc.wantIdle, cl.MaxIdleConns)
			require.Equal(t, tc.wantIdleTime, cl.ConnMaxIdleTime)
		})
	}
}
