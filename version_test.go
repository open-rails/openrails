package openrails

import "testing"

func TestVersionAndBuildInfo(t *testing.T) {
	v := Version()
	info := BuildInfo()
	if v == "" || v != info.Version {
		t.Fatalf("Version() = %q, BuildInfo().Version = %q; want non-empty and equal", v, info.Version)
	}
	if info.Commit == "" || info.Date == "" {
		t.Fatalf("BuildInfo() = %+v; want non-empty Commit and Date", info)
	}
	if s := info.String(); s == "" {
		t.Fatal("BuildInfo().String() returned empty string")
	}
}
