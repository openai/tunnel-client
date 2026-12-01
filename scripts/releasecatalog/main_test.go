package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckedInCatalog(t *testing.T) {
	t.Parallel()
	if err := run("../..", []string{"check"}, githubReleaseData); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseTag(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, source, pending, tag string
		wantError                  bool
	}{
		{"stable ready", "1.1.0", "1.1.0", "v1.1.0", false},
		{"unstaged", "1.1.0", "", "v1.1.0", true},
		{"mismatched candidate", "1.1.0", "1.2.0", "v1.1.0", true},
		{"mismatched tag", "1.1.0", "1.1.0", "v1.2.0", true},
		{"already published", "1.0.0", "", "v1.0.0", true},
		{"development", "1.1.0-dev", "", "v1.1.0-dev", false},
		{"release candidate", "1.1.0-rc.1", "", "v1.1.0-rc.1", false},
		{"candidate with pending stable", "1.1.0-rc.1", "1.1.0", "v1.1.0-rc.1", true},
		{"unsupported tag", "1.1.0+custom", "", "v1.1.0+custom", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := catalog{Latest: "1.0.0", Pending: tt.pending, Releases: map[string]string{"1.0.0": "2026-01-01T00:00:00Z"}}
			if err := c.checkTag(tt.source, tt.tag); (err != nil) != tt.wantError {
				t.Errorf("checkTag(%q, %q) = %v", tt.source, tt.tag, err)
			}
		})
	}
}

func TestPublishedCatalog(t *testing.T) {
	t.Parallel()
	latest := release{Tag: "v0.0.10", PublishedAt: "2026-01-01T00:00:00Z"}
	legacy := release{Tag: "v.0.0.3", PublishedAt: "2025-03-03T01:02:03Z"}
	newer := release{Tag: "v0.0.11", PublishedAt: "2026-02-02T00:00:00Z"}
	history := []release{latest, legacy, newer,
		{Tag: "v0.0.12-dev", Prerelease: true},
		{Tag: "v0.0.12", Draft: true},
	}
	var stream strings.Builder
	for _, item := range history {
		if err := json.NewEncoder(&stream).Encode(item); err != nil {
			t.Fatal(err)
		}
	}
	got, err := publishedCatalog(latest, strings.NewReader(stream.String()), "0.0.12", latest.Tag)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"0.0.10": latest.PublishedAt, "0.0.3": legacy.PublishedAt, "0.0.11": newer.PublishedAt}
	if got.Latest != "0.0.10" || got.Pending != "0.0.12" || !maps.Equal(got.Releases, want) {
		t.Errorf("unexpected catalog %+v", got)
	}
	for _, tt := range []struct {
		name, tag string
		latest    release
		extra     release
	}{
		{"missing or draft tag", "v0.0.12", latest, release{Draft: true}},
		{"prerelease tag", "v0.0.12-dev", latest, release{Draft: true}},
		{"duplicate stable tag", "", latest, latest},
		{"unknown stable tag", "", latest, release{Tag: "v.custom"}},
		{"invalid publication time", "", latest, release{Tag: "v0.0.13", PublishedAt: "2026-02-30"}},
		{"conflicting latest time", "", release{Tag: latest.Tag, PublishedAt: newer.PublishedAt}, release{Draft: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			extra, err := json.Marshal(tt.extra)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := publishedCatalog(tt.latest, strings.NewReader(stream.String()+string(extra)), "0.0.12-dev", tt.tag); err == nil {
				t.Fatal("expected an invalid published catalog")
			}
		})
	}
}

// The tag keeps the pending record. The final check reads the moving default branch.
func TestStableReleaseHandoff(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg/version"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeVersion := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "pkg/version/VERSION"), []byte(version+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := release{Tag: "v1.0.0", PublishedAt: "2026-02-01T00:00:00Z"}
	next := release{Tag: "v1.1.0", PublishedAt: "2026-03-03T12:34:56Z"}
	initial := catalog{Latest: "1.0.0", Releases: map[string]string{"1.0.0": old.PublishedAt}}
	if err := save(filepath.Join(root, filename), initial); err != nil {
		t.Fatal(err)
	}
	latest := old
	history := []release{old}
	fetch := func(source, tag string) (catalog, error) {
		var stream strings.Builder
		for _, r := range history {
			if err := json.NewEncoder(&stream).Encode(r); err != nil {
				return catalog{}, err
			}
		}
		return publishedCatalog(latest, strings.NewReader(stream.String()), source, tag)
	}
	check := func(valid bool, args ...string) {
		t.Helper()
		if err := run(root, args, fetch); (err == nil) != valid {
			t.Fatalf("%v: %v, want success %v", args, err, valid)
		}
	}
	writeVersion("1.1.0")
	check(false, "tag", next.Tag)
	check(true, "stage", "1.1.0")
	check(true, "tag", next.Tag)
	check(true, "verify")
	check(false, "verify", next.Tag)
	latest = next
	history = append(history, next)
	check(false, "verify", next.Tag)
	check(true, "sync")
	check(true, "verify", next.Tag)
	check(false, "tag", next.Tag)
	// A syntactically valid, hand-entered date must fail even when the tag matches.
	updated, err := load(filepath.Join(root, filename))
	if err != nil {
		t.Fatal(err)
	}
	updated.Releases["1.1.0"] = old.PublishedAt
	if err := save(filepath.Join(root, filename), updated); err != nil {
		t.Fatal(err)
	}
	check(false, "verify", next.Tag)
	check(true, "sync")
	writeVersion("1.2.0-dev")
	check(true, "verify", next.Tag)
}
