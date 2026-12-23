package githubapp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const clientSecret = "oauth-client-secret-value"

func newOAuth(t *testing.T, h http.HandlerFunc) *OAuth {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	o, err := NewOAuth(OAuthConfig{ClientID: "Iv1.client-id", ClientSecret: clientSecret, WebURL: srv.URL, APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestAuthorizeURL(t *testing.T) {
	o, err := NewOAuth(OAuthConfig{ClientID: "Iv1.client-id", ClientSecret: clientSecret})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(o.AuthorizeURL("https://statecairn.example.com/app/login/callback", "the-state", "the-challenge"))
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://github.com/login/oauth/authorize" {
		t.Errorf("authorize URL %s", u)
	}
	want := url.Values{
		"client_id": {"Iv1.client-id"}, "redirect_uri": {"https://statecairn.example.com/app/login/callback"},
		"state": {"the-state"}, "code_challenge": {"the-challenge"}, "code_challenge_method": {"S256"},
	}
	if u.Query().Encode() != want.Encode() {
		t.Errorf("query %s, want %s", u.Query().Encode(), want.Encode())
	}
	if strings.Contains(u.String(), clientSecret) {
		t.Error("the client secret is in the authorize URL")
	}
	if _, err := NewOAuth(OAuthConfig{ClientID: "x"}); err == nil {
		t.Error("NewOAuth accepted a missing secret")
	}
}

func TestExchange(t *testing.T) {
	var got url.Values
	var answer string
	status := http.StatusOK
	o := newOAuth(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/login/oauth/access_token" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("parameters in the URL: %s", r.URL.RawQuery)
		}
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("headers %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		got, _ = url.ParseQuery(string(b))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	})
	ctx := context.Background()

	answer = `{"access_token":"ghu_user-token","expires_in":28800,"refresh_token":"ghr_x","token_type":"bearer","scope":""}`
	tok, err := o.Exchange(ctx, "the-code", "the-verifier", "https://statecairn.example.com/app/login/callback")
	if err != nil || tok != "ghu_user-token" {
		t.Fatalf("token %q, %v", tok, err)
	}
	want := url.Values{
		"client_id": {"Iv1.client-id"}, "client_secret": {clientSecret}, "code": {"the-code"},
		"code_verifier": {"the-verifier"}, "redirect_uri": {"https://statecairn.example.com/app/login/callback"},
	}
	if got.Encode() != want.Encode() {
		t.Errorf("form %s, want %s", got.Encode(), want.Encode())
	}

	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"error field":  {200, `{"error":"incorrect_client_credentials","error_description":"x"}`},
		"form encoded": {200, `access_token=ghu_x&token_type=bearer`},
		"no token":     {200, `{"token_type":"bearer"}`},
		"not bearer":   {200, `{"access_token":"ghu_x","token_type":"mac"}`},
		"server error": {500, `{"access_token":"ghu_x","token_type":"bearer"}`},
		"redirect":     {302, ``},
	} {
		status, answer = c.status, c.body
		_, err := o.Exchange(ctx, "c", "v", "https://statecairn.example.com/app/login/callback")
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), clientSecret) || strings.Contains(err.Error(), "ghu_") {
			t.Errorf("%s: error leaks a secret: %v", name, err)
		}
	}
}

func TestUser(t *testing.T) {
	var answer string
	o := newOAuth(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer ghu_user-token" {
			t.Errorf("%s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, answer)
	})
	answer = `{"login":"octocat","id":583231,"node_id":"x"}`
	u, err := o.User(context.Background(), "ghu_user-token")
	if err != nil || u != (User{ID: 583231, Login: "octocat"}) {
		t.Fatalf("user %+v, %v", u, err)
	}
	for _, bad := range []string{`{"login":"octocat"}`, `{"login":"","id":1}`, `{"login":"../x","id":1}`, `not json`} {
		answer = bad
		if _, err := o.User(context.Background(), "ghu_user-token"); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

func TestWebOrigin(t *testing.T) {
	o, err := NewOAuth(OAuthConfig{ClientID: "x", ClientSecret: "y"})
	if err != nil || o.WebOrigin() != "https://github.com" {
		t.Errorf("WebOrigin = %q, %v", o.WebOrigin(), err)
	}
}
