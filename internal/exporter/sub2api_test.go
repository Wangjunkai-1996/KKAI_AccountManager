package exporter

import "testing"

func TestFingerprintDefault(t *testing.T) {
	data := GenerateSub2APIJson([]*AccountResult{{Email: "fixture@example.test", Success: true, AccessToken: "at", RefreshToken: "rt"}})
	if len(data.Accounts) != 1 || data.Accounts[0].Extra.CodexFingerprintMode != "device" {
		t.Fatal("CLI export must default to device")
	}
	if e := data.Accounts[0].Extra; !e.WSv2Enabled || e.WSv2Mode != "ctx_pool" {
		t.Fatal("expected WSv2 ctx_pool")
	}
}
