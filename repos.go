package main

import (
	"slices"
	"sync"
)

// RepoSet is the repos Punchcard builds: what the App lists (or the
// workspaces, without an App), refreshed at startup and every night, plus
// any repo a webhook has scheduled since. Viewers read it from /api/state to
// tell a repo that is gone from one that is still built: a deleted repo's
// last failure is history, not something to fix.
type RepoSet struct {
	mu    sync.Mutex
	known bool
	names map[string]bool
}

var buildRepos = &RepoSet{}

// Set replaces the set with repos.
func (s *RepoSet) Set(repos []AppRepo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known = true
	s.names = map[string]bool{}
	for _, r := range repos {
		s.names[r.FullName] = true
	}
}

// Add adds one repo, if the set is known; until then there is nothing to
// add to.
func (s *RepoSet) Add(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known {
		s.names[name] = true
	}
}

// List is the repos, sorted, or nil before the set is known.
func (s *RepoSet) List() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known {
		return nil
	}
	out := make([]string, 0, len(s.names))
	for n := range s.names {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
