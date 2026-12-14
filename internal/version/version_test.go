package version

import "testing"

func TestModuleVersion(t *testing.T) {
	for in, want := range map[string]string{
		"v0.5.0":     "0.5.0",
		"v1.2.3-rc1": "1.2.3-rc1",
		"(devel)":    "dev",
		"":           "dev",
	} {
		if got := moduleVersion(in, "dev"); got != want {
			t.Errorf("moduleVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestString(t *testing.T) {
	full := Info{Version: "0.5.0", Commit: "c28198d8fb71f057", Date: "2026-12-14T23:01:20Z", GoVersion: "go1.26.12", Platform: "linux/amd64"}
	if got, want := full.String(), "bilge-pump 0.5.0 (commit c28198d8fb71, built 2026-12-14T23:01:20Z, go1.26.12, linux/amd64)"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	bare := Info{Version: "0.5.0", GoVersion: "go1.26.12", Platform: "linux/amd64"}
	if got, want := bare.String(), "bilge-pump 0.5.0 (go1.26.12, linux/amd64)"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}
