package proxy

import "testing"

func TestAGatewayThatSaysNothingKeepsNoLine(t *testing.T) {
	if (AppMCPLine{}).Kept() || !(AppMCPLine{Version: AppMCPLineVersion}).Kept() {
		t.Error("only a gateway that names a version keeps a line")
	}
}
