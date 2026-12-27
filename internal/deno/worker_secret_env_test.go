package deno

import (
	"slices"
	"testing"

	"github.com/supatype/server/internal/config"
)

// A server that runs Deno itself is both ends: the child is given the secret the server sends.
func TestEdgeSubprocessEnvGivesTheChildTheWorkerSecret(t *testing.T) {
	got := EdgeSubprocessEnv(&config.Config{WorkerSecret: " the-secret "}, "")
	if !slices.Contains(got, "SUPATYPE_WORKER_SECRET=the-secret") {
		t.Errorf("env = %v", got)
	}
}
