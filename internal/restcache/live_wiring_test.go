package restcache

import "testing"

// wireInvalidation attaches whatever tells the cache that a table changed to a live cache's deps, and
// returns them. Nothing does yet, so the deps come back as they went in.
func wireInvalidation(_ *testing.T, _ *liveFixture, d Deps) Deps { return d }
