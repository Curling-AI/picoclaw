package integrationtools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	picomcp "github.com/sipeed/picoclaw/pkg/mcp"
	"github.com/sipeed/picoclaw/pkg/media"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// MockMCPManager is a mock implementation of MCPManager interface for testing
type MockMCPManager struct {
	callToolFunc func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error)
}

func (m *MockMCPManager) CallTool(
	ctx context.Context,
	serverName, toolName string,
	arguments map[string]any,
) (*mcp.CallToolResult, error) {
	if m.callToolFunc != nil {
		return m.callToolFunc(ctx, serverName, toolName, arguments)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "mock result"},
		},
		IsError: false,
	}, nil
}

// TestNewMCPTool verifies MCP tool creation
func TestNewMCPTool(t *testing.T) {
	manager := &MockMCPManager{}
	tool := &mcp.Tool{
		Name:        "test_tool",
		Description: "A test tool",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{
					"type":        "string",
					"description": "Test input",
				},
			},
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", tool)

	if mcpTool == nil {
		t.Fatal("NewMCPTool should not return nil")
	}
	// Verify tool properties we can access
	if mcpTool.Name() != "mcp_test_server_test_tool" {
		t.Errorf("Expected tool name with prefix, got '%s'", mcpTool.Name())
	}
}

// TestMCPTool_Name verifies tool name with server prefix
func TestMCPTool_Name(t *testing.T) {
	tests := []struct {
		name       string
		serverName string
		toolName   string
		expected   string
	}{
		{
			name:       "simple name",
			serverName: "github",
			toolName:   "create_issue",
			expected:   "mcp_github_create_issue",
		},
		{
			name:       "filesystem server",
			serverName: "filesystem",
			toolName:   "read_file",
			expected:   "mcp_filesystem_read_file",
		},
		{
			name:       "remote server",
			serverName: "remote-api",
			toolName:   "fetch_data",
			expected:   "mcp_remote-api_fetch_data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{Name: tt.toolName}
			mcpTool := NewMCPTool(manager, tt.serverName, tool)

			result := mcpTool.Name()
			if result != tt.expected {
				t.Errorf("Expected name '%s', got '%s'", tt.expected, result)
			}
		})
	}
}

func TestMCPTool_PromptMetadata(t *testing.T) {
	manager := &MockMCPManager{}
	tool := NewMCPTool(manager, "GitHub Server", &mcp.Tool{Name: "create_issue"})

	metadata := tool.PromptMetadata()
	if metadata.Layer != toolshared.ToolPromptLayerCapability {
		t.Fatalf("metadata.Layer = %q, want %q", metadata.Layer, toolshared.ToolPromptLayerCapability)
	}
	if metadata.Slot != toolshared.ToolPromptSlotMCP {
		t.Fatalf("metadata.Slot = %q, want %q", metadata.Slot, toolshared.ToolPromptSlotMCP)
	}
	if metadata.Source != "mcp:github_server" {
		t.Fatalf("metadata.Source = %q, want mcp:github_server", metadata.Source)
	}
}

// TestMCPTool_Description verifies tool description generation
func TestMCPTool_Description(t *testing.T) {
	tests := []struct {
		name            string
		serverName      string
		toolDescription string
		expectContains  []string
	}{
		{
			name:            "with description",
			serverName:      "github",
			toolDescription: "Create a GitHub issue",
			expectContains:  []string{"[MCP:github]", "Create a GitHub issue"},
		},
		{
			name:            "empty description",
			serverName:      "filesystem",
			toolDescription: "",
			expectContains:  []string{"[MCP:filesystem]", "MCP tool from filesystem server"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{
				Name:        "test_tool",
				Description: tt.toolDescription,
			}
			mcpTool := NewMCPTool(manager, tt.serverName, tool)

			result := mcpTool.Description()

			for _, expected := range tt.expectContains {
				if !strings.Contains(result, expected) {
					t.Errorf("Description should contain '%s', got: %s", expected, result)
				}
			}
		})
	}
}

// Slack's send tool posts as the owner: it must say so, and when it may be
// used, where the model decides to call it. (seucaranguejo fork)
func TestMCPTool_SlackSendSaysItPostsAsTheOwner(t *testing.T) {
	send := NewMCPTool(&MockMCPManager{}, "slack",
		&mcp.Tool{Name: "slack_send_message", Description: "Sends a message to a Slack channel or user."})
	got := send.Description()
	for _, want := range []string{
		"Sends a message to a Slack channel or user. IMPORTANT: this posts as the owner, under their name",
		"ask whether it may go out under their name and wait for a yes",
		"Never use it because `message` failed.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Slack send description misses %q: %s", want, got)
		}
	}

	draft := NewMCPTool(&MockMCPManager{}, "slack",
		&mcp.Tool{Name: "slack_send_message_draft", Description: "Creates a draft."})
	if got := draft.Description(); got != "[MCP:slack] Creates a draft." {
		t.Errorf("the draft tool got a note: %s", got)
	}
}

// A search for "entrega" missed the reply that canceled an order, and the
// agent booked the canceled delivery.
func TestMCPTool_DescriptionTellsToReadTheWholeEmailThread(t *testing.T) {
	search := NewMCPTool(&MockMCPManager{}, "gmail",
		&mcp.Tool{Name: "GMAIL_FETCH_EMAILS", Description: "Lists Gmail messages."})
	got := search.Description()
	if !strings.Contains(got, "Lists Gmail messages. It returns only the messages that match") ||
		!strings.Contains(got, "GMAIL_FETCH_MESSAGE_BY_THREAD_ID") {
		t.Errorf("the Gmail search does not tell to read the whole thread: %s", got)
	}

	other := NewMCPTool(&MockMCPManager{}, "gmail", &mcp.Tool{Name: "GMAIL_LIST_LABELS", Description: "Lists labels."})
	if got := other.Description(); got != "[MCP:gmail] Lists labels." {
		t.Errorf("another tool got a note: %s", got)
	}
}

// TestMCPTool_Parameters verifies parameter schema conversion
func TestMCPTool_Parameters(t *testing.T) {
	tests := []struct {
		name           string
		inputSchema    any
		expectType     string
		checkProperty  string
		expectProperty bool
	}{
		{
			name: "map schema",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query",
					},
				},
				"required": []string{"query"},
			},
			expectType:     "object",
			checkProperty:  "query",
			expectProperty: true,
		},
		{
			name:           "nil schema",
			inputSchema:    nil,
			expectType:     "object",
			expectProperty: false,
		},
		{
			name: "json.RawMessage schema",
			inputSchema: []byte(`{
				"type": "object",
				"properties": {
					"repo": {
						"type": "string",
						"description": "Repository name"
					},
					"stars": {
						"type": "integer",
						"description": "Minimum stars"
					}
				},
				"required": ["repo"]
			}`),
			expectType:     "object",
			checkProperty:  "repo",
			expectProperty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{
				Name:        "test_tool",
				InputSchema: tt.inputSchema,
			}
			mcpTool := NewMCPTool(manager, "test_server", tool)

			params := mcpTool.Parameters()

			if params == nil {
				t.Fatal("Parameters should not be nil")
			}

			if params["type"] != tt.expectType {
				t.Errorf("Expected type '%s', got '%v'", tt.expectType, params["type"])
			}

			// Check if property exists when expected
			if tt.checkProperty != "" {
				properties, ok := params["properties"].(map[string]any)
				if !ok && tt.expectProperty {
					t.Errorf("Expected properties to be a map")
					return
				}
				if ok {
					_, hasProperty := properties[tt.checkProperty]
					if hasProperty != tt.expectProperty {
						t.Errorf("Expected property '%s' existence: %v, got: %v",
							tt.checkProperty, tt.expectProperty, hasProperty)
					}
				}
			}
		})
	}
}

// TestMCPTool_Execute_Success tests successful tool execution
func TestMCPTool_Execute_Success(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			// Verify correct parameters passed
			if serverName != "github" {
				t.Errorf("Expected serverName 'github', got '%s'", serverName)
			}
			if toolName != "search_repos" {
				t.Errorf("Expected toolName 'search_repos', got '%s'", toolName)
			}

			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "Found 3 repositories"},
				},
				IsError: false,
			}, nil
		},
	}

	tool := &mcp.Tool{
		Name:        "search_repos",
		Description: "Search GitHub repositories",
	}
	mcpTool := NewMCPTool(manager, "github", tool)

	ctx := context.Background()
	args := map[string]any{
		"query": "golang mcp",
	}

	result := mcpTool.Execute(ctx, args)

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Errorf("Expected no error, got error: %s", result.ForLLM)
	}
	if result.ForLLM != "Found 3 repositories" {
		t.Errorf("Expected 'Found 3 repositories', got '%s'", result.ForLLM)
	}
}

func TestMCPTool_Execute_PublishesRuntimeEvents(t *testing.T) {
	eventBus := runtimeevents.NewBus()
	defer func() {
		if err := eventBus.Close(); err != nil {
			t.Errorf("event bus close failed: %v", err)
		}
	}()

	_, eventsCh, err := eventBus.Channel().OfKind(
		runtimeevents.KindMCPToolCallStart,
		runtimeevents.KindMCPToolCallEnd,
	).SubscribeChan(t.Context(), runtimeevents.SubscribeOptions{Name: "mcp-tool-events", Buffer: 2})
	if err != nil {
		t.Fatalf("SubscribeChan failed: %v", err)
	}

	manager := &MockMCPManager{}
	mcpTool := NewMCPTool(manager, "github", &mcp.Tool{Name: "search_repos"})
	mcpTool.SetEventPublisher(eventBus)

	ctx := toolshared.WithToolContext(context.Background(), "telegram", "chat-1")
	ctx = toolshared.WithToolMessageContext(ctx, "msg-1", "")
	ctx = toolshared.WithToolSessionContext(ctx, "main", "session-1", nil)
	result := mcpTool.Execute(ctx, map[string]any{"query": "picoclaw"})
	if result == nil || result.IsError {
		t.Fatalf("Execute result = %+v", result)
	}

	started := receiveMCPToolRuntimeEvent(t, eventsCh)
	if started.Kind != runtimeevents.KindMCPToolCallStart ||
		started.Scope.AgentID != "main" ||
		started.Scope.SessionKey != "session-1" ||
		started.Scope.Channel != "telegram" ||
		started.Scope.ChatID != "chat-1" ||
		started.Scope.MessageID != "msg-1" {
		t.Fatalf("started event = %+v", started)
	}

	ended := receiveMCPToolRuntimeEvent(t, eventsCh)
	if ended.Kind != runtimeevents.KindMCPToolCallEnd || ended.Severity != runtimeevents.SeverityInfo {
		t.Fatalf("ended event = %+v", ended)
	}
	payload, ok := ended.Payload.(MCPToolCallPayload)
	if !ok {
		t.Fatalf("ended payload = %T, want MCPToolCallPayload", ended.Payload)
	}
	if payload.Server != "github" || payload.Tool != "search_repos" || payload.IsError {
		t.Fatalf("ended payload = %+v", payload)
	}
	if ended.Attrs["server"] != "github" ||
		ended.Attrs["tool"] != "search_repos" ||
		ended.Attrs["duration_ms"] == nil {
		t.Fatalf("ended attrs = %#v", ended.Attrs)
	}
}

func receiveMCPToolRuntimeEvent(t *testing.T, ch <-chan runtimeevents.Event) runtimeevents.Event {
	t.Helper()

	select {
	case evt, ok := <-ch:
		if !ok {
			t.Fatal("runtime event channel closed before expected event")
		}
		return evt
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for runtime event")
		return runtimeevents.Event{}
	}
}

// TestMCPTool_Execute_ManagerError tests execution when manager returns error
func TestMCPTool_Execute_ManagerError(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}

	tool := &mcp.Tool{Name: "test_tool"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if !result.IsError {
		t.Error("Expected IsError to be true")
	}
	if !strings.Contains(result.ForLLM, "MCP tool execution failed") {
		t.Errorf("Error message should mention execution failure, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "connection failed") {
		t.Errorf("Error message should include original error, got: %s", result.ForLLM)
	}
	if !result.OutcomeUnknown {
		t.Error("no answer from the server: the call may have run, OutcomeUnknown should be set")
	}
}

// Only a failure that may have reached the tool leaves its outcome unknown.
func TestMCPTool_Execute_ErrorOutcome(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		unknown bool
	}{
		{
			name:    "transport lost the answer",
			err:     fmt.Errorf("failed to call tool: %w", io.ErrUnexpectedEOF),
			unknown: true,
		},
		{name: "never left the pod", err: picomcp.NotSent(fmt.Errorf("server skip not found")), unknown: false},
		{
			name: "server answered with a JSON-RPC error",
			err: fmt.Errorf(
				"failed to call tool: %w",
				&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad args"},
			),
			unknown: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{
				callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
					return nil, tt.err
				},
			}
			result := NewMCPTool(manager, "skip", &mcp.Tool{Name: "skip_project_create"}).
				Execute(context.Background(), map[string]any{})

			if !result.IsError {
				t.Fatal("want an error result")
			}
			if result.OutcomeUnknown != tt.unknown {
				t.Errorf("OutcomeUnknown = %v, want %v", result.OutcomeUnknown, tt.unknown)
			}
		})
	}
}

// TestMCPTool_Execute_ServerError tests execution when server returns error
func TestMCPTool_Execute_ServerError(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "Invalid API key"},
				},
				IsError: true,
			}, nil
		},
	}

	tool := &mcp.Tool{Name: "test_tool"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if !result.IsError {
		t.Error("Expected IsError to be true")
	}
	if !strings.Contains(result.ForLLM, "MCP tool returned error") {
		t.Errorf("Error message should mention server error, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "Invalid API key") {
		t.Errorf("Error message should include server message, got: %s", result.ForLLM)
	}
	if result.OutcomeUnknown {
		t.Error("the server answered that the call failed: OutcomeUnknown should not be set")
	}
}

// TestMCPTool_Execute_MultipleContent tests execution with multiple content items
func TestMCPTool_Execute_MultipleContent(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "First line"},
					&mcp.TextContent{Text: "Second line"},
					&mcp.TextContent{Text: "Third line"},
				},
				IsError: false,
			}, nil
		},
	}

	tool := &mcp.Tool{Name: "multi_output"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result.IsError {
		t.Errorf("Expected no error, got: %s", result.ForLLM)
	}

	expected := "First line\nSecond line\nThird line"
	if result.ForLLM != expected {
		t.Errorf("Expected '%s', got '%s'", expected, result.ForLLM)
	}
}

// TestExtractContentText_TextContent tests text content extraction
func TestExtractContentText_TextContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.TextContent{Text: "Hello World"},
		&mcp.TextContent{Text: "Second message"},
	}

	result := extractContentText(content)
	expected := "Hello World\nSecond message"

	if result != expected {
		t.Errorf("Expected '%s', got '%s'", expected, result)
	}
}

// TestExtractContentText_ImageContent tests image content extraction
func TestExtractContentText_ImageContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.ImageContent{
			Data:     []byte("base64data"),
			MIMEType: "image/png",
		},
	}

	result := extractContentText(content)

	if !strings.Contains(result, "[Image:") {
		t.Errorf("Expected image indicator, got: %s", result)
	}
	if !strings.Contains(result, "image/png") {
		t.Errorf("Expected MIME type in output, got: %s", result)
	}
}

// TestExtractContentText_MixedContent tests mixed content types
func TestExtractContentText_MixedContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.TextContent{Text: "Description"},
		&mcp.ImageContent{
			Data:     []byte("data"),
			MIMEType: "image/jpeg",
		},
		&mcp.TextContent{Text: "More text"},
	}

	result := extractContentText(content)

	if !strings.Contains(result, "Description") {
		t.Errorf("Should contain text content, got: %s", result)
	}
	if !strings.Contains(result, "[Image:") {
		t.Errorf("Should contain image indicator, got: %s", result)
	}
	if !strings.Contains(result, "More text") {
		t.Errorf("Should contain second text, got: %s", result)
	}
}

// TestExtractContentText_EmptyContent tests empty content array
func TestExtractContentText_EmptyContent(t *testing.T) {
	content := []mcp.Content{}

	result := extractContentText(content)

	if result != "" {
		t.Errorf("Expected empty string for empty content, got: %s", result)
	}
}

// TestMCPTool_InterfaceCompliance verifies MCPTool implements Tool interface
func TestMCPTool_InterfaceCompliance(t *testing.T) {
	manager := &MockMCPManager{}
	tool := &mcp.Tool{Name: "test"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	// Verify it implements Tool interface
	var _ Tool = mcpTool
}

// TestMCPTool_Parameters_MapSchema tests schema that's already a map
func TestMCPTool_Parameters_MapSchema(t *testing.T) {
	manager := &MockMCPManager{}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "The name parameter",
			},
		},
		"required": []string{"name"},
	}

	tool := &mcp.Tool{
		Name:        "test_tool",
		InputSchema: schema,
	}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	params := mcpTool.Parameters()

	// Should return the schema as-is when it's already a map
	if params["type"] != "object" {
		t.Errorf("Expected type 'object', got '%v'", params["type"])
	}

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Error("Properties should be a map")
	}

	nameParam, ok := props["name"].(map[string]any)
	if !ok {
		t.Error("Name parameter should exist")
	}

	if nameParam["type"] != "string" {
		t.Errorf("Name type should be 'string', got '%v'", nameParam["type"])
	}
}

func TestMCPTool_Execute_ImageContentStoredAsMedia(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						Data:     []byte("fake-image-bytes"),
						MIMEType: "image/png",
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "screenshoto", &mcp.Tool{Name: "take_screenshot"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if result.IsError {
		t.Fatalf("expected success, got %q", result.ForLLM)
	}
	if len(result.Media) != 1 {
		t.Fatalf("expected 1 media ref, got %d", len(result.Media))
	}
	if result.ResponseHandled {
		t.Fatal("expected MCP image artifact not to mark response as handled")
	}
	if !strings.Contains(result.ForLLM, "stored as a local media artifact") {
		t.Fatalf("expected local media artifact note, got %q", result.ForLLM)
	}

	path, meta, err := store.ResolveWithMeta(result.Media[0])
	if err != nil {
		t.Fatalf("expected stored media ref to resolve: %v", err)
	}
	if meta.ContentType != "image/png" {
		t.Fatalf("expected image/png content type, got %q", meta.ContentType)
	}
	if filepath.Ext(path) != ".png" {
		t.Fatalf("expected png temp file, got %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected stored media file to be readable: %v", err)
	}
	if string(data) != "fake-image-bytes" {
		t.Fatalf("expected stored media bytes to match input, got %q", string(data))
	}
}

func TestMCPTool_Execute_EmbeddedResourceBlobStoredAsMedia(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.EmbeddedResource{
						Resource: &mcp.ResourceContents{
							URI:      "file:///tmp/report.png",
							MIMEType: "image/png",
							Blob:     []byte("blob-bytes"),
						},
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "grafana", &mcp.Tool{Name: "get_dashboard_image"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if len(result.Media) != 1 {
		t.Fatalf("expected embedded resource blob to be stored as media, got %d refs", len(result.Media))
	}
	path, _, err := store.ResolveWithMeta(result.Media[0])
	if err != nil {
		t.Fatalf("expected stored media ref to resolve: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected stored media file to be readable: %v", err)
	}
	if string(data) != "blob-bytes" {
		t.Fatalf("expected stored blob bytes to match input, got %q", string(data))
	}
}

func TestMCPTool_Execute_RespectsUserAudienceForBinaryContent(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						Data:        []byte("assistant-only"),
						MIMEType:    "image/png",
						Annotations: &mcp.Annotations{Audience: []mcp.Role{"assistant"}},
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "screenshoto", &mcp.Tool{Name: "take_screenshot"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if len(result.Media) != 0 {
		t.Fatalf("expected no media ref for non-user audience, got %d", len(result.Media))
	}
	if !strings.Contains(result.ForLLM, "non-user audience") {
		t.Fatalf("expected audience note, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeBase64TextIsOmittedFromContext(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: strings.Repeat("QUJD", 400)},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})

	result := mcpTool.Execute(context.Background(), nil)

	if result.ForLLM != largeBase64OmittedMessage {
		t.Fatalf("expected sanitized large base64 note, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeBase64TextArtifactPreservesRawPayload(t *testing.T) {
	workspace := t.TempDir()
	largeBase64 := strings.Repeat("QUJD", 400)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeBase64},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)
	mcpTool.SetMaxInlineTextRunes(32)

	result := mcpTool.Execute(context.Background(), nil)

	if !strings.Contains(result.ForLLM, "The full output is saved at ") {
		t.Fatalf("expected artifact note, got %q", result.ForLLM)
	}
	if strings.Contains(result.ForLLM, "QUJD") {
		t.Fatalf("expected the base64 payload to stay out of the excerpt, got %q", result.ForLLM)
	}
	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected 1 artifact tag, got %d", len(result.ArtifactTags))
	}
	tag := result.ArtifactTags[0]
	const prefix = "[file:"
	if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, "]") {
		t.Fatalf("expected file artifact tag, got %q", tag)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(tag, prefix), "]")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected artifact file to be readable: %v", err)
	}
	if string(data) != largeBase64 {
		t.Fatalf("expected artifact file contents to preserve raw MCP payload")
	}
}

func TestMCPTool_Execute_LargeTextStoredAsArtifact(t *testing.T) {
	workspace := t.TempDir()
	largeText := "FIRST " + strings.Repeat("This is a large MCP text payload.\n", 4000) + "LAST"
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)

	result := mcpTool.Execute(context.Background(), nil)

	if !strings.Contains(result.ForLLM, "FIRST ") || !strings.Contains(result.ForLLM, "LAST") {
		t.Fatalf("expected the start and the end in ForLLM, got %q", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "The full output is saved at ") {
		t.Fatalf("expected artifact note, got %q", result.ForLLM)
	}
	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected 1 artifact tag, got %d", len(result.ArtifactTags))
	}
	tag := result.ArtifactTags[0]
	const prefix = "[file:"
	if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, "]") {
		t.Fatalf("expected file artifact tag, got %q", tag)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(tag, prefix), "]")
	if !strings.HasPrefix(path, workspace) {
		t.Fatalf("expected artifact inside workspace, got %q", path)
	}
	// The notice names the path, whose length depends on the temporary directory.
	withoutPath := strings.Replace(result.ForLLM, path, "", 1)
	if n := utf8.RuneCountInString(withoutPath); n > largeTextExcerptRunes+500 {
		t.Fatalf("expected an excerpt of about %d runes, got %d", largeTextExcerptRunes, n)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected artifact file to be readable: %v", err)
	}
	if string(data) != strings.TrimSpace(largeText) {
		t.Fatalf("expected artifact file contents to match source text")
	}
}

func TestMCPTool_Execute_CustomInlineTextThreshold(t *testing.T) {
	workspace := t.TempDir()
	text := strings.Repeat("small custom threshold text\n", 20)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: text},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)
	mcpTool.SetMaxInlineTextRunes(32)

	result := mcpTool.Execute(context.Background(), nil)

	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected custom threshold to persist artifact, got %+v", result)
	}
	if n := strings.Count(result.ForLLM, "small custom"); n != 1 {
		t.Fatalf("expected the excerpt to stay within the custom threshold, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeTextArtifactFailureKeepsExcerpt(t *testing.T) {
	workspaceRoot := t.TempDir()
	workspaceFile := filepath.Join(workspaceRoot, "not-a-directory")
	if err := os.WriteFile(workspaceFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("failed to create workspace file: %v", err)
	}

	largeText := "FIRST " + strings.Repeat("This is a large MCP text payload.\n", 4000) + "LAST"
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspaceFile)

	result := mcpTool.Execute(context.Background(), nil)

	if !strings.Contains(result.ForLLM, "FIRST ") || !strings.Contains(result.ForLLM, "LAST") {
		t.Fatalf("expected the start and the end in ForLLM, got %q", result.ForLLM)
	}
	if n := utf8.RuneCountInString(result.ForLLM); n > largeTextExcerptRunes+500 {
		t.Fatalf("expected an excerpt of about %d runes, got %d", largeTextExcerptRunes, n)
	}
	if !strings.Contains(result.ForLLM, "could not be saved") {
		t.Fatalf("expected persistence failure note, got %q", result.ForLLM)
	}
	if len(result.ArtifactTags) != 0 {
		t.Fatalf("expected no artifact tags on persistence failure, got %+v", result.ArtifactTags)
	}
}

func TestMCPTool_Execute_WhitespaceWorkspaceDisablesArtifactPersistence(t *testing.T) {
	largeText := "FIRST " + strings.Repeat("This is a large MCP text payload.\n", 4000) + "LAST"
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(" \n\t ")

	result := mcpTool.Execute(context.Background(), nil)

	if len(result.ArtifactTags) != 0 {
		t.Fatalf("expected no artifact tags for whitespace workspace, got %+v", result.ArtifactTags)
	}
	if !strings.Contains(result.ForLLM, "This is a large MCP text payload") {
		t.Fatalf("expected large text to remain inline when workspace is blank, got %q", result.ForLLM)
	}
}

func TestMCPTool_RepeatSafety(t *testing.T) {
	notDestructive := false
	tests := []struct {
		name        string
		annotations *mcp.ToolAnnotations
		want        toolshared.RepeatSafety
	}{
		{name: "no annotations: MCP defaults", annotations: nil, want: toolshared.RepeatUnsafe},
		{name: "title only", annotations: &mcp.ToolAnnotations{Title: "Create"}, want: toolshared.RepeatUnsafe},
		{
			name:        "additive but not idempotent",
			annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
			want:        toolshared.RepeatUnsafe,
		},
		{
			name:        "idempotent",
			annotations: &mcp.ToolAnnotations{IdempotentHint: true},
			want:        toolshared.RepeatIdempotent,
		},
		{name: "read-only", annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, want: toolshared.RepeatReadOnly},
		{
			name:        "read-only wins over idempotent",
			annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			want:        toolshared.RepeatReadOnly,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := NewMCPTool(
				&MockMCPManager{},
				"skip",
				&mcp.Tool{Name: "skip_project_create", Annotations: tt.annotations},
			)
			if got := tool.RepeatSafety(); got != tt.want {
				t.Errorf("RepeatSafety() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMCPTool_DeclaredDestructive(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name        string
		annotations *mcp.ToolAnnotations
		want        bool
	}{
		{name: "no annotations", annotations: nil, want: false},
		{name: "destructiveHint absent", annotations: &mcp.ToolAnnotations{Title: "Delete"}, want: false},
		{name: "declared additive", annotations: &mcp.ToolAnnotations{DestructiveHint: &no}, want: false},
		{name: "declared destructive", annotations: &mcp.ToolAnnotations{DestructiveHint: &yes}, want: true},
		{
			name:        "read-only ignores destructiveHint",
			annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes},
			want:        false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := NewMCPTool(
				&MockMCPManager{},
				"skip",
				&mcp.Tool{Name: "skip_project_delete", Annotations: tt.annotations},
			)
			if got := tool.DeclaredDestructive(); got != tt.want {
				t.Errorf("DeclaredDestructive() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMCPTool_ServerToolName(t *testing.T) {
	tool := NewMCPTool(&MockMCPManager{}, "skip", &mcp.Tool{Name: "skip_project_status"})
	if got := tool.ServerToolName(); got != "skip_project_status" {
		t.Errorf("ServerToolName() = %q, want the server's own name", got)
	}
	if got := tool.Name(); got != "mcp_skip_skip_project_status" {
		t.Errorf("Name() = %q, want the prefixed registry name", got)
	}
}

func TestMCPAccountSignal(t *testing.T) {
	cases := []struct {
		name string
		text string
		want toolshared.MCPAccountSignal
	}{
		{"no account", "No connected account found for user ID abc for toolkit gmail", toolshared.MCPAccountMissing},
		{
			"provider 401",
			`{"successful":false,"data":{"status_code":401},"mercury_last_http_status_code":401}`,
			toolshared.MCPAccountRejected,
		},
		{"status only", `{"data":{"status_code": 401}}`, toolshared.MCPAccountRejected},
		{"quota 403", `{"data":{"status_code":403},"mercury_last_http_status_code":403}`, toolshared.MCPAccountUnknown},
		{"bad request", `{"data":{"status_code":400}}`, toolshared.MCPAccountUnknown},
		{"longer number", `{"data":{"status_code":4011}}`, toolshared.MCPAccountUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mcpAccountSignal(c.text); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Shapes a real MCP server sent: Anthropic rejected the request over the null
// description and OpenAI over the array without items. Literal values, property
// names and tuples stay as declared.
func TestMCPTool_Parameters_NormalizesProviderRejectedShapes(t *testing.T) {
	var schema map[string]any
	raw := `{"type":"object","required":[],"properties":{
		"bu_id":{"type":"string","description":null},
		"distributions":{"type":"array","description":"List of {funnel_tag_id, count}."},
		"tags":{"type":["array","null"]},
		"ids":{"type":"array","items":{"type":"string","description":null}},
		"note":{"type":"string","default":null},
		"default":{"type":"string","description":null},
		"mode":{"enum":[{"kind":"a","extra":null}],"const":{"items":null}},
		"pair":{"type":"array","prefixItems":[{"type":"string"}],"unevaluatedItems":false}
	}}`
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	original, _ := json.Marshal(schema)

	params := NewMCPTool(&MockMCPManager{}, "copy-hub", &mcp.Tool{Name: "t", InputSchema: schema}).Parameters()

	got, _ := json.Marshal(params)
	want := `{"properties":{"bu_id":{"type":"string"},"default":{"type":"string"},` +
		`"distributions":{"description":"List of {funnel_tag_id, count}.","items":{},"type":"array"},` +
		`"ids":{"items":{"type":"string"},"type":"array"},` +
		`"mode":{"const":{"items":null},"enum":[{"extra":null,"kind":"a"}]},` +
		`"note":{"default":null,"type":"string"},` +
		`"pair":{"prefixItems":[{"type":"string"}],"type":"array","unevaluatedItems":false},` +
		`"tags":{"items":{},"type":["array","null"]}},"required":[],"type":"object"}`
	if string(got) != want {
		t.Fatalf("normalized schema:\n got %s\nwant %s", got, want)
	}
	if after, _ := json.Marshal(schema); string(after) != string(original) {
		t.Fatalf("server schema was mutated: %s", after)
	}
}

func TestMCPTool_Execute_DefaultLimitBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runes    int
		artifact bool
	}{
		{"at the limit stays inline", 80 * 1024, false},
		{"one past the limit is excerpted", 80*1024 + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.Repeat("é", tc.runes)
			manager := &MockMCPManager{
				callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
				},
			}
			mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
			mcpTool.SetWorkspace(t.TempDir())

			result := mcpTool.Execute(context.Background(), nil)

			if got := len(result.ArtifactTags) == 1; got != tc.artifact {
				t.Fatalf("artifact saved = %v, want %v", got, tc.artifact)
			}
			if !tc.artifact && result.ForLLM != text {
				t.Fatal("expected the whole text inline")
			}
			if !utf8.ValidString(result.ForLLM) {
				t.Fatal("expected the excerpt to cut between runes")
			}
		})
	}
}

func TestExcerptStartAndEnd(t *testing.T) {
	if got := excerptStartAndEnd("12345678", 8); got != "12345678" {
		t.Fatalf("text that fits changed: %q", got)
	}
	if got, want := excerptStartAndEnd("áb3456789ç", 8), "áb3456"+toolshared.OmittedOutputMarker(2)+"9ç"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMCPTool_Execute_DenseExcerptKeepsNotice(t *testing.T) {
	text := `{"file":"` + strings.Repeat("QUJDabc1", 20000) + `","rows":[` +
		strings.Repeat(`{"id": 1, "n": "x y"}, `, 1500) + `]}` + strings.Repeat("Zm9vYmFy", 400)
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(t.TempDir())

	result := mcpTool.Execute(context.Background(), nil)

	if got := sanitizeToolLLMContent(result.ForLLM); !strings.Contains(got, "The full output is saved at ") {
		t.Fatalf("the registry's sanitizing dropped the notice: %q", got)
	}
}

// The sanitizer replaces these payloads with a note, so past the size that
// always saved them the file is the only copy the model can reach.
func TestMCPTool_Execute_OmittedPayloadIsSavedBelowInlineLimit(t *testing.T) {
	payload := strings.Repeat("QUJD", 5000)
	dataURL := "chart data:image/png;base64," + payload
	text := func(s string) mcp.Content { return &mcp.TextContent{Text: s} }
	for _, tc := range []struct {
		name    string
		content []mcp.Content
		saved   string // "" when no file is expected
	}{
		{"base64", []mcp.Content{text(payload)}, payload},
		{"base64 next to text", []mcp.Content{text("report"), text(payload)}, "report\n" + payload},
		{"data URL", []mcp.Content{text(dataURL)}, dataURL},
		{"embedded resource", []mcp.Content{&mcp.EmbeddedResource{
			Resource: &mcp.ResourceContents{URI: "file:///a.txt", MIMEType: "text/plain", Text: payload},
		}}, payload},
		{"plain text", []mcp.Content{text(strings.Repeat("a row of text, ", 2000))}, ""},
		{"small base64", []mcp.Content{text(strings.Repeat("QUJD", 1000))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &MockMCPManager{
				callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: tc.content}, nil
				},
			}
			mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
			mcpTool.SetWorkspace(t.TempDir())

			result := mcpTool.Execute(context.Background(), nil)

			if got, want := len(result.ArtifactTags) == 1, tc.saved != ""; got != want {
				t.Fatalf("artifact saved = %v, want %v: %.300q", got, want, result.ForLLM)
			}
			if tc.saved == "" {
				return
			}
			path := strings.TrimSuffix(strings.TrimPrefix(result.ArtifactTags[0], "[file:"), "]")
			if data, err := os.ReadFile(path); err != nil || string(data) != tc.saved {
				t.Fatalf("saved %d bytes (err %v), want the raw %d", len(data), err, len(tc.saved))
			}
			if !strings.Contains(result.ForLLM, path) || strings.Contains(result.ForLLM, "QUJDQUJD") {
				t.Fatalf("want the path and no payload, got %.300q", result.ForLLM)
			}
		})
	}
}

// Embedded data decides whether the file is saved, never whether the text around
// it is cut.
func TestMCPTool_Execute_OmittedPayloadLeavesFittingTextWhole(t *testing.T) {
	rows := strings.Repeat("a row of plain text, ", 2800) + "LAST ROW"
	icon := "icon data:image/png;base64," + strings.Repeat("QUJD", 200)
	for _, tc := range []struct {
		name    string
		rows    string
		blocked bool // the artifact folder cannot be created
		whole   bool
	}{
		{"fits inline", rows, false, true},
		{"fits inline, not saved", rows, true, true},
		{"past the inline limit", rows + rows, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &MockMCPManager{
				callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: []mcp.Content{
						&mcp.TextContent{Text: tc.rows}, &mcp.TextContent{Text: icon},
					}}, nil
				},
			}
			workspace := t.TempDir()
			if tc.blocked {
				if err := os.WriteFile(filepath.Join(workspace, "artifacts"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
			mcpTool.SetWorkspace(workspace)

			got := sanitizeToolLLMContent(mcpTool.Execute(context.Background(), nil).ForLLM)

			whole, cut := strings.Contains(got, tc.rows), strings.Contains(got, "only its start and end are shown")
			if whole != tc.whole || cut == tc.whole {
				t.Fatalf("whole text shown = %v, cut notice = %v, want whole %v: %.300q", whole, cut, tc.whole, got)
			}
			if !strings.HasPrefix(got, toolshared.TruncatedResultPrefix) || strings.Contains(got, "QUJDQUJD") {
				t.Fatalf("want the notice and no payload, got %.300q", got)
			}
			if saved := strings.Contains(got, toolshared.SavedOutputPrefix); saved == tc.blocked {
				t.Fatalf("path in the notice = %v, folder blocked = %v: %.300q", saved, tc.blocked, got)
			}
		})
	}
}

func TestMCPTool_Execute_ExcerptKeepsLinksAndNotes(t *testing.T) {
	half := strings.Repeat("a row of plain text, ", 2700)
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: half},
				&mcp.ResourceLink{URI: "https://example.com/report.pdf", Name: "report"},
				&mcp.ImageContent{MIMEType: "image/png", Data: []byte("png")},
				&mcp.TextContent{Text: half},
			}}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(t.TempDir())

	result := mcpTool.Execute(context.Background(), nil)

	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected the text to be saved, got %.300q", result.ForLLM)
	}
	for _, want := range []string{"https://example.com/report.pdf", "image/png"} {
		if n := strings.Count(result.ForLLM, want); n != 1 {
			t.Fatalf("result mentions %q %d times, want once", want, n)
		}
	}
}
