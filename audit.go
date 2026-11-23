package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Audits answer "does what we built have known vulnerabilities?" about the
// built artifacts themselves, not the source: unit deploys only binaries
// byte-identical to Punchcard's, so an audit of Punchcard's copy is an
// audit of what runs. And it's asked again every night, because a binary
// that was clean when it was built isn't clean forever.
//
// Punchcard keeps the artifacts of the last few builds of each repo, audits
// each one right after its build and again every night, and appends one
// Audit per artifact to audits.jsonl.
//
// The record doesn't depend on Go. A Finding is shaped after OSV, the
// format Go, PyPI, npm and crates.io all publish in, and a scanner is
// anything that understands one kind of artifact: govulncheck reads Go
// binaries today; a Python scanner would read the lockfile a build leaves
// behind, with pip-audit or osv-scanner, and write the same Findings.

// Audit is one check of one artifact against the vulnerabilities known at
// the time.
type Audit struct {
	Repo     string    `json:"repo"`
	SHA      string    `json:"sha"`      // the commit the artifact was built from
	Artifact string    `json:"artifact"` // "bin/punchcard", as in Build.Binaries
	SHA256   string    `json:"sha256"`   // of the artifact: what a deploy is matched by
	Scanner  string    `json:"scanner,omitempty"`
	DB       string    `json:"db,omitempty"` // the vulnerability database, and how recent it was
	Checked  time.Time `json:"checked"`
	Findings []Finding `json:"findings,omitempty"`
	// Error says the scan failed. Then no Findings means "don't know",
	// never "clean".
	Error string `json:"error,omitempty"`
}

// Finding is one known vulnerability in an artifact.
type Finding struct {
	ID        string   `json:"id"`                // the database's own: GO-2026-4441, PYSEC-2024-1, GHSA-…
	Aliases   []string `json:"aliases,omitempty"` // CVE-…, GHSA-…
	Summary   string   `json:"summary,omitempty"`
	Ecosystem string   `json:"ecosystem"` // OSV's names: "Go", "PyPI", "npm"
	Package   string   `json:"package"`   // golang.org/x/net, requests; "stdlib" for Go's own
	Version   string   `json:"version"`   // the one in the artifact
	Fixed     string   `json:"fixed,omitempty"`
	Reach     string   `json:"reach"`
}

// How close an artifact comes to a vulnerability. A scanner that can't
// tell says required.
const (
	reachCalled   = "called"   // the vulnerable code is reached
	reachImported = "imported" // the vulnerable package is in, its vulnerable code isn't reached
	reachRequired = "required" // only the module or distribution is
)

func reachRank(r string) int {
	switch r {
	case reachCalled:
		return 3
	case reachImported:
		return 2
	}
	return 1
}

// A scanner checks one kind of artifact.
type scanner interface {
	accepts(path string) bool
	scan(ctx context.Context, path string) (scanResult, error)
}

type scanResult struct {
	scanner, db string
	findings    []Finding
}

var scanners = []scanner{govulncheck{}}

// govulncheck audits Go binaries in binary mode: it reads the modules and
// symbols compiled in, so it sees exactly what was shipped.
type govulncheck struct{}

func (govulncheck) accepts(path string) bool {
	_, err := buildinfo.ReadFile(path)
	return err == nil
}

// runGovulncheck runs govulncheck on a binary; tests replace it. It's built
// with mise's latest Go, like the README's advice for repos: a Go tool
// installed once would lag behind the binaries it reads.
var runGovulncheck = func(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "mise", "exec", "go@latest", "--",
		"go", "run", "golang.org/x/vuln/cmd/govulncheck@latest", "-mode=binary", "-format=json", path)
	cmd.Dir = filepath.Dir(path)
	cmd.Env = append(os.Environ(), "MISE_YES=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (govulncheck) scan(ctx context.Context, path string) (scanResult, error) {
	out, err := runGovulncheck(ctx, path)
	if err != nil {
		return scanResult{}, err
	}
	return parseGovulncheck(bytes.NewReader(out))
}

// parseGovulncheck reads govulncheck's JSON: a stream of messages, one
// "osv" per vulnerability it considered and one "finding" per place it
// found one, at the module, package or function level. A vulnerability's
// Reach is the deepest level any of its findings got to.
func parseGovulncheck(r io.Reader) (scanResult, error) {
	type frame struct {
		Module, Version, Package, Function string
	}
	var msg struct {
		Config *struct {
			ScannerName    string `json:"scanner_name"`
			ScannerVersion string `json:"scanner_version"`
			DB             string `json:"db"`
			DBLastModified string `json:"db_last_modified"`
		} `json:"config"`
		OSV *struct {
			ID      string   `json:"id"`
			Aliases []string `json:"aliases"`
			Summary string   `json:"summary"`
		} `json:"osv"`
		Finding *struct {
			OSV          string  `json:"osv"`
			FixedVersion string  `json:"fixed_version"`
			Trace        []frame `json:"trace"`
		} `json:"finding"`
	}
	var res scanResult
	type about struct {
		aliases []string
		summary string
	}
	abouts := map[string]about{}
	found := map[string]*Finding{}
	dec := json.NewDecoder(r)
	for {
		msg.Config, msg.OSV, msg.Finding = nil, nil, nil
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return res, fmt.Errorf("reading govulncheck's output: %w", err)
		}
		switch {
		case msg.Config != nil:
			res.scanner = strings.TrimSpace(msg.Config.ScannerName + " " + msg.Config.ScannerVersion)
			res.db = msg.Config.DB
			if msg.Config.DBLastModified != "" {
				res.db += " as of " + msg.Config.DBLastModified
			}
		case msg.OSV != nil:
			abouts[msg.OSV.ID] = about{msg.OSV.Aliases, msg.OSV.Summary}
		case msg.Finding != nil && len(msg.Finding.Trace) > 0:
			f := msg.Finding
			top := f.Trace[0] // the vulnerable frame
			reach := reachRequired
			switch {
			case top.Function != "":
				reach = reachCalled
			case top.Package != "":
				reach = reachImported
			}
			if have := found[f.OSV]; have != nil {
				if reachRank(reach) > reachRank(have.Reach) {
					have.Reach = reach
				}
				continue
			}
			found[f.OSV] = &Finding{
				ID: f.OSV, Ecosystem: "Go", Package: top.Module, Version: top.Version,
				Fixed: f.FixedVersion, Reach: reach,
			}
		}
	}
	for id, f := range found {
		f.Aliases, f.Summary = abouts[id].aliases, abouts[id].summary
		res.findings = append(res.findings, *f)
	}
	sortFindings(res.findings)
	return res, nil
}

// sortFindings puts the closest first, then by ID.
func sortFindings(fs []Finding) {
	slices.SortFunc(fs, func(a, b Finding) int {
		return cmp.Or(reachRank(b.Reach)-reachRank(a.Reach), strings.Compare(a.ID, b.ID))
	})
}

// keepPerRepo is how many builds' artifacts are kept for each repo: enough
// to cover what's deployed when it isn't the newest build.
const keepPerRepo = 5

// keepArtifacts copies what a build produced out of its workspace, before
// the next build reuses it, to artifacts/<owner>/<repo>/<sha>/. Only the
// newest keepPerRepo commits of each repo are kept. Pull requests aren't
// deployed, so their builds aren't kept.
func keepArtifacts(cfg Config, b Build, workspace string) error {
	if b.SHA == "" || len(b.Binaries) == 0 || b.Event == "pull_request" {
		return nil
	}
	dst := filepath.Join(cfg.ArtifactDir(), b.Repo, b.SHA)
	for name := range b.Binaries {
		if err := copyFile(filepath.Join(workspace, name), filepath.Join(dst, name)); err != nil {
			return err
		}
	}
	now := time.Now()
	_ = os.Chtimes(dst, now, now) // a rebuild of an old commit makes it new again
	return pruneArtifacts(filepath.Join(cfg.ArtifactDir(), b.Repo), keepPerRepo)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// pruneArtifacts keeps the n most recently built commits in a repo's
// artifact directory.
func pruneArtifacts(repoDir string, n int) error {
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return err
	}
	type dir struct {
		name string
		mod  time.Time
	}
	var dirs []dir
	for _, e := range entries {
		if info, err := e.Info(); err == nil && e.IsDir() {
			dirs = append(dirs, dir{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for _, d := range dirs[min(n, len(dirs)):] {
		if err := os.RemoveAll(filepath.Join(repoDir, d.name)); err != nil {
			return err
		}
	}
	return nil
}

// artifact is one kept file: what a scanner gets, and whose Audit it is.
type artifact struct {
	repo, sha, name, path string
}

// keptArtifacts lists what's kept, for one repo or ("" ) all, at most for
// one commit (sha "" means all).
func keptArtifacts(cfg Config, repo, sha string) ([]artifact, error) {
	root := cfg.ArtifactDir()
	var out []artifact
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return fs.SkipAll
		}
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".tmp") {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// owner/repo/sha/bin/name
		parts := strings.SplitN(filepath.ToSlash(rel), "/", 4)
		if len(parts) != 4 {
			return nil
		}
		a := artifact{repo: parts[0] + "/" + parts[1], sha: parts[2], name: parts[3], path: path}
		if (repo == "" || a.repo == repo) && (sha == "" || a.sha == sha) {
			out = append(out, a)
		}
		return nil
	})
	return out, err
}

// auditing keeps the post-build audits and the nightly one from running
// the same scanner on the same files at once.
var auditing sync.Mutex

// scanTimeout bounds one artifact's scan: govulncheck fetches its database.
const scanTimeout = 5 * time.Minute

// auditArtifacts audits each artifact with the first scanner that accepts
// it, and appends the audits to the audit log. An artifact no scanner
// accepts is skipped: nothing to say about it, rather than a false
// "clean".
func auditArtifacts(ctx context.Context, cfg Config, arts []artifact) []Audit {
	auditing.Lock()
	defer auditing.Unlock()
	var out []Audit
	for _, a := range arts {
		i := slices.IndexFunc(scanners, func(s scanner) bool { return s.accepts(a.path) })
		if i < 0 {
			continue
		}
		au := Audit{Repo: a.repo, SHA: a.sha, Artifact: a.name, Checked: time.Now().UTC()}
		au.SHA256, _ = fileSHA256(a.path)
		sctx, cancel := context.WithTimeout(ctx, scanTimeout)
		res, err := scanners[i].scan(sctx, a.path)
		cancel()
		au.Scanner, au.DB, au.Findings = res.scanner, res.db, res.findings
		if err != nil {
			au.Error = err.Error()
		}
		if err := appendAudit(cfg.AuditPath(), au); err != nil {
			slog.Warn("audit log: writing", "err", err)
		}
		audits.Record(au)
		slog.Info("audited", "repo", au.Repo, "sha", shortSHA(au.SHA), "artifact", au.Artifact, "findings", len(au.Findings), "err", au.Error)
		out = append(out, au)
	}
	return out
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func appendAudit(path string, a Audit) error {
	line, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return appendFile(path, append(line, '\n'))
}

// readAudits reads the audit log, oldest first; damaged lines are skipped.
func readAudits(path string) ([]Audit, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Audit
	for line := range bytes.Lines(data) {
		var a Audit
		if json.Unmarshal(line, &a) == nil {
			out = append(out, a)
		}
	}
	return out, nil
}

// latestAudits is the newest audit of each kept artifact, newest first.
func latestAudits(all []Audit) []Audit {
	seen := map[string]bool{}
	var out []Audit
	for i := len(all) - 1; i >= 0; i-- {
		a := all[i]
		key := a.Repo + " " + a.SHA + " " + a.Artifact
		if !seen[key] {
			seen[key] = true
			out = append(out, a)
		}
	}
	return out
}

// printAudits writes one line per artifact and one per finding.
func printAudits(w io.Writer, audits []Audit) error {
	for _, a := range audits {
		state := "clean"
		switch {
		case a.Error != "":
			state = "not audited: " + a.Error
		case len(a.Findings) > 0:
			state = fmt.Sprintf("%d known vulnerabilit%s", len(a.Findings), map[bool]string{true: "y", false: "ies"}[len(a.Findings) == 1])
		}
		fmt.Fprintf(w, "%s %s %s  %s\n", a.Repo, shortSHA(a.SHA), a.Artifact, state)
		for _, f := range a.Findings {
			fixed := "no fix yet"
			if f.Fixed != "" {
				fixed = "fixed in " + f.Fixed
			}
			fmt.Fprintf(w, "  %-9s %-15s %s %s, %s  %s\n", f.Reach, f.ID, f.Package, f.Version, fixed, f.Summary)
		}
	}
	if len(audits) > 0 {
		fmt.Fprintf(w, "\n%s · %s\n", audits[0].Scanner, audits[0].DB)
	}
	return nil
}
