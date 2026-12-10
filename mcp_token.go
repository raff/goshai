package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/oauth2"
)

// tokenPath is where the OAuth token for MCP server name is saved, or "" when
// there is no config directory.
func tokenPath(name string) string {
	dir, err := configDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "mcp-tokens", name+".json")
}

// savedToken is the token plus what is needed to refresh it without
// rediscovering and re-registering.
type savedToken struct {
	ClientID  string           `json:"client_id"`
	TokenURL  string           `json:"token_url"`
	AuthStyle oauth2.AuthStyle `json:"auth_style"`
	Token     *oauth2.Token    `json:"token"`
}

// tokenStore saves an MCP server's OAuth token to a file (mode 0600) every time
// it changes, and loads it on the next run.
type tokenStore struct {
	path string
	// clientID and clientSecret are the configured registered client, if any:
	// the secret is added back to a saved token for that client, so it can be
	// refreshed.
	clientID, clientSecret string
}

// load returns a token source for the saved token, or nil (log in) if there
// is none.
func (s tokenStore) load(client *http.Client) oauth2.TokenSource {
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil
	}
	var saved savedToken
	if json.Unmarshal(data, &saved) != nil || saved.Token == nil {
		return nil
	}
	cfg := &oauth2.Config{ClientID: saved.ClientID, Endpoint: oauth2.Endpoint{TokenURL: saved.TokenURL, AuthStyle: saved.AuthStyle}}
	if s.clientID != "" && s.clientID == saved.ClientID {
		cfg.ClientSecret = s.clientSecret
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	return s.source(ctx, cfg, saved.Token)
}

// source returns a token source for t that refreshes it (when it has a
// refresh token) and saves every new token.
func (s tokenStore) source(ctx context.Context, cfg *oauth2.Config, t *oauth2.Token) oauth2.TokenSource {
	var ts oauth2.TokenSource = oauth2.StaticTokenSource(t)
	if t.RefreshToken != "" {
		ts = cfg.TokenSource(ctx, t)
	}
	st := &savingSource{ts: ts, store: s, clientID: cfg.ClientID, tokenURL: cfg.Endpoint.TokenURL, authStyle: cfg.Endpoint.AuthStyle}
	st.save(t)
	return st
}

type savingSource struct {
	ts                 oauth2.TokenSource
	store              tokenStore
	clientID, tokenURL string
	authStyle          oauth2.AuthStyle

	mu   sync.Mutex
	last string // access token last saved
}

func (s *savingSource) Token() (*oauth2.Token, error) {
	t, err := s.ts.Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			// The refresh was refused (expired or revoked refresh token): forget
			// the token and report invalid_grant, so the transport sends the
			// request without one and the server's 401 starts a new login.
			os.Remove(s.store.path)
			re.ErrorCode = "invalid_grant"
		}
		return nil, err
	}
	s.save(t)
	return t, nil
}

func (s *savingSource) save(t *oauth2.Token) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store.path == "" || t.AccessToken == s.last {
		return
	}
	data, err := json.Marshal(savedToken{ClientID: s.clientID, TokenURL: s.tokenURL, AuthStyle: s.authStyle, Token: t})
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(s.store.path), 0o700) != nil {
		return
	}
	if os.WriteFile(s.store.path, data, 0o600) == nil {
		s.last = t.AccessToken
	}
}
