package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain lets the test binary act as a local (stdio) MCP server for
// TestConnectMCPCommand.
func TestMain(m *testing.M) {
	if os.Getenv("GOSHAI_TEST_STDIO_SERVER") == "1" {
		server := mcp.NewServer(&mcp.Implementation{Name: "stdio", Version: "1"}, nil)
		type in struct {
			Text string `json:"text"`
		}
		mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, args in) (*mcp.CallToolResult, any, error) {
			text := fmt.Sprintf("echo: %s %s %s", args.Text, os.Args[1], os.Getenv("GOSHAI_TEST_GREETING"))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestConnectMCPCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	setTempConfigHome(t)
	t.Setenv("MCP_TEST_EXE", exe)
	t.Setenv("MCP_TEST_ARG", "arg1")
	t.Setenv("MCP_TEST_NAME", "world")
	dir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	yml := `stdio:
  command: ${MCP_TEST_EXE}
  args: ["${MCP_TEST_ARG}"]
  env:
    GOSHAI_TEST_STDIO_SERVER: "1"
    GOSHAI_TEST_GREETING: hello ${MCP_TEST_NAME}
both:
  url: http://localhost:1/mcp
  command: x
cmdheaders:
  command: x
  headers:
    A: b
`
	if err := os.WriteFile(filepath.Join(dir, "mcp.yaml"), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tools, err := ConnectMCPTools(ctx, []string{"stdio"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Def.Function.Name != "stdio__echo" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	if got := runTool(ctx, tools, "stdio__echo", `{"text":"hi"}`); got != "echo: hi arg1 hello world" {
		t.Errorf("call = %q", got)
	}
	for _, name := range []string{"both", "cmdheaders"} {
		if _, err := ConnectMCPTools(ctx, []string{name}, false); err == nil {
			t.Errorf("%s: expected config error", name)
		}
	}
}

func TestConnectMCPTools(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	type in struct {
		Text string `json:"text"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "echo.text"}, func(_ context.Context, req *mcp.CallToolRequest, args in) (*mcp.CallToolResult, any, error) {
		text := fmt.Sprintf("echo: %s %v", args.Text, req.Params.Meta["openai/subject"])
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	setTempConfigHome(t)
	t.Setenv("MCP_TEST_TOKEN", "secret")
	t.Setenv("MCP_TEST_SUBJECT", "s-123")
	dir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	yml := "local:\n  url: " + ts.URL + "\n  headers:\n    Authorization: Bearer ${MCP_TEST_TOKEN}\n  meta:\n    openai/subject: ${MCP_TEST_SUBJECT}\n"
	if err := os.WriteFile(filepath.Join(dir, "mcp.yaml"), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tools, err := ConnectMCPTools(ctx, []string{"local"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Def.Function.Name != "local__echo_text" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	if got := runTool(ctx, tools, "local__echo_text", `{"text":"hi"}`); got != "echo: hi s-123" {
		t.Errorf("call = %q", got)
	}
	for name, args := range map[string]string{"local__echo_text": `{bad`, "nope": `{}`} {
		if got := runTool(ctx, tools, name, args); !strings.HasPrefix(got, "error:") {
			t.Errorf("%s %s = %q, want error", name, args, got)
		}
	}
	if _, err := ConnectMCPTools(ctx, []string{"missing"}, false); err == nil {
		t.Error("expected error for unknown server")
	}
}

func TestReceiveCode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	done := make(chan error, 1)
	go func() {
		if _, err := http.Get(base + "/other?code=nope"); err != nil {
			done <- err
			return
		}
		_, err := http.Get(base + "/callback?code=abc&state=xyz")
		done <- err
	}()

	res, err := receiveCode(context.Background(), ln, "/callback")
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != "abc" || res.State != "xyz" {
		t.Errorf("got %+v", res)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if _, err := resultFrom(url.Values{"error": {"access_denied"}}); err == nil {
		t.Error("expected an error for error=access_denied")
	}
}

func TestSaveStructured(t *testing.T) {
	if saveStructured(nil) != "" {
		t.Fatal("nil should not be saved")
	}
	path := saveStructured(map[string]any{"result": map[string]any{"repo:size": 3}})
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"result":{"repo:size":3}}` {
		t.Fatalf("got %q, %v", data, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}
