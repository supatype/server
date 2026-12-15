package connections

import "testing"

func TestARenewReportMergesAnotherPassesCounts(t *testing.T) {
	total := RenewReport{Renewed: 1, Skipped: 2}
	total.merge(RenewReport{Renewed: 3, Reauth: 4, Retrying: 5, Skipped: 6})
	if want := (RenewReport{Renewed: 4, Reauth: 4, Retrying: 5, Skipped: 8}); total != want {
		t.Errorf("merged = %+v, want %+v", total, want)
	}
}
