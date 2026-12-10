package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sipeed/picoclaw/pkg/config"
)

func TestConnectorReady_RequiresHandshakeAndCurrentRegisteredTools(t *testing.T) {
	sdkServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	sdkmcp.AddTool(
		sdkServer,
		&sdkmcp.Tool{Name: "list_messages", Description: "List test messages"},
		func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{}, nil, nil
		},
	)
	server := httptest.NewServer(
		sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return sdkServer }, nil),
	)
	defer server.Close()
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	cfg.Tools.MCP.Enabled = true
	cfg.Tools.MCP.Discovery.Enabled = true
	cfg.Tools.MCP.Discovery.UseBM25 = true
	cfg.Tools.MCP.Servers = map[string]config.MCPServerConfig{"gmail": {Enabled: true, Type: "http", URL: server.URL}}
	if al.ConnectorReady("gmail") {
		t.Fatal("config alone reported ready")
	}
	if err := al.ensureMCPInitialized(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !al.ConnectorReady("gmail") {
		t.Fatal("handshaken connector with discoverable tools was not ready")
	}
	if al.ConnectorReady("gcalendar") {
		t.Fatal("another connector inherited readiness")
	}
	cfg.Tools.MCP.Servers["gmail"] = config.MCPServerConfig{Enabled: false}
	if al.ConnectorReady("gmail") {
		t.Fatal("disabled connector inherited old connection")
	}
}

// A connector whose tools/list the quota turned away at load reports when it
// is retried; one that never connected for another reason, or is not
// configured, has nothing to wait for (MST-683).
func TestConnectorRetryAt_ReportsAToolsListTheQuotaTurnedAway(t *testing.T) {
	sdkServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	sdkmcp.AddTool(
		sdkServer,
		&sdkmcp.Tool{Name: "list_messages", Description: "List test messages"},
		func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{}, nil, nil
		},
	)
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return sdkServer }, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"tools/list"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	if _, turnedAway := al.ConnectorRetryAt("gmail"); turnedAway {
		t.Fatal("an agent loop without MCP reports a connector to wait for")
	}
	cfg.Tools.MCP.Enabled = true
	cfg.Tools.MCP.Servers = map[string]config.MCPServerConfig{"gmail": {Enabled: true, Type: "http", URL: server.URL}}
	before := time.Now()
	_ = al.ensureMCPInitialized(context.Background())
	// The hold (6 to 12 minutes) is drawn before the manager is published, so
	// the first answer after init already carries it.
	at, turnedAway := al.ConnectorRetryAt("gmail")
	if !turnedAway || at.Before(before.Add(5*time.Minute)) {
		t.Fatalf("ConnectorRetryAt(gmail) = (%v, %v), want turned away with the hold ahead", at.Sub(before), turnedAway)
	}
	if al.ConnectorReady("gmail") {
		t.Fatal("a connector without tools reads ready")
	}
	if _, turnedAway := al.ConnectorRetryAt("gcalendar"); turnedAway {
		t.Fatal("a connector that is not configured reports a retry")
	}
}
