package version

import "testing"

func TestBuildTimestampAndInitState(t *testing.T) {
	_ = buildTimestamp()
	if BuildDate == "" {
		t.Log("build timestamp unavailable in test build")
	}
	if Version == "" {
		t.Fatal("Version should have a default")
	}
}
