package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata/govulncheck-xnet.json is govulncheck v1.10.0's real output for a
// binary built against golang.org/x/net v0.17.0 that calls html.Parse,
// trimmed to three vulnerabilities, one at each level.
func TestParseGovulncheck(t *testing.T) {
	b, err := os.ReadFile("testdata/govulncheck-xnet.json")
	if err != nil {
		t.Fatal(err)
	}
	res, err := parseGovulncheck(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if res.scanner != "govulncheck v1.10.0" || res.db != "https://vuln.go.dev as of 2026-11-11T02:51:11Z" {
		t.Errorf("scanner %q, db %q", res.scanner, res.db)
	}
	var got []string
	for _, f := range res.findings {
		got = append(got, f.Reach+" "+f.ID+" "+f.Package+" "+f.Version+" -> "+f.Fixed)
	}
	want := []string{
		// Called first; GO-2024-3333 has findings at all three levels.
		"called GO-2024-3333 golang.org/x/net v0.17.0 -> v0.33.0",
		"called GO-2026-4441 golang.org/x/net v0.17.0 -> v0.45.0",
		"required GO-2024-2687 golang.org/x/net v0.17.0 -> v0.23.0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	f := res.findings[0]
	if f.Ecosystem != "Go" || !strings.Contains(f.Summary, "golang.org/x/net/html") || len(f.Aliases) == 0 || f.Aliases[0] != "CVE-2024-45338" {
		t.Errorf("about: %+v", f)
	}
}

func TestParseGovulncheckClean(t *testing.T) {
	res, err := parseGovulncheck(strings.NewReader(`{"config":{"scanner_name":"govulncheck","scanner_version":"v1.10.0"}}{"progress":{"message":"x"}}`))
	if err != nil || len(res.findings) != 0 || res.scanner != "govulncheck v1.10.0" {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := parseGovulncheck(strings.NewReader(`{"config":`)); err == nil {
		t.Error("cut-off output accepted")
	}
}

// workspace is a repo checkout whose build wrote bin/app: a copy of this
// test binary, so it's a real Go binary.
func workspace(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := copyFile(self, filepath.Join(dir, "bin/app")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "bin/notes.txt"), []byte("not a binary"), 0o644)
	return dir
}

func TestKeepArtifacts(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	ws := workspace(t)
	bins := map[string]string{"bin/app": "x", "bin/notes.txt": "y"}

	// A pull request isn't deployed, so it isn't kept.
	keepArtifacts(cfg, Build{Repo: "o/r", SHA: "pr1", Event: "pull_request", Binaries: bins}, ws)
	if arts, _ := keptArtifacts(cfg, "", ""); len(arts) != 0 {
		t.Fatalf("kept a PR: %+v", arts)
	}

	for i := range keepPerRepo + 2 {
		sha := "sha" + string(rune('a'+i))
		if err := keepArtifacts(cfg, Build{Repo: "o/r", SHA: sha, Event: "push", Binaries: bins}, ws); err != nil {
			t.Fatal(err)
		}
		// Directory times are what pruning goes by; make them distinct.
		at := time.Now().Add(-time.Hour + time.Duration(i)*time.Minute)
		os.Chtimes(filepath.Join(cfg.ArtifactDir(), "o/r", sha), at, at)
	}
	keepArtifacts(cfg, Build{Repo: "o/other", SHA: "s1", Event: "push", Binaries: bins}, ws)
	pruneArtifacts(filepath.Join(cfg.ArtifactDir(), "o/r"), keepPerRepo)

	arts, err := keptArtifacts(cfg, "o/r", "")
	if err != nil {
		t.Fatal(err)
	}
	shas := map[string]bool{}
	for _, a := range arts {
		shas[a.sha] = true
	}
	if len(shas) != keepPerRepo || shas["shaa"] || shas["shab"] || !shas["shag"] {
		t.Errorf("kept %v", shas)
	}
	if one, _ := keptArtifacts(cfg, "o/r", "shag"); len(one) != 2 || one[0].repo != "o/r" || one[0].name != "bin/app" {
		t.Errorf("one commit: %+v", one)
	}
}

func TestAuditArtifacts(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	keepArtifacts(cfg, Build{Repo: "o/r", SHA: "abc123", Event: "push", Binaries: map[string]string{"bin/app": "x", "bin/notes.txt": "y"}}, workspace(t))
	fixture, _ := os.ReadFile("testdata/govulncheck-xnet.json")

	defer func(old func(context.Context, string) ([]byte, error)) { runGovulncheck = old }(runGovulncheck)
	var scanned []string
	runGovulncheck = func(_ context.Context, path string) ([]byte, error) {
		scanned = append(scanned, filepath.Base(path))
		return fixture, nil
	}
	arts, _ := keptArtifacts(cfg, "", "")
	audits := auditArtifacts(context.Background(), cfg, arts)

	// The text file has no scanner: skipped, not "clean".
	if len(scanned) != 1 || scanned[0] != "app" || len(audits) != 1 {
		t.Fatalf("scanned %v, audits %+v", scanned, audits)
	}
	a := audits[0]
	if a.Repo != "o/r" || a.SHA != "abc123" || a.Artifact != "bin/app" || len(a.SHA256) != 64 || len(a.Findings) != 3 || a.Error != "" {
		t.Errorf("audit %+v", a)
	}

	// A failed scan is recorded as one, with no findings: unknown, not clean.
	runGovulncheck = func(context.Context, string) ([]byte, error) { return nil, errors.New("no network") }
	auditArtifacts(context.Background(), cfg, arts)

	all, err := readAudits(cfg.AuditPath())
	if err != nil || len(all) != 2 {
		t.Fatalf("%d audits, %v", len(all), err)
	}
	latest := latestAudits(all)
	if len(latest) != 1 || latest[0].Error != "no network" {
		t.Errorf("latest %+v", latest)
	}

	var out bytes.Buffer
	printAudits(&out, audits)
	for _, s := range []string{"o/r abc123 bin/app  3 known vulnerabilities", "called    GO-2024-3333", "fixed in v0.33.0"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("printed lacks %q:\n%s", s, out.String())
		}
	}
}
