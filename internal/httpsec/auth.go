package httpsec

import (
	"context"
	"crypto/subtle"
	"net/http"
)

// Scopes a client can be given. ScopeAll is everything the API offers;
// ScopeIntercom is enough to take part in intercom calls (join, invite nodes,
// leave, stop, extend) and to list nodes and calls, and nothing else: no TTS,
// ask, play, plugins or event streams with transcripts and recordings.
const (
	ScopeAll      = "*"
	ScopeIntercom = "intercom"
)

// KnownScope tells whether scope is one a client can be given.
func KnownScope(scope string) bool {
	return scope == ScopeAll || scope == ScopeIntercom
}

// Client is a caller of the API with a token of its own: a phone with the app,
// say. Name identifies it (an intercom call shows it as the participant id).
// Scopes empty means ScopeAll; Nodes empty means every node.
type Client struct {
	Name   string
	Token  string
	Scopes []string
	Nodes  []string
}

// Principal is who a request comes from, and what it may do.
type Principal struct {
	// Name is the client's name; empty for the shared auth token, or when no
	// authentication is configured.
	Name   string
	all    bool
	scopes map[string]bool
	nodes  map[string]bool // nil: every node
}

// full is who a request comes from when it may do everything.
var full = &Principal{all: true}

// Can tells whether the principal has the scope (ScopeAll has every scope).
func (p *Principal) Can(scope string) bool {
	return p != nil && (p.all || p.scopes[scope])
}

// CanUseNode tells whether the principal may use the node.
func (p *Principal) CanUseNode(id string) bool {
	return p != nil && (p.nodes == nil || p.nodes[id])
}

// AllNodes tells whether the principal may use every node.
func (p *Principal) AllNodes() bool {
	return p != nil && p.nodes == nil
}

// Auth authenticates API requests. With neither a shared token nor clients it
// lets everybody do everything. The shared token, when set, may do everything;
// each client may do what its scopes and nodes say.
type Auth struct {
	token   string
	clients []*clientEntry
}

type clientEntry struct {
	token     string
	principal *Principal
}

// NewAuth builds the authenticator for the shared token (may be empty) and the
// clients. The configuration is expected to be valid (unique, non-empty names
// and tokens, known scopes).
func NewAuth(token string, clients []Client) *Auth {
	a := &Auth{token: token}
	for _, c := range clients {
		p := &Principal{Name: c.Name, scopes: map[string]bool{}}
		if len(c.Scopes) == 0 {
			p.all = true
		}
		for _, s := range c.Scopes {
			if s == ScopeAll {
				p.all = true
			}
			p.scopes[s] = true
		}
		if len(c.Nodes) > 0 {
			p.nodes = map[string]bool{}
			for _, n := range c.Nodes {
				if n == ScopeAll {
					p.nodes = nil
					break
				}
				p.nodes[n] = true
			}
		}
		a.clients = append(a.clients, &clientEntry{token: c.Token, principal: p})
	}
	return a
}

// ClientName tells whether name is the name of a client: nobody else may use
// it as their participant id.
func (a *Auth) ClientName(name string) bool {
	if a == nil {
		return false
	}
	for _, c := range a.clients {
		if c.principal.Name == name {
			return true
		}
	}
	return false
}

// Open tells whether no authentication is configured.
func (a *Auth) Open() bool {
	return a == nil || (a.token == "" && len(a.clients) == 0)
}

// Authenticate returns who the request comes from, or nil when it carries no
// valid token. A nil Auth, like one with nothing configured, lets everybody in
// with every scope.
func (a *Auth) Authenticate(r *http.Request) *Principal {
	if a.Open() {
		return full
	}
	got := Token(r)
	if got == "" {
		return nil
	}
	if a.token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) == 1 {
		return full
	}
	var found *Principal
	for _, c := range a.clients {
		// Compare against every client, so the time taken does not tell which
		// one matched.
		if subtle.ConstantTimeCompare([]byte(got), []byte(c.token)) == 1 {
			found = c.principal
		}
	}
	return found
}

type principalKey struct{}

// Require wraps a handler so it only runs for a request whose principal has the
// scope: 401 without a valid token, 403 with one that lacks the scope. The
// handler finds the principal with PrincipalOf.
func (a *Auth) Require(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.Check(w, r, scope)
		if !ok {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

// Check authenticates the request and checks it has the scope. When it does not
// it answers 401 or 403 and reports false.
func (a *Auth) Check(w http.ResponseWriter, r *http.Request, scope string) (*Principal, bool) {
	p := a.Authenticate(r)
	if p == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	if !p.Can(scope) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	return p, true
}

// PrincipalOf returns the principal Require found for the request, or nil
// outside Require.
func PrincipalOf(r *http.Request) *Principal {
	p, _ := r.Context().Value(principalKey{}).(*Principal)
	return p
}
