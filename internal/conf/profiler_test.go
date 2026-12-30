package conf

import (
	"testing"

	"github.com/kelseyhightower/envconfig"
	"github.com/stretchr/testify/require"
)

// hostedAppPort is where Supatype Cloud points SUPATYPE_APP_ADDR. A profiler on
// the same port takes it first, and the server then exits because its app
// listener cannot start.
const hostedAppPort = "9998"

func TestProfilerDefaultPortLeavesTheAppListenerAlone(t *testing.T) {
	var profiler ProfilerConfig
	require.NoError(t, envconfig.Process("profiler_default_port_test", &profiler))

	require.False(t, profiler.Enabled)
	require.Equal(t, "localhost", profiler.Host)
	require.NotEqual(t, hostedAppPort, profiler.Port)
}
