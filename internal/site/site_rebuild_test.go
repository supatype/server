package site

import (
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// A deployment that answers a content rebuild says so in its pointer. Once that version is the one
// being served, the gateway tells whoever asked, so the rebuild can be marked deployed.
func TestServingAVersionThatAnswersARebuildReportsIt(t *testing.T) {
	cp := newControlPlane(t)
	cp.add("d1", map[string]string{"index.html": "one"})
	cp.add("d2", map[string]string{"index.html": "two"})
	served := make(chan *proxy.SiteRef, 4)
	s := newSyncer(t, cp, func(c *Config) { c.OnServed = func(ref *proxy.SiteRef) { served <- ref } })

	rollback := cp.ref("d1")
	mustSync(t, s, rollback)
	select {
	case ref := <-served:
		t.Fatalf("a pointer with no rebuild_id was reported: %+v", ref)
	case <-time.After(200 * time.Millisecond):
	}

	answer := cp.ref("d2")
	answer.RebuildID = "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"
	mustSync(t, s, answer)
	select {
	case ref := <-served:
		if ref.RebuildID != answer.RebuildID || ref.Version != answer.Version {
			t.Errorf("reported %+v", ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the deployment that answered a rebuild was not reported")
	}
}
