package main

import (
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Without an App, the repos Punchcard knows are its workspaces.
func TestKnownReposWithoutApp(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	for _, repo := range []string{"vt100io/smed", "vt100io/molt"} {
		writeFile(t, filepath.Join(cfg.WorkspaceDir(), repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	}
	writeFile(t, filepath.Join(cfg.WorkspaceDir(), "vt100io", "not-a-repo", "README"), "")

	got := map[string]bool{}
	for _, r := range knownRepos(cfg, nil) {
		got[r.FullName] = true
	}
	if len(got) != 2 || !got["vt100io/smed"] || !got["vt100io/molt"] {
		t.Errorf("known repos = %v", got)
	}
}

// With an App, the repos Punchcard knows are the ones the App lists: a
// workspace left behind by a deleted or archived repo isn't built again.
func TestKnownReposWithApp(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	for _, repo := range []string{"vt100io/molt", "vt100io/smed", "vt100io/old"} {
		writeFile(t, filepath.Join(cfg.WorkspaceDir(), repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	gh := &GitHubClient{
		appID:      "1",
		privateKey: key,
		httpClient: &http.Client{Transport: fakeGitHub(map[string]string{
			"/app/installations": `[{"id": 7}]`,
			"/installation/repositories": `{"repositories": [
				{"full_name": "vt100io/molt", "default_branch": "main"},
				{"full_name": "vt100io/ipl", "default_branch": "main"},
				{"full_name": "vt100io/old", "default_branch": "main", "archived": true}
			]}`,
		})},
		installations: map[string]int64{},
		tokens:        map[int64]cachedToken{7: {token: "t", exp: time.Now().Add(time.Hour)}},
	}

	defer func(old *RepoSet) { buildRepos = old }(buildRepos)
	buildRepos = &RepoSet{}

	got := map[string]bool{}
	for _, r := range knownRepos(cfg, gh) {
		got[r.FullName] = true
	}
	if len(got) != 2 || !got["vt100io/molt"] || !got["vt100io/ipl"] {
		t.Errorf("known repos = %v, want molt and ipl", got)
	}
	// What /api/state says Punchcard builds.
	if l := buildRepos.List(); !slices.Equal(l, []string{"vt100io/ipl", "vt100io/molt"}) {
		t.Errorf("build repos = %v", l)
	}

	// When GitHub doesn't answer, the nightly falls back to the workspaces,
	// but the list keeps GitHub's last answer: the workspaces hold smed too.
	gh.httpClient = &http.Client{Transport: fakeGitHub(nil)}
	if n := len(knownRepos(cfg, gh)); n != 3 {
		t.Errorf("without GitHub, %d repos, want the 3 workspaces", n)
	}
	if l := buildRepos.List(); !slices.Equal(l, []string{"vt100io/ipl", "vt100io/molt"}) {
		t.Errorf("build repos after GitHub failed = %v", l)
	}
}

// A repo a webhook builds is one Punchcard builds, once the list is known.
func TestRepoSetAdd(t *testing.T) {
	s := &RepoSet{}
	s.Add("o/early")
	if s.List() != nil {
		t.Errorf("before it's known: %v, want nil", s.List())
	}
	s.Set([]AppRepo{{FullName: "o/b"}})
	s.Add("o/a")
	if l := s.List(); !slices.Equal(l, []string{"o/a", "o/b"}) {
		t.Errorf("%v", l)
	}
}

// fakeGitHub answers GitHub API requests by path, ignoring the query.
func fakeGitHub(bodies map[string]string) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, ok := bodies[req.URL.Path]
		status := http.StatusOK
		if !ok {
			status, body = http.StatusNotFound, `{"message": "Not Found"}`
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
