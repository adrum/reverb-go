package main

import (
	"runtime/debug"
	"time"
)

// buildInfo is what the binary reports about itself, via --version, the admin
// UI, and GET {prefix}/api/meta.
type buildInfo struct {
	Version string
	Commit  string
	Date    string
}

// resolveBuildInfo picks the best available build metadata from three sources,
// in descending order of authority:
//
//  1. -ldflags "-X main.version=... -X main.commit=... -X main.date=..." —
//     what GoReleaser injects from the git tag on a real release, and what the
//     Dockerfile injects from --build-arg VERSION.
//  2. The VCS stamps Go embeds automatically for any build made inside a git
//     checkout (vcs.revision / vcs.time / vcs.modified). These survive
//     -trimpath, so a plain `go build ./cmd/reverb` can report the commit it
//     came from instead of claiming to be "dev".
//  3. The compiled-in defaults.
//
// Docker builds get no VCS stamps — .dockerignore excludes .git — so for those
// --build-arg VERSION is the only thing standing between the image and "dev".
//
// read is injected so the resolution logic is testable without rebuilding.
func resolveBuildInfo(ldVersion, ldCommit, ldDate string, read func() (*debug.BuildInfo, bool)) buildInfo {
	out := buildInfo{Version: ldVersion, Commit: ldCommit, Date: ldDate}

	var revision, vcsTime string
	var dirty bool
	if bi, ok := read(); ok && bi != nil {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				revision = s.Value
			case "vcs.time":
				vcsTime = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}

	// A version of "dev" (or empty) means no ldflags were passed.
	if out.Version == "" || out.Version == "dev" {
		if revision != "" {
			out.Version = shortRevision(revision)
			if dirty {
				out.Version += "-dirty"
			}
		} else {
			out.Version = "dev"
		}
	}

	if out.Commit == "" || out.Commit == "none" {
		if revision != "" {
			out.Commit = revision
		} else {
			out.Commit = "none"
		}
	}

	if out.Date == "" || out.Date == "unknown" {
		if vcsTime != "" {
			out.Date = vcsTime
		} else {
			out.Date = "unknown"
		}
	}

	return out
}

// shortRevision trims a git SHA to the conventional 7 characters.
func shortRevision(rev string) string {
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}

// String renders the one-line form used by --version.
func (b buildInfo) String() string {
	return "reverb-go " + b.Version + " (commit " + b.Commit + ", built " + b.formattedDate() + ")"
}

// formattedDate normalises the RFC3339 stamp Go embeds into something closer
// to what GoReleaser passes, so the two sources read alike.
func (b buildInfo) formattedDate() string {
	if t, err := time.Parse(time.RFC3339, b.Date); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05Z")
	}
	return b.Date
}
