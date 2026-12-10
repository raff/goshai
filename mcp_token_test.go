package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestTokenStore(t *testing.T) {
	refused := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if refused || r.Form.Get("refresh_token") != "r1" || r.Form.Get("client_id") != "cid" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_request"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"a2","token_type":"bearer","refresh_token":"r1","expires_in":3600}`)
	}))
	defer srv.Close()

	store := tokenStore{path: filepath.Join(t.TempDir(), "tok", "x.json")}
	cfg := &oauth2.Config{ClientID: "cid", Endpoint: oauth2.Endpoint{TokenURL: srv.URL, AuthStyle: oauth2.AuthStyleInParams}}
	expired := &oauth2.Token{AccessToken: "a1", RefreshToken: "r1", Expiry: time.Now().Add(-time.Hour)}
	store.source(t.Context(), cfg, expired) // saves a1

	if fi, err := os.Stat(store.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved file: %v %v", fi, err)
	}

	// A new run loads the expired token, refreshes it and saves the new one.
	tok, err := store.load(http.DefaultClient).Token()
	if err != nil || tok.AccessToken != "a2" {
		t.Fatalf("refresh: %v %v", tok, err)
	}
	if tok, _ := store.load(http.DefaultClient).Token(); tok.AccessToken != "a2" {
		t.Fatalf("not saved: %v", tok)
	}

	// A refused refresh forgets the token and reports invalid_grant.
	os.WriteFile(store.path, []byte(`{"client_id":"cid","token_url":"`+srv.URL+`","auth_style":1,"token":{"access_token":"a1","refresh_token":"r1","expiry":"2000-01-01T00:00:00Z"}}`), 0o600)
	refused = true
	_, err = store.load(http.DefaultClient).Token()
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) || re.ErrorCode != "invalid_grant" {
		t.Fatalf("want invalid_grant, got %v", err)
	}
	if _, err := os.Stat(store.path); !os.IsNotExist(err) {
		t.Fatalf("token not removed: %v", err)
	}
	if store.load(http.DefaultClient) != nil {
		t.Fatal("load after removal should be nil")
	}
}

// TestTokenStoreSecret refreshes a saved token for a registered client, adding
// back the configured secret, which is never written to the file.
func TestTokenStoreSecret(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "shh" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"invalid_client"}`)
			return
		}
		fmt.Fprint(w, `{"access_token":"a2","token_type":"bearer","refresh_token":"r2","expires_in":3600}`)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "x.json")
	cfg := &oauth2.Config{ClientID: "cid", ClientSecret: "shh", Endpoint: oauth2.Endpoint{TokenURL: srv.URL, AuthStyle: oauth2.AuthStyleInParams}}
	expired := &oauth2.Token{AccessToken: "a1", RefreshToken: "r1", Expiry: time.Now().Add(-time.Hour)}
	tokenStore{path: path}.source(t.Context(), cfg, expired)
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "shh") {
		t.Fatalf("secret saved: %s", data)
	}

	store := tokenStore{path: path, clientID: "cid", clientSecret: "shh"}
	if tok, err := store.load(http.DefaultClient).Token(); err != nil || tok.AccessToken != "a2" {
		t.Fatalf("refresh: %v %v", tok, err)
	}
}

func TestOAuthClientConfig(t *testing.T) {
	home := t.TempDir() // keep away from the real config directory
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	if _, err := newOAuthHandler("x", &MCPOAuth{ClientSecret: "s"}, false); err == nil {
		t.Error("client_secret without client_id: want error")
	}
	t.Setenv("TEST_GOSHAI_SECRET", "shh")
	if _, err := newOAuthHandler("x", &MCPOAuth{ClientID: "cid", ClientSecret: "${TEST_GOSHAI_SECRET}"}, false); err != nil {
		t.Errorf("registered client: %v", err)
	}
}
