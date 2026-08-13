package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

// stamps builds a fake ReadBuildInfo result carrying the VCS settings Go
// embeds for builds made inside a git checkout.
func stamps(revision, vcsTime string, modified bool) func() (*debug.BuildInfo, bool) {
	return func() (*debug.BuildInfo, bool) {
		bi := &debug.BuildInfo{}
		if revision != "" {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: "vcs.revision", Value: revision})
		}
		if vcsTime != "" {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: "vcs.time", Value: vcsTime})
		}
		bi.Settings = append(bi.Settings, debug.BuildSetting{
			Key: "vcs.modified", Value: map[bool]string{true: "true", false: "false"}[modified],
		})
		return bi, true
	}
}

func noBuildInfo() (*debug.BuildInfo, bool) { return nil, false }

const (
	fullSHA  = "749c9e051886f887836f8096796fa54d1d2d3a66"
	shortSHA = "749c9e0"
	stampT   = "2026-08-13T01:59:35Z"
)

// A tagged release passes ldflags; those must win over anything embedded.
func TestResolveBuildInfo_LdflagsWin(t *testing.T) {
	got := resolveBuildInfo("v1.2.3", "abc1234", "2026-01-01T00:00:00Z", stamps(fullSHA, stampT, true))

	if got.Version != "v1.2.3" {
		t.Fatalf("Version = %q, want the ldflags value", got.Version)
	}
	if got.Commit != "abc1234" {
		t.Fatalf("Commit = %q, want the ldflags value", got.Commit)
	}
	if got.Date != "2026-01-01T00:00:00Z" {
		t.Fatalf("Date = %q, want the ldflags value", got.Date)
	}
}

// A plain `go build` inside the checkout should report the commit rather than
// claiming to be "dev".
func TestResolveBuildInfo_FallsBackToVCSStamps(t *testing.T) {
	got := resolveBuildInfo("dev", "none", "unknown", stamps(fullSHA, stampT, false))

	if got.Version != shortSHA {
		t.Fatalf("Version = %q, want the short revision %q", got.Version, shortSHA)
	}
	if got.Commit != fullSHA {
		t.Fatalf("Commit = %q, want the full revision", got.Commit)
	}
	if got.Date != stampT {
		t.Fatalf("Date = %q, want the vcs.time stamp", got.Date)
	}
}

func TestResolveBuildInfo_MarksDirtyTree(t *testing.T) {
	got := resolveBuildInfo("dev", "none", "unknown", stamps(fullSHA, stampT, true))

	if got.Version != shortSHA+"-dirty" {
		t.Fatalf("Version = %q, want a -dirty suffix", got.Version)
	}
}

// Docker builds see no .git (excluded by .dockerignore) and, without a
// --build-arg, no ldflags either.
func TestResolveBuildInfo_NoStampsNoLdflags(t *testing.T) {
	got := resolveBuildInfo("dev", "none", "unknown", noBuildInfo)

	if got.Version != "dev" || got.Commit != "none" || got.Date != "unknown" {
		t.Fatalf("want the compiled-in defaults, got %+v", got)
	}
}

// An image built with --build-arg VERSION but no .git: version is real, the
// rest stay unknown rather than being invented.
func TestResolveBuildInfo_LdflagsVersionOnly(t *testing.T) {
	got := resolveBuildInfo("v0.4.0", "none", "unknown", noBuildInfo)

	if got.Version != "v0.4.0" {
		t.Fatalf("Version = %q", got.Version)
	}
	if got.Commit != "none" || got.Date != "unknown" {
		t.Fatalf("want untouched defaults for commit/date, got %+v", got)
	}
}

func TestResolveBuildInfo_EmptyValuesTreatedAsUnset(t *testing.T) {
	got := resolveBuildInfo("", "", "", stamps(fullSHA, stampT, false))

	if got.Version != shortSHA {
		t.Fatalf("Version = %q, want the short revision", got.Version)
	}
	if got.Commit != fullSHA {
		t.Fatalf("Commit = %q", got.Commit)
	}
}

func TestBuildInfoString(t *testing.T) {
	s := buildInfo{Version: "v1.2.3", Commit: "abc1234", Date: stampT}.String()

	for _, want := range []string{"reverb-go", "v1.2.3", "abc1234", stampT} {
		if !strings.Contains(s, want) {
			t.Fatalf("--version output %q missing %q", s, want)
		}
	}
}

// Whichever source the date came from, --version renders it the same way.
func TestBuildInfoStringNormalisesDate(t *testing.T) {
	withOffset := buildInfo{Version: "v1", Commit: "c", Date: "2026-08-13T03:59:35+02:00"}.String()
	withZulu := buildInfo{Version: "v1", Commit: "c", Date: "2026-08-13T01:59:35Z"}.String()

	if withOffset != withZulu {
		t.Fatalf("date rendering differs by source:\n  %s\n  %s", withOffset, withZulu)
	}
}

func TestBuildInfoStringPassesThroughUnparsableDate(t *testing.T) {
	s := buildInfo{Version: "dev", Commit: "none", Date: "unknown"}.String()

	if !strings.Contains(s, "unknown") {
		t.Fatalf("want the literal date passed through, got %q", s)
	}
}
