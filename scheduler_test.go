package main

import (
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net/http"
	"path/filepath"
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

	got := map[string]bool{}
	for _, r := range knownRepos(cfg, gh) {
		got[r.FullName] = true
	}
	if len(got) != 2 || !got["vt100io/molt"] || !got["vt100io/ipl"] {
		t.Errorf("known repos = %v, want molt and ipl", got)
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
