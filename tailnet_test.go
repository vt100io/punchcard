package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFromTailnet(t *testing.T) {
	for addr, want := range map[string]bool{
		"100.101.102.103:51000":          true,  // a tailnet machine
		"[::ffff:100.101.102.103]:51000": true,  // the same, on a dual-stack listener
		"[fd7a:115c:a1e0::1234]:51000":   true,  // Tailscale's IPv6
		"127.0.0.1:41000":                false, // Caddy: the public internet
		"[::1]:41000":                    false, // Caddy over IPv6
		"65.108.86.18:51000":             false, // straight from the internet
		"100.63.255.255:51000":           false, // just below the CGNAT range
		"[2a01:4f9:c012:1234::1]:51000":  false,
		"not an address":                 false,
	} {
		r := httptest.NewRequest("GET", "/api/builds", nil)
		r.RemoteAddr = addr
		if got := fromTailnet(r); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
}

func get(t *testing.T, h http.HandlerFunc, path, from string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = from
	w := httptest.NewRecorder()
	tailnetOnly(h)(w, r)
	return w
}

func TestBuildsAPI(t *testing.T) {
	defer func(old *History) { history = old }(history)
	history = &History{path: filepath.Join(t.TempDir(), "h.jsonl")}
	t0 := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	for i, repo := range []string{"o/a", "o/b", "o/a"} {
		history.Record(Build{ID: "id", Repo: repo, SHA: "sha" + string(rune('1'+i)), Result: resultPassed, Finished: t0.Add(time.Duration(i) * time.Minute),
			Binaries: map[string]string{"bin/a": "abc"}})
	}

	// From the internet, through Caddy: there's nothing here.
	if w := get(t, buildsAPI, "/api/builds", "127.0.0.1:41000"); w.Code != http.StatusNotFound {
		t.Errorf("through Caddy: %d", w.Code)
	}

	w := get(t, buildsAPI, "/api/builds?n=2", "100.101.102.103:51000")
	var got struct {
		Version int
		Builds  []Build
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %v: %s", w.Code, err, w.Body)
	}
	if got.Version != 1 || len(got.Builds) != 2 || got.Builds[0].SHA != "sha3" || got.Builds[0].Binaries["bin/a"] != "abc" {
		t.Errorf("%+v", got)
	}
	if err := json.Unmarshal(get(t, buildsAPI, "/api/builds?repo=o/b", "100.101.102.103:1").Body.Bytes(), &got); err != nil || len(got.Builds) != 1 {
		t.Errorf("one repo: %+v %v", got, err)
	}
	if w := get(t, buildsAPI, "/api/builds?n=x", "100.101.102.103:1"); w.Code != http.StatusBadRequest {
		t.Errorf("bad n: %d", w.Code)
	}
}

func TestAuditsAPI(t *testing.T) {
	defer func(old *AuditLog) { audits = old }(audits)
	path := filepath.Join(t.TempDir(), "audits.jsonl")
	t0 := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	// Yesterday's audit of a, then today's of a and b: the API has the
	// newest of each artifact, also after a restart.
	appendAudit(path, Audit{Repo: "o/a", SHA: "s1", Artifact: "bin/a", Checked: t0.Add(-24 * time.Hour)})
	var err error
	if audits, err = openAuditLog(path); err != nil {
		t.Fatal(err)
	}
	audits.Record(Audit{Repo: "o/b", SHA: "s9", Artifact: "bin/b", Checked: t0.Add(-time.Hour)})
	audits.Record(Audit{Repo: "o/a", SHA: "s1", Artifact: "bin/a", Checked: t0,
		Findings: []Finding{{ID: "GO-2026-4441", Ecosystem: "Go", Package: "golang.org/x/net", Version: "v0.17.0", Fixed: "v0.45.0", Reach: reachCalled}}})

	var got struct {
		Version int
		Audits  []Audit
	}
	w := get(t, auditsAPI, "/api/audits", "[fd7a:115c:a1e0::1]:1")
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Audits) != 2 || got.Audits[0].Repo != "o/a" || len(got.Audits[0].Findings) != 1 || got.Audits[1].Repo != "o/b" {
		t.Errorf("%+v", got)
	}
	if get(t, auditsAPI, "/api/audits", "[::1]:41000").Code != http.StatusNotFound {
		t.Error("audits served through Caddy")
	}

	// Before any audit, an empty list, not null.
	audits = &AuditLog{latest: map[string]Audit{}}
	if body := get(t, auditsAPI, "/api/audits", "100.64.0.1:1").Body.String(); body != "{\"version\":1,\"audits\":[]}\n" {
		t.Errorf("empty: %q", body)
	}
}

func TestStateAPI(t *testing.T) {
	defer func(old *History) { history = old }(history)
	history = &History{path: filepath.Join(t.TempDir(), "h.jsonl")}
	t0 := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

	defer func(old *RepoSet) { buildRepos = old }(buildRepos)
	buildRepos = &RepoSet{}

	// Idle: nothing runs, an empty queue (not null), and before GitHub has
	// answered, no repos rather than none.
	w := get(t, stateAPI, "/api/state", "100.101.102.103:1")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"queue":[]`) || strings.Contains(w.Body.String(), "running") || strings.Contains(w.Body.String(), "repos") {
		t.Errorf("idle: %d %s", w.Code, w.Body)
	}
	buildRepos.Set([]AppRepo{{FullName: "o/b"}, {FullName: "o/a"}})

	setCurrent(&Build{ID: "b1", Repo: "o/a", SHA: "sha1", Started: t0})
	defer setCurrent(nil)
	queue.Lock()
	queue.jobs = []Job{{RepoName: "o/b", CommitSHA: "sha2", EventSource: "push", Queued: t0.Add(time.Second)}}
	queue.Unlock()
	defer func() { queue.Lock(); queue.jobs = nil; queue.Unlock() }()

	var got struct {
		Version int
		Running *Build
		Queue   []Build
		Repos   []string
	}
	w = get(t, stateAPI, "/api/state", "100.101.102.103:1")
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.Running == nil || got.Running.Repo != "o/a" || !got.Running.Started.Equal(t0) ||
		len(got.Queue) != 1 || got.Queue[0].Repo != "o/b" || got.Queue[0].SHA != "sha2" ||
		strings.Join(got.Repos, " ") != "o/a o/b" {
		t.Errorf("%+v", got)
	}
	if get(t, stateAPI, "/api/state", "127.0.0.1:41000").Code != http.StatusNotFound {
		t.Error("through Caddy: the live state is nobody else's business either")
	}
}
