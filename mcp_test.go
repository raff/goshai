package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectMCPTools(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	type in struct {
		Text string `json:"text"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "echo.text"}, func(_ context.Context, _ *mcp.CallToolRequest, args in) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo: " + args.Text}}}, nil, nil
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
	dir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	yml := "local:\n  url: " + ts.URL + "\n  headers:\n    Authorization: Bearer ${MCP_TEST_TOKEN}\n"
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
	if got := runTool(ctx, tools, "local__echo_text", `{"text":"hi"}`); got != "echo: hi" {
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
