package version

import (
	"runtime/debug"
	"testing"
)

func TestBuildTimestampAndInitState(t *testing.T) {
	_ = buildTimestamp()
	if BuildDate == "" {
		t.Log("build timestamp unavailable in test build")
	}
	if Version == "" {
		t.Fatal("Version should have a default")
	}
}

func TestBuildTimestampBuildInfoBranches(t *testing.T) {
	orig := readBuildInfo
	t.Cleanup(func() { readBuildInfo = orig })

	readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }
	if got := buildTimestamp(); got != "" {
		t.Fatalf("missing build info timestamp=%q", got)
	}
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.time", Value: "not-a-timestamp"},
		}}, true
	}
	if got := buildTimestamp(); got != "" {
		t.Fatalf("malformed timestamp=%q", got)
	}
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.time", Value: "2026-06-23T14:14:00Z"},
		}}, true
	}
	if got := buildTimestamp(); got != "2026-06-23-1414" {
		t.Fatalf("build timestamp=%q", got)
	}
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{}}, true
	}
	if got := buildTimestamp(); got != "" {
		t.Fatalf("missing vcs.time timestamp=%q", got)
	}
}

func TestInitVersionBranches(t *testing.T) {
	oldVersion, oldBuildDate := Version, BuildDate
	t.Cleanup(func() {
		Version, BuildDate = oldVersion, oldBuildDate
	})

	BuildDate = "2026-06-23-1414"
	Version = "0.0.0-dev"
	initVersion()
	if Version != "0.0.0-dev-2026-06-23-1414" {
		t.Fatalf("Version=%q", Version)
	}

	BuildDate = "2026-06-23-1414"
	Version = "1.2.3"
	initVersion()
	if Version != "1.2.3" {
		t.Fatalf("release Version=%q", Version)
	}
}
