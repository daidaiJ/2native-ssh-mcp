package tools

import (
	"path"
	"strings"
	"sync"

	"2native-ssh-mcp/internal/approval"
)

// similarGrantKey scopes an in-memory "allow similar" grant: one MCP client
// session on one connection at one configuration/connection generation.
type similarGrantKey struct {
	Connection string
	Session    string
	ConfigGen  uint64
	ConnGen    uint64
}

type similarGrant struct {
	Category string
	Scope    string
}

// grantStore keeps session-similar approvals in memory only. A grant is keyed
// by connection + MCP session + generations + category + scope; a disconnect
// or any config reload changes the generations and makes old grants miss.
type grantStore struct {
	mu     sync.Mutex
	grants map[similarGrantKey][]similarGrant
}

var similarGrants = &grantStore{grants: map[similarGrantKey][]similarGrant{}}

const maxGrantsPerKey = 64

// canGrantSimilar reports whether an assessment may ever be approved with a
// session-similar grant: only medium risk with a concrete, non-root,
// wildcard-free scope and an explicit Similar flag.
func canGrantSimilar(a approval.Assessment) bool {
	if a.Risk != approval.RiskMedium || !a.Similar || a.Category == "" {
		return false
	}
	scope := strings.TrimSpace(a.Scope)
	if scope == "" || scope == "/" || scope == "." || scope == ".." || scope == "~" {
		return false
	}
	if strings.Contains(scope, "..") || strings.ContainsAny(scope, "*?[]\x00\n\r\t") {
		return false
	}
	if strings.HasPrefix(scope, "/") {
		clean := path.Clean(scope)
		if clean == "/" || clean == "." {
			return false
		}
	}
	return true
}

// allowed reports whether an earlier similar grant in this store covers the
// current category/scope. Path scopes cover the directory and everything below
// it; non-path scopes match exactly.
func (s *grantStore) allowed(k similarGrantKey, category, scope string) bool {
	if k.Session == "" || !scopeValidForGrant(scope) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.grants[k] {
		if g.Category != category {
			continue
		}
		if g.Scope == scope {
			return true
		}
		if strings.HasPrefix(g.Scope, "/") && strings.HasPrefix(scope, "/") {
			gc, tc := path.Clean(g.Scope), path.Clean(scope)
			if tc == gc || strings.HasPrefix(tc, gc+"/") {
				return true
			}
		}
	}
	return false
}

func scopeValidForGrant(scope string) bool {
	if scope == "" || scope == "/" || scope == "." || scope == ".." || scope == "~" {
		return false
	}
	if strings.Contains(scope, "..") || strings.ContainsAny(scope, "*?[]\x00\n\r\t") {
		return false
	}
	return true
}

// add records a grant and drops entries for the same connection/session whose
// generations are stale (disconnected or reloaded).
func (s *grantStore) add(k similarGrantKey, category, scope string) {
	if k.Session == "" || !scopeValidForGrant(scope) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.grants {
		if key.Connection == k.Connection && key.Session == k.Session && key != k {
			delete(s.grants, key)
		}
	}
	list := s.grants[k]
	duplicate := false
	for _, g := range list {
		if g.Category == category && g.Scope == scope {
			duplicate = true
			break
		}
	}
	if !duplicate {
		if len(list) >= maxGrantsPerKey {
			list = list[len(list)-maxGrantsPerKey+1:]
		}
		s.grants[k] = append(list, similarGrant{Category: category, Scope: scope})
	}
}
