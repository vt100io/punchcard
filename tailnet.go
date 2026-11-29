package main

import (
	"cmp"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// The tailnet API is what other tools on your tailnet read: smed in watch
// mode, today; vakt (github.com/vt100io/vakt) since smed's watch mode moved there.
// It is read-only, and it answers only requests that come straight from a
// Tailscale address. The public port is behind Caddy, which connects from
// localhost, so these paths are a 404 from the internet: which of your
// builds have which vulnerabilities is nobody else's business.
//
//	GET /api/builds?n=200  recent builds, newest first, as in history.jsonl
//	GET /api/audits        the newest audit of every artifact audited, newest first
//	GET /api/state         what runs right now and what waits, oldest first
//
// All answer {"version": 1, ...}. Fields are added without a new version;
// a change in what one means gets one.
const apiVersion = 1

// tailnetPrefixes are the addresses Tailscale gives machines: the CGNAT
// range and Tailscale's own IPv6 range.
var tailnetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

func fromTailnet(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap() // a dual-stack listener sees IPv4 as ::ffff:100.x.y.z
	for _, p := range tailnetPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// tailnetOnly answers 404 to anyone else, the same as a path that isn't
// there: from the internet, the API doesn't exist.
func tailnetOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromTailnet(r) {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

const (
	defaultAPIBuilds = 200
	maxAPIBuilds     = 2000
)

func buildsAPI(w http.ResponseWriter, r *http.Request) {
	n := defaultAPIBuilds
	if s := r.URL.Query().Get("n"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 {
			http.Error(w, "n is a positive number", http.StatusBadRequest)
			return
		}
		n = min(v, maxAPIBuilds)
	}
	builds := history.Recent(n, r.URL.Query().Get("repo"))
	if builds == nil {
		builds = []Build{}
	}
	writeJSON(w, struct {
		Version int     `json:"version"`
		Builds  []Build `json:"builds"`
	}{apiVersion, builds})
}

// stateAPI is the live part of the control socket's /state, for viewers on
// the tailnet: the build running now, with when it started, and the queue.
// Finished builds are /api/builds.
func stateAPI(w http.ResponseWriter, r *http.Request) {
	s := snapshot(0)
	if s.Queue == nil {
		s.Queue = []Build{}
	}
	writeJSON(w, struct {
		Version int     `json:"version"`
		Running *Build  `json:"running,omitempty"`
		Queue   []Build `json:"queue"`
	}{apiVersion, s.Running, s.Queue})
}

func auditsAPI(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, struct {
		Version int     `json:"version"`
		Audits  []Audit `json:"audits"`
	}{apiVersion, audits.Latest()})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("api: writing response", "err", err)
	}
}

// AuditLog keeps the newest audit of each artifact in memory, so the API
// answers without reading audits.jsonl, which only grows. Like History,
// it's nil outside the server, where Record does nothing.
type AuditLog struct {
	mu     sync.Mutex
	latest map[string]Audit // repo, sha and artifact -> its newest audit
}

var audits *AuditLog

func openAuditLog(path string) (*AuditLog, error) {
	all, err := readAudits(path)
	if err != nil {
		return nil, err
	}
	l := &AuditLog{latest: map[string]Audit{}}
	for _, a := range all {
		l.latest[auditKey(a)] = a
	}
	return l, nil
}

func auditKey(a Audit) string { return a.Repo + " " + a.SHA + " " + a.Artifact }

func (l *AuditLog) Record(a Audit) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.latest[auditKey(a)] = a
}

// Latest is the newest audit of every artifact, newest first.
func (l *AuditLog) Latest() []Audit {
	out := []Audit{}
	if l == nil {
		return out
	}
	l.mu.Lock()
	for _, a := range l.latest {
		out = append(out, a)
	}
	l.mu.Unlock()
	slices.SortFunc(out, func(a, b Audit) int {
		return cmp.Or(b.Checked.Compare(a.Checked), strings.Compare(auditKey(a), auditKey(b)))
	})
	return out
}
