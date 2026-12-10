package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

// MCPOAuth configures the OAuth login (authorization code + PKCE, with dynamic
// client registration) for an MCP server.
type MCPOAuth struct {
	// RedirectURI is where the authorization server sends the browser back. A
	// loopback URI (http://localhost:PORT/path) is received by a local listener;
	// any other URI (one whitelisted by the server, say) has to be pasted back.
	RedirectURI string `yaml:"redirect_uri"`
	// ClientName is sent at registration (default "goshai"). Some servers only
	// register client names they know.
	ClientName string `yaml:"client_name"`
	// ClientID and ClientSecret identify an app registered with the
	// authorization server beforehand, for servers that do not support
	// dynamic registration (GitHub, say). Both expand $VAR, so the secret can
	// stay out of the file; it is never saved with the token.
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
}

const defaultRedirectURI = "http://localhost:3142/callback"

// newOAuthHandler returns the handler the transport runs when the server answers
// 401: it discovers the authorization server, registers goshai (unless cfg names
// a registered client), opens the login page and exchanges the code for a token.
// The token is saved per server (see tokenStore), so later runs reuse it and
// refresh it without logging in again.
func newOAuthHandler(name string, cfg *MCPOAuth, verbose bool) (auth.OAuthHandler, error) {
	redirect := cfg.RedirectURI
	if redirect == "" {
		redirect = defaultRedirectURI
	}
	clientName := cfg.ClientName
	if clientName == "" {
		clientName = "goshai"
	}

	client := &http.Client{}
	if verbose {
		client.Transport = &debugTransport{rt: http.DefaultTransport}
	}
	clientID := expandEnv("client_id", cfg.ClientID)
	clientSecret := expandEnv("client_secret", cfg.ClientSecret)
	if clientSecret != "" && clientID == "" {
		return nil, errors.New("oauth: client_secret needs client_id")
	}
	var preregistered *oauthex.ClientCredentials
	if clientID != "" {
		preregistered = &oauthex.ClientCredentials{ClientID: clientID}
		if clientSecret != "" {
			preregistered.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: clientSecret}
		}
	}

	store := tokenStore{path: tokenPath(name), clientID: clientID, clientSecret: clientSecret}

	return auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		PreregisteredClient: preregistered,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName:              clientName,
				RedirectURIs:            []string{redirect},
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				TokenEndpointAuthMethod: "none", // public client, PKCE
			},
		},
		RedirectURL:              redirect,
		AuthorizationCodeFetcher: authorizationCodeFetcher(redirect),
		Client:                   client,
		InitialTokenSource:       store.load(client),
		NewTokenSource: func(ctx context.Context, c *oauth2.Config, t *oauth2.Token) (oauth2.TokenSource, error) {
			return store.source(ctx, c, t), nil
		},
	})
}

// expandEnv expands $VAR in an oauth setting, reporting unset variables.
func expandEnv(field, v string) string {
	return os.Expand(v, func(name string) string {
		value, ok := os.LookupEnv(name)
		if !ok {
			fmt.Fprintf(os.Stderr, "warning: mcp oauth %s: environment variable %q is not set\n", field, name)
		}
		return value
	})
}

// authorizationCodeFetcher opens the login page and returns the code the
// authorization server sends back to redirect.
func authorizationCodeFetcher(redirect string) auth.AuthorizationCodeFetcher {
	return func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		u, err := url.Parse(redirect)
		if err != nil {
			return nil, fmt.Errorf("redirect_uri: %w", err)
		}

		if isLoopback(u) {
			ln, err := net.Listen("tcp", u.Host)
			if err != nil {
				return nil, fmt.Errorf("redirect_uri: %w", err)
			}
			fmt.Fprintf(os.Stderr, "mcp: log in at %s\n", args.URL)
			openBrowser(args.URL)
			return receiveCode(ctx, ln, u.Path)
		}

		fmt.Fprintf(os.Stderr, "mcp: log in at %s\n", args.URL)
		openBrowser(args.URL)
		return pastedCode()
	}
}

func isLoopback(u *url.URL) bool {
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// receiveCode serves the redirect on ln until the browser arrives at path.
func receiveCode(ctx context.Context, ln net.Listener, path string) (*auth.AuthorizationResult, error) {
	if path == "" {
		path = "/"
	}

	results := make(chan url.Values, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		select {
		case results <- r.URL.Query():
		default: // already have one
		}
		fmt.Fprintln(w, "goshai: login complete, you can close this window.")
	})}
	go srv.Serve(ln)
	defer srv.Close()

	select {
	case q := <-results:
		return resultFrom(q)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pastedCode asks for the URL the browser was redirected to, for a redirect URI
// goshai cannot listen on.
func pastedCode() (*auth.AuthorizationResult, error) {
	in, err := os.Open("/dev/tty") // stdin may be the prompt
	if err != nil {
		in = os.Stdin
	} else {
		defer in.Close()
	}

	fmt.Fprint(os.Stderr, "mcp: after logging in, paste the URL your browser was redirected to: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return nil, fmt.Errorf("reading redirect URL: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(line))
	if err != nil {
		return nil, fmt.Errorf("redirect URL: %w", err)
	}
	return resultFrom(u.Query())
}

// resultFrom reads the authorization response from the redirect's query.
func resultFrom(q url.Values) (*auth.AuthorizationResult, error) {
	if e := q.Get("error"); e != "" {
		return nil, fmt.Errorf("authorization failed: %s %s", e, q.Get("error_description"))
	}
	if q.Get("code") == "" {
		return nil, errors.New("authorization failed: no code in the redirect")
	}
	return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
}

// openBrowser tries to open url; the URL is also printed, so failure is fine.
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	default:
		return
	}
	cmd.Start()
}
