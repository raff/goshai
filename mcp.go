package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

// MCPServer is one server entry in mcp.yaml: a remote one (url) or a local
// one started as a subprocess that speaks MCP on stdin/stdout (command).
type MCPServer struct {
	URL     string            `yaml:"url"`
	Command string            `yaml:"command"`
	Args    []string          `yaml:"args"`
	Env     map[string]string `yaml:"env"` // added to goshai's environment, for command
	Headers map[string]string `yaml:"headers"`
	OAuth   *MCPOAuth         `yaml:"oauth"` // log in with OAuth instead of a static Authorization header
	Meta    map[string]any    `yaml:"meta"`  // sent as params._meta on every tools/call
}

// LoadMCPServers reads mcp.yaml (name → server). A missing file is not an error.
func LoadMCPServers() (map[string]MCPServer, error) {
	dir, err := configDir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "mcp.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var servers map[string]MCPServer
	if err := yaml.Unmarshal(data, &servers); err != nil {
		return nil, fmt.Errorf("mcp.yaml: %w", err)
	}
	return servers, nil
}

// headerTransport adds the configured headers to every request. The SDK only
// follows same-origin redirects, so they are not sent to another host.
type headerTransport struct {
	headers map[string]string // already expanded
	rt      http.RoundTripper
}

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	return h.rt.RoundTrip(req)
}

// mcpHTTPClient sends the server's headers and, when verbose, logs the traffic.
// An unset variable expands to nothing, so it is reported: the server would
// otherwise just reject the request.
func mcpHTTPClient(server MCPServer, verbose bool) *http.Client {
	h := headerTransport{headers: map[string]string{}, rt: http.DefaultTransport}
	if verbose {
		h.rt = &debugTransport{rt: h.rt} // inside, so the log includes the headers
	}
	for k, v := range server.Headers {
		h.headers[k] = os.Expand(v, func(name string) string {
			value, ok := os.LookupEnv(name)
			if !ok {
				fmt.Fprintf(os.Stderr, "warning: mcp header %s: environment variable %q is not set\n", k, name)
			}
			return value
		})
	}
	return &http.Client{Transport: h}
}

// invalidToolChars matches characters not allowed in an OpenAI function name.
var invalidToolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// mcpToolName builds the "server__tool" name offered to the model.
func mcpToolName(server, tool string) string {
	name := invalidToolChars.ReplaceAllString(server+"__"+tool, "_")
	return name[:min(len(name), 64)]
}

// ConnectMCPTools connects to each named server and returns its tools. Sessions
// stay open for the life of the process.
func ConnectMCPTools(ctx context.Context, names []string, verbose bool) ([]Tool, error) {
	servers, err := LoadMCPServers()
	if err != nil {
		return nil, err
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "goshai", Version: "0.1.0"}, nil)
	var tools []Tool
	seen := map[string]bool{}

	for _, name := range names {
		server, ok := servers[name]
		if !ok {
			return nil, fmt.Errorf("server %q not found in mcp.yaml", name)
		}
		transport, err := mcpTransport(name, server, verbose)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", name, err)
		}
		session, err := client.Connect(ctx, transport, nil)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", name, err)
		}
		var meta mcp.Meta
		if len(server.Meta) > 0 {
			meta = mcp.Meta{}
			for k, v := range server.Meta {
				if s, ok := v.(string); ok {
					v = os.ExpandEnv(s)
				}
				meta[k] = v
			}
		}

		for t, err := range session.Tools(ctx, nil) {
			if err != nil {
				return nil, fmt.Errorf("server %q: list tools: %w", name, err)
			}
			fullName := mcpToolName(name, t.Name)
			if seen[fullName] {
				return nil, fmt.Errorf("server %q: duplicate tool name %q", name, fullName)
			}
			seen[fullName] = true

			schema, err := json.Marshal(t.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("server %q: tool %q schema: %w", name, t.Name, err)
			}
			tools = append(tools, Tool{
				Def: ToolDef{
					Type:     "function",
					Function: ToolFunctionDef{Name: fullName, Description: t.Description, Parameters: schema},
				},
				Run: mcpRunner(session, fullName, t.Name, meta),
			})
		}
	}
	return tools, nil
}

// mcpTransport picks the transport for a server entry: a subprocess for
// command, Streamable HTTP for url.
func mcpTransport(name string, server MCPServer, verbose bool) (mcp.Transport, error) {
	switch {
	case server.Command != "" && server.URL != "":
		return nil, errors.New("set either url or command, not both")
	case server.Command != "":
		if len(server.Headers) > 0 || server.OAuth != nil {
			return nil, errors.New("headers and oauth apply only to url servers")
		}
		return &mcp.CommandTransport{Command: mcpCommand(name, server, verbose)}, nil
	case server.URL == "":
		return nil, errors.New("url or command is required")
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             os.ExpandEnv(server.URL),
		HTTPClient:           mcpHTTPClient(server, verbose),
		DisableStandaloneSSE: true, // we never need server-initiated messages
	}
	if server.OAuth != nil {
		var err error
		if transport.OAuthHandler, err = newOAuthHandler(name, server.OAuth, verbose); err != nil {
			return nil, err
		}
	}
	return transport, nil
}

// mcpCommand builds the subprocess for a local server. command, args and env
// values expand environment variables (no shell, so no ~ or globs). The
// server's stderr is shown only with -v. The process ends when goshai exits
// and its stdin closes.
func mcpCommand(name string, server MCPServer, verbose bool) *exec.Cmd {
	args := make([]string, len(server.Args))
	for i, a := range server.Args {
		args[i] = os.ExpandEnv(a)
	}
	cmd := exec.Command(os.ExpandEnv(server.Command), args...)
	if len(server.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range server.Env {
			cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
		}
	}
	if verbose {
		cmd.Stderr = &prefixWriter{prefix: "mcp " + name + ": "}
	}
	return cmd
}

// prefixWriter copies a subprocess's output to stderr, prefixing each write.
type prefixWriter struct{ prefix string }

func (w *prefixWriter) Write(p []byte) (int, error) {
	fmt.Fprintf(os.Stderr, "%s%s", w.prefix, p)
	return len(p), nil
}

func mcpRunner(session *mcp.ClientSession, fullName, toolName string, meta mcp.Meta) func(context.Context, string) string {
	return func(ctx context.Context, arguments string) string {
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		if !json.Valid([]byte(arguments)) {
			return "error: invalid arguments: not valid JSON"
		}
		fmt.Fprintf(os.Stderr, "mcp: %s %s\n", fullName, arguments)
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: toolName, Arguments: json.RawMessage(arguments)})
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp: %s request failed: %v\n", fullName, err)
			return fmt.Sprintf("error: %v", err)
		}
		out := formatMCPResult(res)
		if res.IsError {
			fmt.Fprintf(os.Stderr, "mcp: %s tool %s\n", fullName, out)
		} else if path := saveStructured(res.StructuredContent); path != "" {
			out += "\n[structuredContent saved to " + path + "]"
		}
		return out
	}
}

// formatMCPResult flattens a tool result into the text of a "tool" message.
func formatMCPResult(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		} else {
			// ponytail: images, audio and resources are dropped; forward them if a server needs it.
			parts = append(parts, "[non-text content omitted]")
		}
	}
	// Some servers put a generic text ("Request completed successfully") in
	// content and the real result in structuredContent, so send both, unless the
	// text already mirrors it (as the spec suggests).
	if res.StructuredContent != nil {
		if data, err := json.Marshal(res.StructuredContent); err == nil {
			if text := strings.Join(parts, "\n"); !jsonEqual(text, data) {
				parts = append(parts, string(data))
			}
		}
	}
	out := strings.Join(parts, "\n")
	if res.IsError {
		return "error: " + out
	}
	return out
}

// saveStructured writes a tool's structured result to a temporary file (mode
// 0600) and returns its path, or "" if there is none. Commands run by the model
// can read the file instead of the model copying the JSON by hand, which it
// gets wrong for large values.
// ponytail: files are left in the OS temp dir; clean them up if they pile up.
func saveStructured(v any) string {
	if v == nil {
		return ""
	}
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	f, err := os.CreateTemp("", "goshai-mcp-*.json")
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		os.Remove(f.Name())
		return ""
	}
	return f.Name()
}

// jsonEqual reports whether text is JSON equal to data.
func jsonEqual(text string, data []byte) bool {
	var a, b any
	return json.Unmarshal([]byte(text), &a) == nil && json.Unmarshal(data, &b) == nil && reflect.DeepEqual(a, b)
}
