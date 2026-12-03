package httpsec

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func request(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestAuthIsOpenWithNothingConfigured(t *testing.T) {
	for _, a := range []*Auth{nil, NewAuth("", nil)} {
		p := a.Authenticate(request(""))
		if !a.Open() || !p.Can(ScopeAll) || !p.Can(ScopeIntercom) || !p.AllNodes() || p.Name != "" {
			t.Fatalf("open auth gave %+v", p)
		}
	}
}

func TestAuthTokensAndClients(t *testing.T) {
	a := NewAuth("shared-token", []Client{
		{Name: "maria", Token: "maria-token-0123456789", Scopes: []string{ScopeIntercom}, Nodes: []string{"door"}},
		{Name: "admin", Token: "admin-token-0123456789"},
		{Name: "anywhere", Token: "anywhere-token-012345", Scopes: []string{ScopeIntercom}, Nodes: []string{"*"}},
	})
	if a.Open() {
		t.Fatal("auth with a token is open")
	}
	for _, tok := range []string{"", "wrong"} {
		if p := a.Authenticate(request(tok)); p != nil {
			t.Fatalf("token %q authenticated as %+v", tok, p)
		}
	}
	if p := a.Authenticate(request("shared-token")); !p.Can(ScopeAll) || !p.AllNodes() {
		t.Fatalf("shared token = %+v", p)
	}
	maria := a.Authenticate(request("maria-token-0123456789"))
	if maria.Name != "maria" || maria.Can(ScopeAll) || !maria.Can(ScopeIntercom) || !maria.CanUseNode("door") || maria.CanUseNode("hall") || maria.AllNodes() {
		t.Fatalf("maria = %+v", maria)
	}
	if admin := a.Authenticate(request("admin-token-0123456789")); admin.Name != "admin" || !admin.Can(ScopeAll) || !admin.Can(ScopeIntercom) || !admin.AllNodes() {
		t.Fatalf("admin = %+v", admin)
	}
	if p := a.Authenticate(request("anywhere-token-012345")); !p.AllNodes() || !p.CanUseNode("hall") {
		t.Fatalf("anywhere = %+v", p)
	}
}

func TestRequireAnswers401And403(t *testing.T) {
	a := NewAuth("", []Client{{Name: "maria", Token: "maria-token-0123456789", Scopes: []string{ScopeIntercom}}})
	var seen *Principal
	h := a.Require(ScopeAll, func(w http.ResponseWriter, r *http.Request) { seen = PrincipalOf(r) })
	for _, tc := range []struct {
		token string
		code  int
	}{
		{"", http.StatusUnauthorized},
		{"maria-token-0123456789", http.StatusForbidden},
	} {
		w := httptest.NewRecorder()
		h(w, request(tc.token))
		if w.Code != tc.code || seen != nil {
			t.Fatalf("token %q: code %d, want %d", tc.token, w.Code, tc.code)
		}
	}
	h = a.Require(ScopeIntercom, func(w http.ResponseWriter, r *http.Request) { seen = PrincipalOf(r) })
	h(httptest.NewRecorder(), request("maria-token-0123456789"))
	if seen == nil || seen.Name != "maria" {
		t.Fatalf("the handler got %+v", seen)
	}
	if PrincipalOf(request("")) != nil {
		t.Fatal("a principal outside Require")
	}
}
