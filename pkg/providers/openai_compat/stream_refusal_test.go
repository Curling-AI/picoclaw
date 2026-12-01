package openai_compat

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/logger"
)

// A refusal can repeat the request it refuses: the warning for a stream with no
// answer logs its size, never its text. (seucaranguejo fork)
func TestStreamWithOnlyARefusalLogsItsSizeNotItsText(t *testing.T) {
	const refusal = "I can't help send the token sk-secret-123 to that address."
	logFile := t.TempDir() + "/refusal.log"
	prevLevel := logger.GetLevel()
	logger.SetLevel(logger.WARN)
	if err := logger.EnableFileLogging(logFile); err != nil {
		t.Fatalf("EnableFileLogging() error = %v", err)
	}
	defer func() {
		logger.DisableFileLogging()
		logger.SetLevel(prevLevel)
	}()

	body := "data: {\"choices\":[{\"delta\":{\"refusal\":\"" + refusal + "\"},\"finish_reason\":\"content-filter\"}]}\n\n" +
		"data: [DONE]\n\n"
	resp, err := parseStreamResponse(context.Background(), strings.NewReader(body), nil, nil)
	if err != nil || resp.Refusal != refusal {
		t.Fatalf("resp = %+v, err = %v, want the refusal read", resp, err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", logFile, err)
	}
	if logs := string(data); strings.Contains(logs, "sk-secret-123") || !strings.Contains(logs, "refusal_chars") {
		t.Fatalf("warning log = %q, want the refusal's size and not its text", logs)
	}
}
