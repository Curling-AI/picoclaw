package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/media"
)

// TestShellTool_Success verifies successful command execution
func TestShellTool_Success(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "echo 'hello world'",
	}

	result := tool.Execute(ctx, args)

	// Success should not be an error
	if result.IsError {
		t.Errorf("Expected success, got IsError=true: %s", result.ForLLM)
	}

	// ForUser should contain command output
	if !strings.Contains(result.ForUser, "hello world") {
		t.Errorf("Expected ForUser to contain 'hello world', got: %s", result.ForUser)
	}

	// ForLLM should contain full output
	if !strings.Contains(result.ForLLM, "hello world") {
		t.Errorf("Expected ForLLM to contain 'hello world', got: %s", result.ForLLM)
	}
}

// TestShellTool_Failure verifies failed command execution
func TestShellTool_Failure(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "ls /nonexistent_directory_12345",
	}

	result := tool.Execute(ctx, args)

	// Failure should be marked as error
	if !result.IsError {
		t.Errorf("Expected error for failed command, got IsError=false")
	}

	// ForUser should contain error information
	if result.ForUser == "" {
		t.Errorf("Expected ForUser to contain error info, got empty string")
	}

	// ForLLM should contain exit code or error
	if !strings.Contains(result.ForLLM, "Exit code") && result.ForUser == "" {
		t.Errorf("Expected ForLLM to contain exit code or error, got: %s", result.ForLLM)
	}
}

// TestShellTool_Timeout verifies command timeout handling
func TestShellTool_Timeout(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	tool.SetTimeout(100 * time.Millisecond)

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "sleep 10",
	}

	result := tool.Execute(ctx, args)

	// Timeout should be marked as error
	if !result.IsError {
		t.Errorf("Expected error for timeout, got IsError=false")
	}

	// Should mention timeout
	if !strings.Contains(result.ForLLM, "timed out") && !strings.Contains(result.ForUser, "timed out") {
		t.Errorf("Expected timeout message, got ForLLM: %s, ForUser: %s", result.ForLLM, result.ForUser)
	}
}

// TestShellTool_WorkingDir verifies custom working directory
func TestShellTool_WorkingDir(t *testing.T) {
	// Create temp directory
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	os.WriteFile(testFile, []byte("test content"), 0o644)

	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "cat test.txt",
		"cwd":     tmpDir,
	}

	result := tool.Execute(ctx, args)

	if result.IsError {
		t.Errorf("Expected success in custom working dir, got error: %s", result.ForLLM)
	}

	if !strings.Contains(result.ForUser, "test content") {
		t.Errorf("Expected output from custom dir, got: %s", result.ForUser)
	}
}

// TestShellTool_DangerousCommand verifies safety guard blocks dangerous commands
func TestShellTool_DangerousCommand(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action": "run",
		// rm -rf and sudo are intentionally allowed (agents run in isolated
		// per-tenant pods); mkfs remains denied as a still-dangerous command.
		"command": "mkfs /dev/sda",
	}

	result := tool.Execute(ctx, args)

	// Dangerous command should be blocked
	if !result.IsError {
		t.Errorf("Expected dangerous command to be blocked (IsError=true)")
	}

	if !strings.Contains(result.ForLLM, "blocked") && !strings.Contains(result.ForUser, "blocked") {
		t.Errorf("Expected 'blocked' message, got ForLLM: %s, ForUser: %s", result.ForLLM, result.ForUser)
	}
}

// kill is intentionally NOT denied: agents legitimately manage their own
// processes (e.g. pkill a dev server before restarting it), and the pod is
// the real confinement boundary — see the defaultDenyPatterns comment.
func TestShellTool_KillAllowed(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "kill -0 $$",
	}

	result := tool.Execute(ctx, args)
	if strings.Contains(result.ForLLM, "blocked") || strings.Contains(result.ForUser, "blocked") {
		t.Errorf("kill must not trip the safety guard, got ForLLM: %s, ForUser: %s", result.ForLLM, result.ForUser)
	}
}

// TestShellTool_MissingCommand verifies error handling for missing command
func TestShellTool_MissingCommand(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{}

	result := tool.Execute(ctx, args)

	// Should return error result
	if !result.IsError {
		t.Errorf("Expected error when command is missing")
	}
}

// TestShellTool_StderrCapture verifies stderr is captured and included
func TestShellTool_StderrCapture(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "sh -c 'echo stdout; echo stderr >&2'",
	}

	result := tool.Execute(ctx, args)

	// Both stdout and stderr should be in output
	if !strings.Contains(result.ForLLM, "stdout") {
		t.Errorf("Expected stdout in output, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "stderr") {
		t.Errorf("Expected stderr in output, got: %s", result.ForLLM)
	}
}

// The model's text keeps the whole output, for the agent to trim; the person
// gets its start, or all of it when the command timed out.
func TestShellTool_LongOutput(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for i := 1; i <= 5000; i++ {
		lines.WriteString(strconv.Itoa(i) + "\n")
	}
	for _, c := range []struct {
		name, command string
		wholeForUser  bool
	}{
		{"exits", "seq 1 5000", false},
		{"times out", "seq 1 5000; sleep 5", true},
	} {
		got := tool.Execute(context.Background(), map[string]any{"command": c.command, "timeout": 1.0})
		if !strings.HasSuffix(got.ForLLM, lines.String()) || got.LLMLimit != maxExecOutputChars {
			t.Errorf("%s: ForLLM has %d bytes and limit %d, want all, limited", c.name, len(got.ForLLM), got.LLMLimit)
		}
		if whole := strings.HasSuffix(got.ForUser, lines.String()); whole != c.wholeForUser ||
			!whole && !strings.HasSuffix(got.ForUser, "more chars)") {
			t.Errorf("%s: the person got %d bytes, whole = %v", c.name, len(got.ForUser), whole)
		}
	}
}

// An image embedded in a long output becomes an attachment only when all of it
// is in what the person gets: never half of it, never twice.
func TestShellTool_ImagesInLongOutput(t *testing.T) {
	const imageBytes = 3000
	image := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, imageBytes))
	prose := strings.Repeat("a line of the log.\n", 480) // 9,120 bytes
	// The two spaces put the cut at a whole base64 group, so half an image decodes.
	acrossCut := prose + "  " + image + ".\n" + prose
	for _, c := range []struct {
		name, output, after string
		attachments         int
	}{
		{"at the start", image + ".\n" + prose + prose, "", 1},
		{"across the cut", acrossCut, "", 0},
		{"past the cut", prose + prose + image + ".\n", "", 0},
		{"across the cut, timed out", acrossCut, "; sleep 5", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte(c.output), 0o600); err != nil {
				t.Fatal(err)
			}
			tool, err := NewExecTool(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			store := media.NewFileMediaStore()
			r := NewToolRegistry()
			r.SetMediaStore(store)
			r.Register(tool)
			got := r.ExecuteWithContext(context.Background(), "exec",
				map[string]any{"command": "cat out.txt" + c.after, "timeout": 1.0}, "telegram", "chat-42", nil)
			if len(got.Media) != c.attachments {
				t.Fatalf("%d attachments, want %d", len(got.Media), c.attachments)
			}
			for _, ref := range got.Media {
				path, err := store.Resolve(ref)
				if err != nil {
					t.Fatal(err)
				}
				if info, err := os.Stat(path); err != nil || info.Size() != imageBytes {
					t.Errorf("the attachment is broken: %v (%v)", info, err)
				}
			}
			if strings.Contains(got.ForLLM, "base64,") || strings.Contains(got.ForUser, "base64,") {
				t.Error("the image is still in the text")
			}
			if n := strings.Count(got.ForLLM, "a line of the log.\n"); n != 960 {
				t.Errorf("%d lines of the log left, want them all", n)
			}
		})
	}
}

func TestSanitizeToolLLMContent_AFileDumpedAfterALogKeepsTheLog(t *testing.T) {
	text := strings.Repeat("a line of the log.\n", 200) + strings.Repeat("QUJD", 200_000)
	if got := sanitizeToolLLMContent(text, maxExecOutputChars); got != text {
		t.Errorf("got %.100q, want the text kept", got)
	}
	if got := sanitizeToolLLMContent(
		strings.Repeat("QUJD", 5000),
		maxExecOutputChars,
	); got != largeBase64OmittedMessage {
		t.Errorf("got %.100q, want the payload left out", got)
	}
}

// TestShellTool_WorkingDir_OutsideWorkspace verifies that working_dir cannot escape the workspace directly
func TestShellTool_WorkingDir_OutsideWorkspace(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	outsideDir := filepath.Join(root, "outside")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("failed to create workspace: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("failed to create outside dir: %v", err)
	}

	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "pwd",
		"cwd":     outsideDir,
	})

	if !result.IsError {
		t.Fatalf("expected working_dir outside workspace to be blocked, got output: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "blocked") {
		t.Errorf("expected 'blocked' in error, got: %s", result.ForLLM)
	}
}

// TestShellTool_WorkingDir_SymlinkEscape verifies that a symlink inside the workspace
// pointing outside cannot be used as working_dir to escape the sandbox.
func TestShellTool_WorkingDir_SymlinkEscape(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	secretDir := filepath.Join(root, "secret")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("failed to create workspace: %v", err)
	}
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatalf("failed to create secret dir: %v", err)
	}
	os.WriteFile(filepath.Join(secretDir, "secret.txt"), []byte("top secret"), 0o644)

	// symlink lives inside the workspace but resolves to secretDir outside it
	link := filepath.Join(workspace, "escape")
	if err := os.Symlink(secretDir, link); err != nil {
		t.Skipf("symlinks not supported in this environment: %v", err)
	}

	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "cat secret.txt",
		"cwd":     link,
	})

	if !result.IsError {
		t.Fatalf("expected symlink working_dir escape to be blocked, got output: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "blocked") {
		t.Errorf("expected 'blocked' in error, got: %s", result.ForLLM)
	}
}

// TestShellTool_RemoteChannelBlockedByDefault verifies exec is blocked for remote channels
func TestShellTool_RemoteChannelBlockedByDefault(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.AllowRemote = false

	tool, err := NewExecToolWithConfig("", false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	ctx := WithToolContext(context.Background(), "telegram", "chat-1")
	result := tool.Execute(ctx, map[string]any{"action": "run", "command": "echo hi"})

	if !result.IsError {
		t.Fatal("expected remote-channel exec to be blocked")
	}
	if !strings.Contains(result.ForLLM, "restricted to internal channels") {
		t.Errorf("expected 'restricted to internal channels' message, got: %s", result.ForLLM)
	}
}

// TestShellTool_InternalChannelAllowed verifies exec is allowed for internal channels
func TestShellTool_InternalChannelAllowed(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.AllowRemote = false

	tool, err := NewExecToolWithConfig("", false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	ctx := WithToolContext(context.Background(), "cli", "direct")
	result := tool.Execute(ctx, map[string]any{"action": "run", "command": "echo hi"})

	if result.IsError {
		t.Fatalf("expected internal channel exec to succeed, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "hi") {
		t.Errorf("expected output to contain 'hi', got: %s", result.ForLLM)
	}
}

// TestShellTool_EmptyChannelBlockedWhenNotAllowRemote verifies fail-closed when no channel context
func TestShellTool_EmptyChannelBlockedWhenNotAllowRemote(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.AllowRemote = false

	tool, err := NewExecToolWithConfig("", false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	result := tool.Execute(context.Background(), map[string]any{
		"command": "echo hi",
	})

	if !result.IsError {
		t.Fatal("expected exec with empty channel to be blocked when allowRemote=false")
	}
}

// TestShellTool_AllowRemoteBypassesChannelCheck verifies allowRemote=true permits any channel
func TestShellTool_AllowRemoteBypassesChannelCheck(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.AllowRemote = true

	tool, err := NewExecToolWithConfig("", false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	ctx := WithToolContext(context.Background(), "telegram", "chat-1")
	result := tool.Execute(ctx, map[string]any{"action": "run", "command": "echo hi"})

	if result.IsError {
		t.Fatalf("expected allowRemote=true to permit remote channel, got: %s", result.ForLLM)
	}
}

// TestShellTool_RestrictToWorkspace verifies workspace restriction
func TestShellTool_RestrictToWorkspace(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	tool.SetRestrictToWorkspace(true)

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "cat ../../etc/passwd",
	}

	result := tool.Execute(ctx, args)

	// Path traversal should be blocked
	if !result.IsError {
		t.Errorf("Expected path traversal to be blocked with restrictToWorkspace=true")
	}

	if !strings.Contains(result.ForLLM, "blocked") && !strings.Contains(result.ForUser, "blocked") {
		t.Errorf(
			"Expected 'blocked' message for path traversal, got ForLLM: %s, ForUser: %s",
			result.ForLLM,
			result.ForUser,
		)
	}
}

// TestShellTool_RelativePathWithSlashAllowed verifies that local relative paths
// under the workspace are not mistaken for absolute paths by the safety guard.
func TestShellTool_RelativePathWithSlashAllowed(t *testing.T) {
	tmpDir := t.TempDir()
	scriptDir := filepath.Join(tmpDir, "skills", "calendar-query", "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatalf("failed to create script dir: %v", err)
	}
	scriptPath := filepath.Join(scriptDir, "query_calendar.py")
	if err := os.WriteFile(scriptPath, []byte("calendar ok\n"), 0o644); err != nil {
		t.Fatalf("failed to create script: %v", err)
	}

	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "cat skills/calendar-query/scripts/query_calendar.py",
	})

	if result.IsError {
		t.Fatalf("relative workspace script path should be allowed, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "calendar ok") {
		t.Fatalf("expected script output, got: %s", result.ForLLM)
	}
}

func TestShellTool_AttachedAbsolutePathsStillBlocked(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	commands := []string{
		"cat --file=/etc/passwd",
		"cc -I/etc main.c",
		"echo -isystem/usr/include",
	}

	for _, cmd := range commands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("attached absolute path should be blocked: %q\n  got: %s", cmd, result.ForLLM)
		}
	}
}

func TestShellTool_OptionValueRelativeSymlinkEscapeBlocked(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	outsideDir := filepath.Join(root, "outside")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("failed to create workspace: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("failed to create outside dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "passwd"), []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("failed to create outside file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workspace, "link")); err != nil {
		t.Skipf("symlinks not supported in this environment: %v", err)
	}

	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "echo --config=link/passwd",
	})

	if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
		t.Fatalf("option value symlink escape should be blocked, got: %s", result.ForLLM)
	}
}

// TestShellTool_DevNullAllowed verifies that /dev/null redirections are not blocked (issue #964).
func TestShellTool_DevNullAllowed(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	commands := []string{
		"echo hello 2>/dev/null",
		"echo hello >/dev/null",
		"echo hello > /dev/null",
		"echo hello 2> /dev/null",
		"echo hello >/dev/null 2>&1",
		"find " + tmpDir + " -name '*.go' 2>/dev/null",
	}

	for _, cmd := range commands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "blocked") {
			t.Errorf("command should not be blocked: %s\n  error: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_BlockDevices verifies that writes to block devices are blocked (issue #965).
func TestShellTool_BlockDevices(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	blocked := []string{
		"echo x > /dev/sda",
		"echo x > /dev/hda",
		"echo x > /dev/vda",
		"echo x > /dev/xvda",
		"echo x > /dev/nvme0n1",
		"echo x > /dev/mmcblk0",
		"echo x > /dev/loop0",
		"echo x > /dev/dm-0",
		"echo x > /dev/md0",
		"echo x > /dev/sr0",
		"echo x > /dev/nbd0",
	}

	for _, cmd := range blocked {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if !result.IsError {
			t.Errorf("expected block device write to be blocked: %s", cmd)
		}
	}
}

// TestShellTool_SafePathsInWorkspaceRestriction verifies that safe kernel pseudo-devices
// are allowed even when workspace restriction is active.
func TestShellTool_SafePathsInWorkspaceRestriction(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// These reference paths outside workspace but should be allowed via safePaths.
	commands := []string{
		"cat /dev/urandom | head -c 16 | od",
		"echo test > /dev/null",
		"dd if=/dev/zero bs=1 count=1",
	}

	for _, cmd := range commands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("safe path should not be blocked by workspace check: %s\n  error: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_ExitCodeDetails verifies that exit codes are captured with details
func TestShellTool_ExitCodeDetails(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()
	args := map[string]any{
		"action":  "run",
		"command": "sh -c 'exit 42'",
	}

	result := tool.Execute(ctx, args)

	if !result.IsError {
		t.Error("expected error for non-zero exit code")
	}

	// Should contain the exit code in the message (new format: "exited with code 42")
	if !strings.Contains(result.ForLLM, "42") {
		t.Errorf("expected exit code 42 in error message, got: %s", result.ForLLM)
	}

	// Verify the new detailed message format
	if !strings.Contains(result.ForLLM, "exited with code") {
		t.Errorf("expected 'exited with code' in message, got: %s", result.ForLLM)
	}

	// Err field is set by the exec system (may or may not be set depending on implementation)
	// The important thing is that IsError=true
	t.Logf("Exit code result: %s", result.ForLLM)
}

// TestShellTool_TimeoutWithPartialOutput verifies timeout includes partial output
func TestShellTool_TimeoutWithPartialOutput(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	tool.SetTimeout(1 * time.Second) // Give more time for echo to complete

	ctx := context.Background()
	// Use a command that outputs immediately then sleeps
	args := map[string]any{
		"action":  "run",
		"command": "echo 'partial output before timeout' && sleep 30",
	}

	result := tool.Execute(ctx, args)

	if !result.IsError {
		t.Error("expected error for timeout")
	}

	// Should mention timeout
	if !strings.Contains(result.ForLLM, "timed out") {
		t.Errorf("expected 'timed out' in message, got: %s", result.ForLLM)
	}

	// Log the result for debugging (partial output depends on shell behavior)
	t.Logf("Timeout result: %s", result.ForLLM)
}

// TestShellTool_CustomAllowPatterns verifies that custom allow patterns exempt
// commands from deny pattern checks.
func TestShellTool_CustomAllowPatterns(t *testing.T) {
	cfg := &config.Config{
		Tools: config.ToolsConfig{
			Exec: config.ExecConfig{
				EnableDenyPatterns:  true,
				CustomAllowPatterns: []string{`\bgit\s+push\s+origin\b`},
			},
		},
	}

	tool, err := NewExecToolWithConfig("", false, cfg)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// "git push origin main" should be allowed by custom allow pattern.
	result := tool.Execute(context.Background(), map[string]any{
		"command": "git push origin main",
	})
	if result.IsError && strings.Contains(result.ForLLM, "blocked") {
		t.Errorf("custom allow pattern should exempt 'git push origin main', got: %s", result.ForLLM)
	}

	// "git push upstream main" should still be blocked (does not match allow pattern).
	result = tool.Execute(context.Background(), map[string]any{
		"command": "git push upstream main",
	})
	if !result.IsError {
		t.Errorf("'git push upstream main' should still be blocked by deny pattern")
	}
}

// TestShellTool_URLsNotBlocked verifies that commands containing URLs are not
// incorrectly blocked by the workspace restriction safety guard (issue #1203).
func TestShellTool_URLsNotBlocked(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// These commands contain URLs and should NOT be blocked by workspace restriction.
	// The URL path components (e.g., "//github.com") should be recognized as URLs,
	// not as file system paths.
	commands := []string{
		"agent-browser open https://github.com",
		"curl https://api.example.com/data",
		"wget http://example.com/file",
		"browser open https://github.com/user/repo",
		"fetch ftp://ftp.example.com/file.txt",
		"git clone https://github.com/sipeed/picoclaw.git",
	}

	for _, cmd := range commands {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		cancel()
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("command with URL should not be blocked by workspace check: %s\n  error: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_FileURISandboxing verifies that file:// URIs that escape the
// workspace are still blocked, even though other URLs are allowed (issue #1254).
func TestShellTool_FileURISandboxing(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// These file:// URIs should be blocked if they reference paths outside the workspace.
	// Unlike web URLs (http://, https://, ftp://), file:// URIs can be used to escape the sandbox.
	blockedCommands := []string{
		"cat file:///etc/passwd",
		"cat file:///etc/hosts",
		"cat file:///root/.ssh/id_rsa",
	}

	for _, cmd := range blockedCommands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("file:// URI outside workspace should be blocked: %s", cmd)
		}
	}

	// These file:// URIs should be allowed if they reference paths inside the workspace.
	// Create a test file inside the temp directory
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("test content"), 0o644); err != nil {
		t.Fatalf("failed to create test file: %s", err)
	}

	allowedCommands := []string{
		"cat file://" + testFile,
	}

	for _, cmd := range allowedCommands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("file:// URI inside workspace should be allowed: %s\n  error: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_URLBypassPrevented verifies that a command cannot bypass the workspace
// sandbox by smuggling a real path after a URL that contains the same //path substring.
// e.g. "echo https://etc/passwd && cat //etc/passwd" must still be blocked.
func TestShellTool_URLBypassPrevented(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// The path //etc/passwd appears twice: once as the host part of an https URL
	// and once as a real (escaped) absolute path. The guard must block the command
	// because the second occurrence is a genuine out-of-workspace path.
	blockedCommands := []string{
		"echo https://etc/passwd && cat //etc/passwd",
		"curl https://host/file && ls //etc",
	}

	for _, cmd := range blockedCommands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("bypass attempt should be blocked: %q\n  got: %s", cmd, result.ForLLM)
		}
	}
}

// TestWindows_TildeBypassPrevented verifies that ~ (home directory) cannot be
// used to escape workspace restrictions on Windows.
func TestWindows_TildeBypassPrevented(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}

	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()

	// Tilde should be blocked when it expands outside workspace
	blockedCommands := []string{
		"ls ~",
		"ls ~/some/path",
		"cat ~/.config/file",
		// PowerShell environment variables also expand to home directory
		"dir $env:USERPROFILE",
		"ls $env:USERPROFILE",
		"cat $env:USERPROFILE\\.config\\file",
		// CMD environment variables
		`cmd /c "dir %USERPROFILE%"`,
		`cmd /c "cd %USERPROFILE% && dir"`,
		`cmd /c "type %USERPROFILE%\\.config\\file"`,
	}

	for _, cmd := range blockedCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("tilde bypass should be blocked: %q\n  got: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_PathTraversalVariants verifies that .../.../ and similar
// path traversal variants are blocked.
func TestShellTool_PathTraversalVariants(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()

	// Path traversal variants should be blocked
	blockedCommands := []string{
		"ls .../.../",
		"ls ..../..../",
		"cat .../.../../../etc/passwd",
	}

	for _, cmd := range blockedCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		if !result.IsError || !strings.Contains(result.ForLLM, "path traversal") {
			t.Errorf("path traversal variant should be blocked: %q\n  got: %s", cmd, result.ForLLM)
		}
	}

	// Legitimate commands with ... should not be blocked (if such commands exist)
	// Note: these will fail for other reasons but should not be blocked by path traversal
	allowedCommands := []string{
		"echo ...",
		"ls ...",
	}

	for _, cmd := range allowedCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		// These should not be blocked by path traversal check specifically
		if strings.Contains(result.ForLLM, "path traversal") {
			t.Errorf("legitimate command with ... should not be blocked: %q", cmd)
		}
	}
}

// TestWindows_SymlinkBypassPrevented verifies that symlinks pointing outside
// workspace are detected and blocked after resolution.
func TestWindows_SymlinkBypassPrevented(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}

	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	ctx := context.Background()

	// /tmp is outside the user workspace, should be blocked after symlink resolution
	// On Windows /tmp resolves to C:\tmp which may not exist, causing different error
	result := tool.Execute(ctx, map[string]any{"action": "run", "command": "ls /tmp"})
	if !result.IsError {
		t.Errorf("symlink bypass should be blocked: %s", result.ForLLM)
	}
}

// TestWindows_PowerShellEncodingBypass verifies that PowerShell encoding bypass techniques are blocked.
func TestWindows_PowerShellEncodingBypass(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	ctx := context.Background()

	// Commands using [Text.Encoding] to construct a command string at runtime.
	encodingBypassCommands := []string{
		// Basic byte array forms
		`[Text.Encoding]::ASCII.GetString([byte[]](0x6c,0x73,0x20,0x7e))`,
		`[Text.Encoding]::ASCII.GetString([byte[]](0x69,0x65,0x78))`,
		// System.Text.Encoding variant
		`[System.Text.Encoding]::ASCII.GetString([byte[]](0x69,0x65,0x78))`,
		// With whitespace variation
		`[System.Text.Encoding]::ASCII.GetString ([byte[]](0x69,0x65,0x78))`,
		// Variable storage form
		`$b = [byte[]](0x69,0x65,0x78); [Text.Encoding]::ASCII.GetString($b)`,
		// UTF8 variant
		`[Text.Encoding]::UTF8.GetString([byte[]](0x69,0x65,0x78))`,
		// Unicode variant
		`[Text.Encoding]::Unicode.GetString([byte[]](0x69,0x00,0x65,0x00,0x78,0x00))`,
	}

	for _, cmd := range encodingBypassCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		if !result.IsError {
			t.Errorf("expected [Text.Encoding] bypass to be blocked: %s", cmd)
		}
		if !strings.Contains(result.ForLLM, "blocked") && !strings.Contains(result.ForUser, "blocked") {
			t.Errorf("expected 'blocked' message for %s, got: %s", cmd, result.ForLLM)
		}
	}

	// Commands using PowerShell's -EncodedCommand flag (base64), including short forms.
	encodedCommands := []string{
		// Full form
		`powershell -NoProfile -NonInteractive -EncodedCommand SQBFAHIAaABlAGwAbAAvAC8A`,
		`pwsh -EncodedCommand aWV4`,
		// Short forms: -e, -ec, -enc, -en
		`pwsh -e SQBFAHIAaABlAGwAbAAvAC8A`,
		`pwsh -ec aWV4`,
		`pwsh -enc aWV4`,
		`pwsh -en aWV4`,
		`powershell -e SQBFAHIAaABlAGwAbAAvAC8A`,
		`powershell -ec aWV4`,
		`powershell -enc aWV4`,
		`powershell -en aWV4`,
	}

	for _, cmd := range encodedCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		if !result.IsError {
			t.Errorf("expected -EncodedCommand to be blocked: %s", cmd)
		}
	}

	// Unicode escape sequences that could construct malicious commands
	// Using double backslash to represent literal \u in Go string
	unicodeCommands := []string{
		`cmd /c "cd %USERPROFILE% \\u0026 dir"`,
		`powershell -Command "Write-Host \\u0049EX"`,
		`cmd /c "echo \\u0069\\u0065\\u0078"`,
	}

	for _, cmd := range unicodeCommands {
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": cmd})
		if !result.IsError {
			t.Errorf("expected Unicode escape to be blocked: %s", cmd)
		}
	}
}

func TestShellTool_Background_ReturnsImmediately(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	ctx := context.Background()
	args := map[string]any{
		"action":     "run",
		"command":    "sleep 5",
		"background": "true",
	}

	start := time.Now()
	result := tool.Execute(ctx, args)
	elapsed := time.Since(start)

	require.False(t, result.IsError, "background run should not error: %s", result.ForLLM)
	require.Less(t, elapsed, time.Second, "background run should return immediately")
	require.Contains(t, result.ForLLM, "sessionId")
}

func TestShellTool_List_Empty(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := context.Background()
	args := map[string]any{"action": "list"}

	result := tool.Execute(ctx, args)
	require.False(t, result.IsError)
	require.Contains(t, result.ForUser, "0 active sessions")
}

func TestShellTool_RunBackground_List(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 10",
		"background": "true",
	})
	require.False(t, runResult.IsError, "run should succeed: %s", runResult.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &resp)
	require.NoError(t, err)
	require.NotEmpty(t, resp.SessionID)

	time.Sleep(100 * time.Millisecond)

	listResult := tool.Execute(ctx, map[string]any{"action": "list"})
	require.False(t, listResult.IsError)

	var listResp ExecResponse
	err = json.Unmarshal([]byte(listResult.ForLLM), &listResp)
	require.NoError(t, err)
	require.Len(t, listResp.Sessions, 1)
	require.Equal(t, resp.SessionID, listResp.Sessions[0].ID)

	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)
}

func TestShellTool_Read_Output(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "echo hello",
		"background": "true",
	})
	require.False(t, runResult.IsError)

	var resp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &resp)
	require.NoError(t, err)

	time.Sleep(200 * time.Millisecond)

	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": resp.SessionID,
	})

	if !readResult.IsError {
		var readResp ExecResponse
		err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
		require.NoError(t, err)
	}
}

func TestShellTool_Kill(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 100",
		"background": "true",
	})
	require.False(t, runResult.IsError)

	var resp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &resp)
	require.NoError(t, err)

	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)

	time.Sleep(100 * time.Millisecond)

	listResult := tool.Execute(ctx, map[string]any{"action": "list"})
	var listResp ExecResponse
	err = json.Unmarshal([]byte(listResult.ForLLM), &listResp)
	require.NoError(t, err)
	require.Len(t, listResp.Sessions, 0)
}

func TestShellTool_PTY_AllowedCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Test that PTY is allowed for non-interpreter commands
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "cat",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, result.IsError, "PTY with cat should succeed: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "sessionId")

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)
	require.NotEmpty(t, resp.SessionID)

	// Clean up
	tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
}

func TestShellTool_PTY_WriteRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a PTY session with a command that waits for input
	// Using 'cat' which will wait for stdin
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "cat",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, result.IsError, "PTY run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Write some input to cat
	writeResult := tool.Execute(ctx, map[string]any{
		"action":    "write",
		"sessionId": resp.SessionID,
		"data":      "hello\n",
	})
	require.False(t, writeResult.IsError, "write should succeed: %s", writeResult.ForLLM)

	// Give cat time to process and output
	time.Sleep(200 * time.Millisecond)

	// Read the output
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": resp.SessionID,
	})

	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)

	var readResp ExecResponse
	err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
	require.NoError(t, err)
	// PTY output should contain "hello"
	require.Contains(t, readResp.Output, "hello")

	// Clean up
	tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
}

func TestShellTool_PTY_Poll(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a PTY session with a long-running command
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 2",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, result.IsError, "PTY run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Poll should show running
	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.False(t, pollResult.IsError, "poll should succeed: %s", pollResult.ForLLM)

	var pollResp ExecResponse
	err = json.Unmarshal([]byte(pollResult.ForLLM), &pollResp)
	require.NoError(t, err)
	require.Equal(t, "running", pollResp.Status)

	// Wait for sleep to complete
	time.Sleep(2500 * time.Millisecond)

	// Poll should show done
	pollResult = tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.False(t, pollResult.IsError)

	err = json.Unmarshal([]byte(pollResult.ForLLM), &pollResp)
	require.NoError(t, err)
	require.Equal(t, "done", pollResp.Status)
}

func TestShellTool_PTY_Kill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a PTY session with a long-running command
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 10",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, result.IsError, "PTY run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Kill the session
	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)

	// Verify kill response shows done status
	var killResp ExecResponse
	err = json.Unmarshal([]byte(killResult.ForLLM), &killResp)
	require.NoError(t, err)
	require.Equal(t, "done", killResp.Status)

	// Poll should return error since session is removed after kill
	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	// Session is removed after kill, so poll returns error with "session not found"
	require.True(t, pollResult.IsError, "poll should error after kill (session removed)")
	require.Contains(t, pollResult.ForLLM, "session not found")
}

func TestShellTool_Write_Read_NonPTY(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a background process that reads from stdin and outputs it
	// Using 'cat' which echoes stdin to stdout
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "cat",
		"pty":        false,
		"background": "true",
	})
	require.False(t, result.IsError, "run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Write some input to cat
	writeResult := tool.Execute(ctx, map[string]any{
		"action":    "write",
		"sessionId": resp.SessionID,
		"data":      "hello world\n",
	})
	require.False(t, writeResult.IsError, "write should succeed: %s", writeResult.ForLLM)

	// Give cat time to process and output
	time.Sleep(200 * time.Millisecond)

	// Read the output
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": resp.SessionID,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)

	var readResp ExecResponse
	err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
	require.NoError(t, err)
	require.Contains(t, readResp.Output, "hello world")

	// Clean up
	tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
}

func TestShellTool_Read_NonPTY_Running(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a long-running process that produces output over time
	// Using sh -c with sleep at the end so process doesn't exit immediately
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sh -c 'echo line1; sleep 0.5; echo line2; sleep 0.5; echo line3; sleep 10'",
		"pty":        false,
		"background": "true",
	})
	require.False(t, result.IsError, "run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Give time for first outputs to be produced
	time.Sleep(300 * time.Millisecond)

	// Read output while process is running
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": resp.SessionID,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)

	var readResp ExecResponse
	err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
	require.NoError(t, err)
	// Should have at least line1
	require.Contains(t, readResp.Output, "line1")

	// Wait for line3 to be produced (line1=0s, line2=0.5s, line3=1s, then sleep 10)
	time.Sleep(1200 * time.Millisecond)

	// Read again - should have line3 as well
	readResult = tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": resp.SessionID,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)

	err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
	require.NoError(t, err)
	require.Contains(t, readResp.Output, "line3")

	// Clean up
	tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
}

func TestShellTool_ProcessGroupKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Process group kill not supported on Windows")
	}

	// Note: Testing process group kill with PTY is tricky because the command
	// must be run through an interpreter (sh, bash) which is blocked for PTY.
	// Instead, we test with non-PTY mode which also uses Setsid for background processes.

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a shell that spawns child processes (non-PTY mode)
	// The sh -c command creates child sleep processes
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sh -c 'sleep 30 & sleep 30 & wait'",
		"pty":        false,
		"background": "true",
	})
	require.False(t, result.IsError, "run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Give time for child processes to spawn
	time.Sleep(500 * time.Millisecond)

	// Kill the session - should kill the entire process group
	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)

	// Verify kill response shows done status
	var killResp ExecResponse
	err = json.Unmarshal([]byte(killResult.ForLLM), &killResp)
	require.NoError(t, err)
	require.Equal(t, "done", killResp.Status)

	// Poll should return error since session is removed after kill
	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.True(t, pollResult.IsError, "poll should error after kill (session removed)")
	require.Contains(t, pollResult.ForLLM, "session not found")
}

func TestShellTool_PTY_ProcessGroupKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY process group kill not supported on Windows")
	}

	// This test binary creates 4 child sleep processes and waits for signals.
	// It's not an interpreter, so it's allowed with PTY mode.
	// The binary is created in /tmp/test_pgroup.c and compiled as part of test setup.
	testBinary := "/tmp/test_pgroup"
	if _, err := os.Stat(testBinary); os.IsNotExist(err) {
		t.Skip("Test binary /tmp/test_pgroup not found - run: gcc -o /tmp/test_pgroup /tmp/test_pgroup.c")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start the test binary with PTY mode
	// It forks 4 child sleep processes and waits for signals
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    testBinary,
		"pty":        "true",
		"background": "true",
	})
	require.False(t, result.IsError, "run should succeed: %s", result.ForLLM)

	var resp ExecResponse
	err = json.Unmarshal([]byte(result.ForLLM), &resp)
	require.NoError(t, err)

	// Give time for child processes to spawn
	time.Sleep(500 * time.Millisecond)

	// Kill the session - should kill the entire process group
	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": resp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)

	// Verify kill response shows done status
	var killResp ExecResponse
	err = json.Unmarshal([]byte(killResult.ForLLM), &killResp)
	require.NoError(t, err)
	require.Equal(t, "done", killResp.Status)

	// Poll should return error since session is removed after kill
	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.True(t, pollResult.IsError, "poll should error after kill (session removed)")
	require.Contains(t, pollResult.ForLLM, "session not found")
}

func TestShellTool_PTY_Background_Read(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a fast command with PTY + background mode
	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "echo hello",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, runResult.IsError, "run should succeed: %s", runResult.ForLLM)

	var runResp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &runResp)
	require.NoError(t, err)
	require.NotEmpty(t, runResp.SessionID)
	require.Equal(t, "running", runResp.Status)

	// Wait for command to complete
	time.Sleep(500 * time.Millisecond)

	// Read output - this is the key test: PTY + background mode should preserve output
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": runResp.SessionID,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)
	require.Contains(t, readResult.ForLLM, "hello", "output should contain 'hello'")
}

func TestShellTool_PTY_Background_ReadNoBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	// Start a long-running command with PTY + background mode
	// This command produces no output, just sleeps
	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 10",
		"pty":        "true",
		"background": "true",
	})
	require.False(t, runResult.IsError, "run should succeed: %s", runResult.ForLLM)

	var runResp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &runResp)
	require.NoError(t, err)
	require.NotEmpty(t, runResp.SessionID)

	// Read immediately - should NOT block even though process is running and has no output
	// This tests that Read() returns quickly (within 1 second) instead of blocking for 10 seconds
	start := time.Now()
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": runResp.SessionID,
	})
	elapsed := time.Since(start)

	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)
	require.Less(t, elapsed.Seconds(), 1.0, "read should not block, should return within 1 second")

	// Kill the session to clean up
	killResult := tool.Execute(ctx, map[string]any{
		"action":    "kill",
		"sessionId": runResp.SessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)
}

func TestShellTool_Poll_Status(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")

	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 1",
		"background": "true",
	})
	require.False(t, runResult.IsError)

	var resp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &resp)
	require.NoError(t, err)

	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.False(t, pollResult.IsError)

	var pollResp ExecResponse
	err = json.Unmarshal([]byte(pollResult.ForLLM), &pollResp)
	require.NoError(t, err)
	require.Equal(t, "running", pollResp.Status)

	time.Sleep(1200 * time.Millisecond)

	pollResult = tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": resp.SessionID,
	})
	require.False(t, pollResult.IsError)

	err = json.Unmarshal([]byte(pollResult.ForLLM), &pollResp)
	require.NoError(t, err)
	require.Equal(t, "done", pollResp.Status)
}

func TestShellTool_Action_Run_Sync(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	ctx := context.Background()

	result := tool.Execute(ctx, map[string]any{
		"action":  "run",
		"command": "echo hello",
	})

	require.False(t, result.IsError)
	require.Contains(t, result.ForLLM, "hello")
}

// TestShellTool_Background_ReadAfterExit verifies that we can read
// buffered output even after the background process has exited.
func TestShellTool_Background_ReadAfterExit(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)

	ctx := context.Background()

	// Start a background command that produces output and exits quickly
	runResult := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "echo hello && sleep 1 && echo world",
		"background": "true",
	})
	require.False(t, runResult.IsError, "run should succeed: %s", runResult.ForUser)

	// Parse session ID from response
	var resp ExecResponse
	err = json.Unmarshal([]byte(runResult.ForLLM), &resp)
	require.NoError(t, err)
	require.NotEmpty(t, resp.SessionID)
	sessionID := resp.SessionID

	// Wait for process to exit (sleep 1 + some buffer)
	time.Sleep(1500 * time.Millisecond)

	// Poll to verify process is done
	pollResult := tool.Execute(ctx, map[string]any{
		"action":    "poll",
		"sessionId": sessionID,
	})
	require.False(t, pollResult.IsError, "poll should succeed: %s", pollResult.ForLLM)
	var pollResp ExecResponse
	err = json.Unmarshal([]byte(pollResult.ForLLM), &pollResp)
	require.NoError(t, err)
	require.Equal(t, "done", pollResp.Status, "process should be done")

	// Try to read output AFTER process has exited
	readResult := tool.Execute(ctx, map[string]any{
		"action":    "read",
		"sessionId": sessionID,
	})
	require.False(t, readResult.IsError, "read should succeed after exit: %s", readResult.ForLLM)

	var readResp ExecResponse
	err = json.Unmarshal([]byte(readResult.ForLLM), &readResp)
	require.NoError(t, err)

	// Output should contain both "hello" and "world"
	require.Contains(t, readResp.Output, "hello", "should contain hello")
	require.Contains(t, readResp.Output, "world", "should contain world after sleep")
}

func TestSendKeys_CtrlC(t *testing.T) {
	// Note: Ctrl-C as a signal requires sending SIGINT to the process group,
	// which requires elevated privileges. Writing "\x03" to PTY passes the byte
	// to the process but doesn't generate SIGINT for processes that don't read stdin.
	// For interrupting processes, use the kill action instead.
	t.Skip("Ctrl-C as signal not supported - use kill action for interruption")
}

func TestEncodeKeyToken(t *testing.T) {
	tests := []struct {
		token    string
		expected string
		hasError bool
	}{
		// Named keys
		{"enter", "\r", false},
		{"return", "\r", false},
		{"tab", "\t", false},
		{"escape", "\x1b", false},
		{"esc", "\x1b", false},
		{"backspace", "\x7f", false},
		{"up", "\x1b[A", false},
		{"down", "\x1b[B", false},
		{"left", "\x1b[D", false},
		{"right", "\x1b[C", false},
		{"home", "\x1b[1~", false},
		{"end", "\x1b[4~", false},
		{"pageup", "\x1b[5~", false},
		{"pagedown", "\x1b[6~", false},
		{"delete", "\x1b[3~", false},
		{"f1", "\x1bOP", false},
		{"f12", "\x1b[24~", false},

		// Ctrl keys
		{"ctrl-c", "\x03", false},
		{"ctrl-d", "\x04", false},
		{"ctrl-a", "\x01", false},
		{"ctrl-z", "\x1a", false},
		{"c-c", "\x03", false},
		{"c-d", "\x04", false},

		// Alt keys
		{"alt-x", "\x1bx", false},
		{"m-x", "\x1bx", false},

		// Case insensitive tests
		{"ENTER", "\r", false},
		{"TAB", "\t", false},
		{"CTRL-C", "\x03", false},
		{"Ctrl-D", "\x04", false},
		{"ALT-X", "\x1bx", false},
		{"M-X", "\x1bx", false},
		{"UP", "\x1b[A", false},
		{"DOWN", "\x1b[B", false},

		// Unknown keys should return error (use write action for text input)
		{"unknown-key", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.token, func(t *testing.T) {
			result, err := encodeKeyToken(tt.token, PtyKeyModeCSI)
			if tt.hasError {
				require.Error(t, err, "expected error for %s", tt.token)
			} else {
				require.NoError(t, err, "unexpected error for %s", tt.token)
				require.Equal(t, tt.expected, result, "wrong encoding for %s", tt.token)
			}
		})
	}
}

// TestDetectPtyKeyMode tests smkx/rmkx detection in PTY output
func TestDetectPtyKeyMode(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		expected PtyKeyMode
	}{
		{"no toggle", "hello world", PtyKeyModeNotFound},
		{"smkx only", "\x1b[?1h\x1b=", PtyKeyModeSS3},
		{"rmkx only", "\x1b[?1l\x1b>", PtyKeyModeCSI},
		{"both smkx first", "\x1b[?1h\x1b=...\x1b[?1l\x1b>", PtyKeyModeCSI},
		{"both rmkx first", "\x1b[?1l\x1b>...\x1b[?1h\x1b=", PtyKeyModeSS3},
		{"multiple toggles smkx last", "\x1b[?1h\x1b=...\x1b[?1l\x1b>...\x1b[?1h\x1b=", PtyKeyModeSS3},
		{"multiple toggles rmkx last", "\x1b[?1l\x1b>...\x1b[?1h\x1b=...\x1b[?1l\x1b>", PtyKeyModeCSI},
		{"partial smkx", "\x1b[?1h", PtyKeyModeSS3},
		{"partial rmkx", "\x1b[?1l", PtyKeyModeCSI},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := detectPtyKeyMode(tt.raw)
			require.Equal(t, tt.expected, result, "wrong mode for %s", tt.name)
		})
	}
}

func TestEncodeKeyTokenWithPtyKeyMode(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		mode     PtyKeyMode
		expected string
		hasError bool
	}{
		// CSI mode
		{"up csi", "up", PtyKeyModeCSI, "\x1b[A", false},
		{"down csi", "down", PtyKeyModeCSI, "\x1b[B", false},
		{"left csi", "left", PtyKeyModeCSI, "\x1b[D", false},
		{"right csi", "right", PtyKeyModeCSI, "\x1b[C", false},

		// SS3 mode
		{"up ss3", "up", PtyKeyModeSS3, "\x1bOA", false},
		{"down ss3", "down", PtyKeyModeSS3, "\x1bOB", false},
		{"left ss3", "left", PtyKeyModeSS3, "\x1bOD", false},
		{"right ss3", "right", PtyKeyModeSS3, "\x1bOC", false},
		{"home ss3", "home", PtyKeyModeSS3, "\x1bOH", false},
		{"end ss3", "end", PtyKeyModeSS3, "\x1bOF", false},

		// Other keys unaffected by mode
		{"enter ss3", "enter", PtyKeyModeSS3, "\r", false},
		{"tab ss3", "tab", PtyKeyModeSS3, "\t", false},
		{"ctrl-c ss3", "ctrl-c", PtyKeyModeSS3, "\x03", false},

		// NotFound behaves like CSI
		{"up notfound", "up", PtyKeyModeNotFound, "\x1b[A", false},
		{"down notfound", "down", PtyKeyModeNotFound, "\x1b[B", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := encodeKeyToken(tt.token, tt.mode)
			if tt.hasError {
				require.Error(t, err, "expected error for %s", tt.name)
			} else {
				require.NoError(t, err, "unexpected error for %s", tt.name)
				require.Equal(t, tt.expected, result, "wrong encoding for %s", tt.name)
			}
		})
	}
}

// TestShellTool_SchemelessURLDetection verifies that the scheme-less URL
// detection logic in guardCommand correctly identifies web URL path components
// (e.g., "//github.com" captured by the regex after "https:") and exempts them
// from workspace sandbox checks. It also confirms that paths NOT preceded by a
// recognized web scheme are still blocked.
func TestShellTool_SchemelessURLDetection(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// Each of the 7 recognized web schemes should have its path component
	// exempted from workspace boundary checks.
	allowedCommands := []string{
		"echo https://github.com",
		"echo http://example.com",
		"echo ftp://ftp.example.com",
		"echo ftps://secure.example.com",
		"echo sftp://sftp.example.com",
		"echo ssh://git@github.com",
		"echo git://github.com",
	}

	for _, cmd := range allowedCommands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("command with recognized web scheme should not be blocked: %s\n  error: %s", cmd, result.ForLLM)
		}
	}

	// Multiple URLs with different schemes in a single command should all be exempt.
	multiURLCommands := []string{
		"echo https://github.com && curl http://example.com",
		"wget ftp://a.com; curl https://b.com",
	}

	for _, cmd := range multiURLCommands {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("command with multiple web URLs should not be blocked: %s\n  error: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_HeredocHTMLBodyAllowed verifies that writing HTML/CSS via a
// quoted heredoc is not tripped by markup that looks path-ish (/*, </style>,
// />), while a real escaping path outside the heredoc still blocks.
// (seucaranguejo fork — reduces friction writing artifacts/index.html.)
func TestShellTool_HeredocHTMLBodyAllowed(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}
	html := "cat > artifacts/index.html << 'HTMLEOF'\n" +
		"<style>\n/* comment */\nnav { position: fixed; }\n.x { background: radial-gradient(circle, rgba(1,2,3,.08) 0%, transparent 70%); }\n</style>\n" +
		"<link href=\"https://fonts.googleapis.com/css2?family=Inter\" rel=\"stylesheet\" />\n" +
		"HTMLEOF"
	result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": html})
	if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
		t.Errorf("heredoc HTML body should not trip the workspace guard, got: %s", result.ForLLM)
	}
}

// TestShellTool_HeredocDoesNotHideEscapingRedirect verifies the heredoc strip
// doesn't blind the guard to a real escaping path on the command line.
func TestShellTool_HeredocDoesNotHideEscapingRedirect(t *testing.T) {
	tmpDir := t.TempDir()
	tool, err := NewExecTool(tmpDir, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}
	cmd := "cat > /etc/evil.html << 'EOF'\n<p>hi</p>\nEOF"
	result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
	if !result.IsError || !strings.Contains(result.ForLLM, "path outside working dir") {
		t.Errorf("escaping redirect target must still block, got: %s", result.ForLLM)
	}
}

func TestShellTool_CustomAllowDoesNotBypassDenyPatterns(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.CustomAllowPatterns = []string{`^jq\b`}
	cfg.Tools.Exec.CustomDenyPatterns = []string{`\$env\b`, `(^|[^.$a-z0-9_])env([^a-z0-9_]|$)`}

	tool, err := NewExecToolWithConfig(t.TempDir(), false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}

	got := tool.guardCommand(`jq -n '$ENV.PICOCLAW_VARIANT_CANARY'`, t.TempDir())
	if !strings.Contains(got, "dangerous pattern detected") {
		t.Fatalf("custom allow should not bypass deny patterns, got: %q", got)
	}
}

func TestShellTool_CustomAllowStillPermitsSafeMatch(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.CustomAllowPatterns = []string{`^jq\b`}
	cfg.Tools.Exec.CustomDenyPatterns = []string{`\$env\b`, `(^|[^.$a-z0-9_])env([^a-z0-9_]|$)`}

	tool, err := NewExecToolWithConfig(t.TempDir(), false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}

	got := tool.guardCommand(`jq -n '"ok"'`, t.TempDir())
	if got != "" {
		t.Fatalf("safe custom-allowed command should pass guard, got: %q", got)
	}
}

// TestShellTool_InlineCodeNotBlockedByFootgunWords verifies that destructive
// command WORDS (format, reboot, mkfs) appearing inside inline interpreter code
// — heredocs and quoted `-c`/`-e` strings — do NOT trip the built-in footgun
// deny patterns. Inline code is equivalent to writing a script file and running
// it (always allowed), so blocking it is pure friction. (seucaranguejo fork)
func TestShellTool_InlineCodeNotBlockedByFootgunWords(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	tool, err := NewExecToolWithConfig(t.TempDir(), false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	ws := t.TempDir()

	cases := []string{
		`python3 -c "print('{}'.format(42)); x = 'reboot the ui'"`,
		"python3 << 'PYEOF'\nx = '{}'.format(1)\n# format the output nicely\nPYEOF",
		`node -e "console.log('mkfs is just plain text here')"`,
	}
	for _, cmd := range cases {
		if got := tool.guardCommand(cmd, ws); got != "" {
			t.Errorf("inline code with a benign deny-word should pass guard, got %q for: %s", got, cmd)
		}
	}
}

// TestShellTool_BareFootgunCommandsStillBlocked verifies unquoted, real
// destructive commands are still caught after the inline-code carve-out.
func TestShellTool_BareFootgunCommandsStillBlocked(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	tool, err := NewExecToolWithConfig(t.TempDir(), false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}
	ws := t.TempDir()

	cases := []string{
		"mkfs /dev/sda",
		"dd if=/dev/zero of=/dev/sda",
		"echo done; reboot",
	}
	for _, cmd := range cases {
		if got := tool.guardCommand(cmd, ws); !strings.Contains(got, "dangerous pattern detected") {
			t.Errorf("bare destructive command should be blocked, got %q for: %s", got, cmd)
		}
	}
}

func TestStripQuotedBodies(t *testing.T) {
	cases := []struct{ in, want string }{
		{`a 'bcd' e`, `a '   ' e`},
		{`a "bc" d`, `a "  " d`},
		{`x "a\"b" y`, `x "    " y`}, // escaped quote stays inside the string
		{`echo 'reboot' now`, `echo '      ' now`},
		{`no quotes here`, `no quotes here`},
	}
	for _, c := range cases {
		if got := stripQuotedBodies(c.in); got != c.want {
			t.Errorf("stripQuotedBodies(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestShellTool_CustomAllowDoesNotBecomeStrictAllowlist(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.CustomAllowPatterns = []string{`^jq\b`}
	cfg.Tools.Exec.CustomDenyPatterns = []string{`\$env\b`, `(^|[^.$a-z0-9_])env([^a-z0-9_]|$)`}

	tool, err := NewExecToolWithConfig(t.TempDir(), false, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error: %v", err)
	}

	got := tool.guardCommand("ls", t.TempDir())
	if got != "" {
		t.Fatalf("custom allow patterns should not become a strict allowlist, got: %q", got)
	}
}

// exec called with only {"command": ...} implies action=run — models omit
// the action often enough (19x in 48h of prod logs) that rejecting it just
// wastes an agent iteration.
func TestShellTool_CommandImpliesRunAction(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{
		"command": "echo implied-run",
	})
	if result.IsError {
		t.Fatalf("expected implied run to execute, got error: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "implied-run") {
		t.Errorf("output = %q, want echoed text", result.ForLLM)
	}
}

func TestShellTool_NoActionNoCommandStillErrors(t *testing.T) {
	tool, err := NewExecTool("", false)
	if err != nil {
		t.Errorf("unable to configure exec tool: %s", err)
	}

	result := tool.Execute(context.Background(), map[string]any{})
	if !result.IsError {
		t.Error("expected error when neither action nor command is given")
	}
}

// TestShellTool_InlineCodeNotScannedAsPaths: código passado a um interpretador
// entre aspas é DADO, não referência de arquivo. O caso que motivou: `w // 2` —
// divisão inteira, como se centraliza uma imagem — era lido como caminho
// absoluto `//`, que resolve para `/` e cai fora de qualquer workspace. Isso
// derrubava quase todo script de Pillow, e `node -e` com comentário `//` morria
// igual. (seucaranguejo fork)
func TestShellTool_InlineCodeNotScannedAsPaths(t *testing.T) {
	workspace := t.TempDir()
	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	allowed := []string{
		`python3 -c "cx = w // 2"`,
		`python3 -c "img = Image.open('uploads/f.png'); cx, cy = w // 2, h // 2"`,
		`node -e "// center it
const c = w / 2"`,
		`python3 -c "print('a//b')"`,
	}
	for _, cmd := range allowed {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if result.IsError && strings.Contains(result.ForLLM, "path outside working dir") {
			t.Errorf("inline code should not be scanned as paths: %q\n  error: %s", cmd, result.ForLLM)
		}
	}

	// O que continua barrado: caminho passado como ARGUMENTO de verdade fica
	// fora das aspas, e é isso que o guard existe para pegar.
	blocked := []string{
		`python3 /root/secrets.py`,
		`cat /root/.ssh/id_rsa`,
		`cp ../../outside.txt .`,
	}
	for _, cmd := range blocked {
		result := tool.Execute(context.Background(), map[string]any{"action": "run", "command": cmd})
		if !result.IsError {
			t.Errorf("path outside the workspace should stay blocked: %q\n  got: %s", cmd, result.ForLLM)
		}
	}
}

// TestShellTool_TildeIsExpandedNotTreatedAsRoot: `~/x` era lido como `/x` — um
// caminho na RAIZ — então `ls ~/.config` reprovava sempre. Expandir para o HOME
// faz o guard julgar o caminho que o shell usaria. (seucaranguejo fork)
func TestShellTool_TildeIsExpandedNotTreatedAsRoot(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("sem HOME neste ambiente")
	}
	workspace := filepath.Join(home, "ws-tilde-test")
	if mkErr := os.MkdirAll(workspace, 0o755); mkErr != nil {
		t.Skipf("não deu para criar workspace sob o HOME: %v", mkErr)
	}
	defer os.RemoveAll(workspace)

	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	// Dentro do workspace, escrito com til: tem que passar.
	if got := tool.guardCommand("cat ~/ws-tilde-test/a.txt", workspace); got != "" {
		t.Errorf("caminho do workspace escrito com ~ foi bloqueado: %s", got)
	}
	// Fora do workspace continua sendo julgado como fora — pelo motivo CERTO.
	if got := tool.guardCommand("cat ~/.ssh/id_rsa", workspace); got == "" {
		t.Error("~/.ssh fora do workspace devia continuar bloqueado")
	}
}

// TestShellTool_BareDoubleSlashIsNotAPath: `//` fora de aspas é operador
// (divisão inteira, comentário), não caminho — como caminho ele limpa para a
// raiz e reprova qualquer workspace. (seucaranguejo fork)
func TestShellTool_BareDoubleSlashIsNotAPath(t *testing.T) {
	workspace := t.TempDir()
	tool := &ExecTool{restrictToWorkspace: true}

	for _, cmd := range []string{
		`echo ok  # divide // por dois`,
		`awk '{print $1}' file  # usa // como separador`,
	} {
		if got := tool.guardCommand(cmd, workspace); got != "" {
			t.Errorf("`//` solto não é caminho: %q\n  got: %s", cmd, got)
		}
	}
}

// TestShellTool_BulkDeleteOfPersistedDirsBlocked: no seucaranguejo o workspace
// é EFS — sessions/ é o histórico da conversa e artifacts/ são os entregáveis.
// Apagar em massa é perda permanente, não um pod descartável.
func TestShellTool_BulkDeleteOfPersistedDirsBlocked(t *testing.T) {
	workspace := t.TempDir()
	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	blocked := []string{
		"rm -rf sessions/",
		"rm -rf ./memory",
		"rm -fr artifacts",
		"rm -rf " + workspace + "/artifacts",
		"find sessions -delete",
		"find memory/ -name '*.md' -exec rm {} ;",
		"rm -rf /",
	}
	for _, cmd := range blocked {
		if got := tool.guardCommand(cmd, workspace); got == "" {
			t.Errorf("destruição do que persiste devia ser bloqueada: %q", cmd)
		}
	}

	// O trabalho normal não pode virar refém da regra.
	allowed := []string{
		"rm artifacts/rascunho.png",
		"rm -f artifacts/velho.pdf",
		"rm -rf tmp/build",
		"rm -rf node_modules",
		"find artifacts -name '*.png' | head",
		"ls -la sessions/",
	}
	for _, cmd := range allowed {
		if got := tool.guardCommand(cmd, workspace); got != "" {
			t.Errorf("trabalho normal foi bloqueado: %q\n  got: %s", cmd, got)
		}
	}
}

// TestShellTool_SessionLocksBlocked: sessions/.locks guarda os arquivos de lock
// por sessão; o exec não toca nele, nem para ler escrita nem para apagar.
func TestShellTool_SessionLocksBlocked(t *testing.T) {
	workspace := t.TempDir()
	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	blocked := []string{
		"rm sessions/.locks/x.lock",
		"echo > ./sessions/.locks/x.lock",
		"mv sessions/.locks /tmp/x",
		"cp y sessions/.locks/x.lock",
		"cat " + workspace + "/sessions/.locks/x.lock",
		`rm -rf "sessions/.locks"`,
		"rm 'sessions/.locks/x.lock'",
		`rm "$WS/sessions/.locks/x"`,
	}
	for _, cmd := range blocked {
		if got := tool.guardCommand(cmd, workspace); got == "" {
			t.Errorf("sessions/.locks devia ser bloqueado: %q", cmd)
		}
	}

	allowed := []string{
		"ls sessions",
		"cat sessions/x.meta.json",
		"grep -r foo sessions",
		"ls sessions/.lockshelf",
		"ls sessions/.locksmith",
	}
	for _, cmd := range allowed {
		if got := tool.guardCommand(cmd, workspace); got != "" {
			t.Errorf("trabalho normal foi bloqueado: %q\n  got: %s", cmd, got)
		}
	}
}

// TestShellTool_SessionFilesBlocked: sessions/ holds each conversation's files.
// An exec rm of a .jsonl.public locked a conversation for good (MST-1275), so
// rm, mv and truncate on the store's files are refused in every configuration;
// reading them stays free.
func TestShellTool_SessionFilesBlocked(t *testing.T) {
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]*ExecTool{}
	for _, restrict := range []bool{true, false} {
		tool, toolErr := NewExecTool(workspace, restrict)
		if toolErr != nil {
			t.Fatal(toolErr)
		}
		tools["restrict="+strconv.FormatBool(restrict)] = tool
	}
	for _, deny := range []bool{true, false} {
		cfg := &config.Config{}
		cfg.Tools.Exec.EnableDenyPatterns = deny
		tool, toolErr := NewExecToolWithConfig(workspace, false, cfg)
		if toolErr != nil {
			t.Fatal(toolErr)
		}
		tools["deny="+strconv.FormatBool(deny)] = tool
	}

	blocked := []string{
		"rm -f sessions/*.public",
		"rm -f sessions/*.public.index",
		"rm -f ./sessions/*.public",
		"rm -f " + workspace + "/sessions/*.public",
		"cd sessions && rm -f *.public",
		"rm -f sessions/*",
		"rm -f sessions/sk_v1_*",
		"rm -rf sessions",
		"rm sessions/sk_v1_abc.jsonl.commit.decision",
		"rm sessions/sk_v1_abc.jsonl.content-preimage.1",
		"rm sessions/sk_v1_abc.jsonl.read-recovery",
		"rm sessions/sk_v1_abc.jsonl.public.index.prepare",
		"rm sessions/.pc-history-x",
		"rm sessions/.tmp-x",
		"mv sessions/sk_v1_abc.meta.json backups/",
		"mv sessions/sk_v1_abc.jsonl sessions/sk_v1_abc.jsonl.bak",
		"mv backups/x sessions/sk_v1_abc.jsonl",
		"truncate -s 0 sessions/sk_v1_abc.jsonl",
		"truncate -s 0 sessions/sk_v1_abc.jsonl.commit.json",
		// Any name directly in sessions/ is the runtime's, so a glob needs no probing.
		"rm sessions/notes.txt",
		"rm sessions/[s]*",
		"rm -f sessions/sk_v1_abc.jsonl.pub*",
		"unlink sessions/sk_v1_abc.jsonl.public",
		"command rm -f sessions/sk_v1_abc.jsonl.public",
		// A keyword or a wrapper's options before the program.
		"for f in a b; do rm sessions/$f.jsonl.public; done",
		"if true; then rm sessions/sk_v1_abc.jsonl; fi",
		"if rm sessions/sk_v1_abc.jsonl; then echo ok; fi",
		"{ rm sessions/sk_v1_abc.jsonl; }",
		"! rm sessions/sk_v1_abc.jsonl",
		"sudo -u root rm sessions/sk_v1_abc.jsonl",
		"env -i rm sessions/sk_v1_abc.jsonl",
		"env -u HOME rm sessions/sk_v1_abc.jsonl",
		"command -p rm sessions/sk_v1_abc.jsonl",
		"sleep 1 & rm sessions/sk_v1_abc.jsonl",
		// What runs when the cd fails runs where the shell stayed.
		"cd tmp/proj && ls || rm -f sessions/sk_v1_abc.jsonl",
		"cd tmp/proj; rm -f sessions/sk_v1_abc.jsonl",
		// A later cd is not followed.
		"cd tmp/proj && ls && cd ../.. && rm -f sessions/sk_v1_abc.jsonl",
	}
	// Bulk deletes of other directories keep the persisted-directory message.
	elsewhere := []string{
		"rm -rf memory/sessions",
		"rm -rf sessions_old/memory",
		"rm -rf tmp/sessions",
	}
	allowed := []string{
		"ls sessions",
		"ls -la sessions/*.public*",
		"cat sessions/sk_v1_abc.meta.json",
		"grep -r foo sessions",
		"wc -l sessions/*.jsonl",
		"head sessions/sk_v1_abc.jsonl",
		"cp sessions/sk_v1_abc.jsonl backups/x.jsonl",
		"rm -f notes.txt",
		"rm -f tmp/*.public",
		"mv notes.txt memory/notes.txt",
		// sessions/ under tmp/proj is not the workspace's.
		"cd tmp/proj && rm -f sessions/out.jsonl",
	}
	for name, tool := range tools {
		for _, cmd := range blocked {
			got := tool.guardCommand(cmd, workspace)
			if !strings.Contains(got, "sessions/") || !strings.Contains(got, "app") {
				t.Errorf("%s: %q must be refused with the sessions/ message, got %q", name, cmd, got)
			}
		}
		for _, cmd := range allowed {
			if got := tool.guardCommand(cmd, workspace); got != "" {
				t.Errorf("%s: %q must stay allowed, got %q", name, cmd, got)
			}
		}
		for _, cmd := range elsewhere {
			if got := tool.guardCommand(cmd, workspace); got == "" || strings.Contains(got, "app") {
				t.Errorf("%s: %q must be refused with the persisted-directory message, got %q", name, cmd, got)
			}
		}
		const persisted = "Command blocked by safety guard (bulk delete of a persisted " +
			"workspace directory: sessions/, memory/, artifacts/, loops/, state/, " +
			"cron/, uploads/ and scripts/ survive restarts and are the user's data. " +
			"Delete specific files instead, or move them to tmp/.)"
		if got := tool.guardCommand("rm -rf memory", workspace); got != persisted {
			t.Errorf("%s: rm -rf memory changed its message: %q", name, got)
		}
	}
}

// TestShellTool_DeletingWholeWorkspaceBlocked: apagar a RAIZ do workspace é o
// pior caso — no seucaranguejo ela é EFS e guarda histórico, memória e
// entregáveis. `rm -rf .` e `rm -rf *` só são catastróficos por causa de onde
// rodam, então a checagem precisa do cwd resolvido, não de regex estático.
func TestShellTool_DeletingWholeWorkspaceBlocked(t *testing.T) {
	// EvalSymlinks no temp dir: no macOS ele é /var/... -> /private/var/..., e o
	// scanner resolve symlink no CAMINHO mas não no cwd, e reprova qualquer
	// caminho absoluto. É o mesmo motivo de 3 testes desta suíte falharem só no
	// macOS; aqui não queremos medir isso.
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if mkErr := os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); mkErr != nil {
		t.Fatal(mkErr)
	}
	tool, err := NewExecTool(workspace, true)
	if err != nil {
		t.Fatalf("unable to configure exec tool: %s", err)
	}

	blocked := []string{
		"rm -rf .",
		"rm -rf ./",
		"rm -rf *",
		"rm -rf " + workspace,
		"rm -fr " + workspace,
		"rm -r -f " + workspace,
	}
	for _, cmd := range blocked {
		if got := tool.guardCommand(cmd, workspace); got == "" {
			t.Errorf("apagar o workspace inteiro devia ser bloqueado: %q", cmd)
		}
	}

	// Subdiretório efêmero e arquivo solto continuam livres.
	allowed := []string{
		"rm -rf sub",
		"rm -rf " + filepath.Join(workspace, "sub"),
		"rm -rf tmp/cache",
	}
	for _, cmd := range allowed {
		if got := tool.guardCommand(cmd, workspace); got != "" {
			t.Errorf("apagar subdiretório não devia ser bloqueado: %q\n  got: %s", cmd, got)
		}
	}
}

func TestKillOwnedBy_StopsOnlyTheOwnersProcesses(t *testing.T) {
	tool, err := NewExecTool("", false)
	require.NoError(t, err)
	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	start := func(owner string) string {
		ctx := WithToolSessionContext(context.Background(), "main", owner, nil)
		result := tool.Execute(ctx, map[string]any{"action": "run", "command": "sleep 30", "background": "true"})
		require.False(t, result.IsError, result.ForLLM)
		for _, s := range sm.List() {
			if session, getErr := sm.Get(s.ID); getErr == nil && session.Owner == owner {
				return s.ID
			}
		}
		t.Fatalf("no session recorded for owner %q", owner)
		return ""
	}
	dead := start("subturn-7")
	alive := start("sk_v1_conversation")
	t.Cleanup(func() { sm.KillOwnedBy("sk_v1_conversation") })

	killed := sm.KillOwnedBy("subturn-7")
	require.Equal(t, []string{dead}, killed)

	require.Eventually(t, func() bool {
		s, getErr := sm.Get(dead)
		return getErr == nil && s.IsDone()
	}, 5*time.Second, 50*time.Millisecond, "the owner's process kept running")
	s, err := sm.Get(alive)
	require.NoError(t, err)
	require.False(t, s.IsDone(), "another session's process was stopped")
	require.Empty(t, sm.KillOwnedBy(""), "an empty owner must not match processes started outside a turn")
}
