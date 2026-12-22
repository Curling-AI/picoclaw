package tools

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fixedMCPManager struct{ content []mcp.Content }

func (m fixedMCPManager) CallTool(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: m.content}, nil
}

// The registry sanitizes what the connector tool returns, so only a call
// through it shows whether the model is left with the payload or its path.
func TestRegistryExecute_MCPPayloadSplitInBlocksIsSaved(t *testing.T) {
	block := strings.Repeat("QUJD", 250)
	content := make([]mcp.Content, 20)
	blocks := make([]string, len(content))
	for i := range content {
		content[i], blocks[i] = &mcp.TextContent{Text: block}, block
	}
	mcpTool := NewMCPTool(fixedMCPManager{content}, "files", &mcp.Tool{Name: "download"})
	mcpTool.SetWorkspace(t.TempDir())
	registry := NewToolRegistry()
	registry.Register(mcpTool)

	result := registry.Execute(context.Background(), mcpTool.Name(), nil)

	if len(result.ArtifactTags) != 1 {
		t.Fatalf("the payload was omitted and not saved: %.300q", result.ForLLM)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(result.ArtifactTags[0], "[file:"), "]")
	if data, err := os.ReadFile(path); err != nil || string(data) != strings.Join(blocks, "\n") {
		t.Fatalf("saved %d bytes (err %v), want the raw blocks", len(data), err)
	}
	if !strings.Contains(result.ForLLM, path) || strings.Contains(result.ForLLM, "QUJDQUJD") {
		t.Fatalf("want the path and no payload, got %.300q", result.ForLLM)
	}
}
