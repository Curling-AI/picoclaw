package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sipeed/picoclaw/pkg/config"
)

func shrinkRetryBackoff(t *testing.T) {
	t.Helper()
	original := retryBackoffSchedule
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	t.Cleanup(func() {
		retryBackoffSchedule = original
	})
}

func TestRetryPendingServersConnectsAfterFailures(t *testing.T) {
	shrinkRetryBackoff(t)
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})

	var attempts atomic.Int32
	connectServerFunc = func(
		_ context.Context,
		name string,
		cfg config.MCPServerConfig,
	) (*ServerConnection, error) {
		if attempts.Add(1) <= 2 {
			return nil, fmt.Errorf("unauthorized")
		}
		return &ServerConnection{
			Name:   name,
			Config: cfg,
			Tools:  []*sdkmcp.Tool{{Name: "echo"}},
		}, nil
	}

	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"skip": {Enabled: true, Type: "http", URL: "http://example.test/mcp"},
		},
	}

	mgr := NewManager()
	var connectedServer atomic.Value
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RetryPendingServers(
			context.Background(), mcpCfg, "/tmp/ws", []string{"skip"},
			func(name string, conn *ServerConnection) {
				connectedServer.Store(name + "/" + conn.Tools[0].Name)
			},
		)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry loop did not finish after successful connect")
	}

	if got := attempts.Load(); got != 3 {
		t.Fatalf("connect attempts = %d, want 3", got)
	}
	if got, _ := connectedServer.Load().(string); got != "skip/echo" {
		t.Fatalf("onConnected saw %q, want %q", got, "skip/echo")
	}
	if _, ok := mgr.GetServer("skip"); !ok {
		t.Fatal("server missing from manager after retry connect")
	}
}

func TestRetryPendingServersStopsOnContextCancel(t *testing.T) {
	shrinkRetryBackoff(t)
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})

	connectServerFunc = func(
		_ context.Context,
		_ string,
		_ config.MCPServerConfig,
	) (*ServerConnection, error) {
		return nil, fmt.Errorf("still down")
	}

	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"skip": {Enabled: true, Type: "http", URL: "http://example.test/mcp"},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewManager().RetryPendingServers(ctx, mcpCfg, "/tmp/ws", []string{"skip"}, nil)
	}()

	time.Sleep(20 * time.Millisecond) // let a few attempts fail
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry loop did not stop on context cancel")
	}
}

func TestRetryPendingServersSkipsAlreadyConnected(t *testing.T) {
	shrinkRetryBackoff(t)
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})

	var attempts atomic.Int32
	connectServerFunc = func(
		_ context.Context,
		name string,
		cfg config.MCPServerConfig,
	) (*ServerConnection, error) {
		attempts.Add(1)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}

	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"skip": {Enabled: true, Type: "http", URL: "http://example.test/mcp"},
		},
	}

	mgr := NewManager()
	if err := mgr.ConnectServer(context.Background(), "skip", mcpCfg.Servers["skip"]); err != nil {
		t.Fatalf("seed ConnectServer failed: %v", err)
	}
	attempts.Store(0)

	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RetryPendingServers(context.Background(), mcpCfg, "/tmp/ws", []string{"skip"}, nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry loop did not return for already-connected server")
	}
	if got := attempts.Load(); got != 0 {
		t.Fatalf("connect attempts = %d, want 0 (already connected)", got)
	}
}

// The real SDK path: a handshake answered with 429 or 503 is the transport
// turning the request away, a 401 is the server answering it.
func TestRejectedByTransportRecognizesTheHandshakeStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   bool
	}{
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusUnauthorized, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))
		_, err := connectServer(context.Background(), "gmail", config.MCPServerConfig{
			Enabled: true, Type: "http", URL: srv.URL,
		})
		srv.Close()
		if err == nil {
			t.Fatalf("status %d: connect succeeded", tc.status)
		}
		if got := rejectedByTransport(err); got != tc.want {
			t.Errorf("status %d: rejectedByTransport(%v) = %v, want %v", tc.status, err, got, tc.want)
		}
	}
}

func TestRetryDelaySpreadsEveryStep(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		d := retryDelay(1, false)
		if d < 7500*time.Millisecond || d >= 22500*time.Millisecond {
			t.Fatalf("retryDelay(1, false) = %s, want within [7.5s, 22.5s)", d)
		}
		seen[d] = true
	}
	if len(seen) < 100 {
		t.Errorf("only %d distinct delays in 200 draws: pods would still retry together", len(seen))
	}
}

func TestRetryDelayKeepsTransientFailuresOnTheShortInterval(t *testing.T) {
	half := transientRetryInterval / 2
	for _, attempt := range []int{2, 5, transientRetryMax} {
		if d := retryDelay(attempt, true); d < half || d >= 3*half {
			t.Errorf("retryDelay(%d, true) = %s, want within [%s, %s)", attempt, d, half, 3*half)
		}
	}
	// Past the cap a server still turned away is treated like any failure.
	if d := retryDelay(transientRetryMax+1, true); d < 150*time.Second {
		t.Errorf("retryDelay(%d, true) = %s, want the schedule's last step (5m, spread)", transientRetryMax+1, d)
	}
	if d := retryDelay(5, false); d < 150*time.Second {
		t.Errorf("retryDelay(5, false) = %s, want the schedule's 5m step, spread", d)
	}
}

// A rate-limited server comes back on the short interval instead of climbing
// the schedule: with the schedule at an hour after the first step, the loop
// only finishes in time if the transient path is taken.
func TestRetryPendingServersRetriesTransientRejectionsFast(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = time.Millisecond
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var attempts atomic.Int32
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if attempts.Add(1) <= 3 {
			return nil, fmt.Errorf(`failed to connect: calling "initialize": %w`,
				&jsonrpc.Error{Code: codeRejectedByTransport, Message: "rejected by transport"})
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mcpCfg := config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"gmail": {Enabled: true, Type: "http", URL: "http://example.test/mcp"},
	}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		NewManager().RetryPendingServers(context.Background(), mcpCfg, "/tmp/ws", []string{"gmail"}, nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("still retrying after %d attempts: transient rejections climbed the schedule", attempts.Load())
	}
	if got := attempts.Load(); got != 4 {
		t.Errorf("connect attempts = %d, want 4", got)
	}
}

// The pace is per round: a server failing for good is retried on the short
// interval while another one in the same pod is being turned away, and the
// schedule takes over once only it is left.
func TestRetryPendingServersPacesTheRoundByAnyTransientFailure(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = time.Millisecond
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var gmailAttempts, brokenAttempts atomic.Int32
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "broken" {
			brokenAttempts.Add(1)
			return nil, fmt.Errorf(`failed to connect: calling "initialize": Unauthorized`)
		}
		if gmailAttempts.Add(1) <= 3 {
			return nil, fmt.Errorf(`failed to connect: calling "initialize": %w`,
				&jsonrpc.Error{Code: codeRejectedByTransport, Message: "rejected by transport"})
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mcpCfg := config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"gmail":  {Enabled: true, Type: "http", URL: "http://example.test/gmail"},
		"broken": {Enabled: true, Type: "http", URL: "http://example.test/broken"},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	connected := make(chan string, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewManager().RetryPendingServers(ctx, mcpCfg, "/tmp/ws", []string{"gmail", "broken"},
			func(name string, _ *ServerConnection) { connected <- name })
	}()
	// The loop must be gone before the cleanup restores the globals it reads.
	defer func() {
		cancel()
		<-done
	}()

	select {
	case name := <-connected:
		if name != "gmail" {
			t.Fatalf("connected %q, want gmail", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("gmail still pending after %d attempts", gmailAttempts.Load())
	}
	// broken rode the transient rounds: tried once per round until gmail came
	// back, then left on the schedule's hour step.
	time.Sleep(50 * time.Millisecond)
	if got := brokenAttempts.Load(); got != 4 {
		t.Errorf("broken attempts = %d, want 4 (the rounds gmail needed)", got)
	}
}

// toolsListRejection is what connectServer returns when the transport turns
// tools/list away after initialize went through.
func toolsListRejection() error {
	return fmt.Errorf("%w: %w", errListingTools,
		&jsonrpc.Error{Code: codeRejectedByTransport, Message: "rejected by transport"})
}

func initializeRejection() error {
	return fmt.Errorf(`failed to connect: calling "initialize": %w`,
		&jsonrpc.Error{Code: codeRejectedByTransport, Message: "rejected by transport"})
}

func TestLoadFromMCPConfigRecordsOnlyAToolsListRejection(t *testing.T) {
	limited := rateLimitedToolsListServer(t, 1<<30)
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(refused.Close)
	healthy := rateLimitedToolsListServer(t, 0)
	mcpCfg := config.MCPConfig{
		ToolConfig: config.ToolConfig{Enabled: true},
		Servers: map[string]config.MCPServerConfig{
			"gmail":    {Enabled: true, Type: "http", URL: limited.URL},
			"calendar": {Enabled: true, Type: "http", URL: refused.URL},
			"drive":    {Enabled: true, Type: "http", URL: healthy.URL},
		},
	}
	mgr := NewManager()
	t.Cleanup(func() {
		_ = mgr.Close()
	})

	if err := mgr.LoadFromMCPConfig(context.Background(), mcpCfg, t.TempDir()); err != nil {
		t.Fatalf("LoadFromMCPConfig() error = %v", err)
	}
	for name, want := range map[string]bool{"gmail": true, "calendar": false, "drive": false} {
		if got := mgr.toolsListTurnedAway(name); got != want {
			t.Errorf("toolsListTurnedAway(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestConnectServerClearsAToolsListRejectionOnceItConnects(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	var calls atomic.Int32
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if calls.Add(1) == 1 {
			return nil, toolsListRejection()
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}

	if err := mgr.ConnectServer(context.Background(), "gmail", cfg); err == nil {
		t.Fatal("first ConnectServer() succeeded, want the tools/list rejection")
	}
	if !mgr.toolsListTurnedAway("gmail") {
		t.Fatal("toolsListTurnedAway(gmail) = false after the rejection")
	}
	if err := mgr.ConnectServer(context.Background(), "gmail", cfg); err != nil {
		t.Fatalf("second ConnectServer() error = %v", err)
	}
	if mgr.toolsListTurnedAway("gmail") {
		t.Error("toolsListTurnedAway(gmail) = true after the server connected")
	}
}

// A server whose tools/list was turned away at load waits out the hold before
// its first retry; one whose initialize was turned away keeps the transient
// pace and is not held behind it.
func TestRetryPendingServersHoldsOnlyAToolsListRejection(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	transientRetryInterval = time.Millisecond
	setToolsListRetryHold(t, 300*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	loading := true
	attemptedAt := map[string]time.Duration{}
	var start time.Time
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if loading {
			if name == "gmail" {
				return nil, toolsListRejection()
			}
			return nil, initializeRejection()
		}
		if _, seen := attemptedAt[name]; !seen {
			attemptedAt[name] = time.Since(start)
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	for _, name := range []string{"gmail", "calendar"} {
		_ = mgr.ConnectServer(context.Background(), name, cfg)
	}
	loading = false

	start = time.Now()
	retryUntilDone(t, mgr, cfg, "gmail", "calendar")
	if got := attemptedAt["calendar"]; got >= toolsListRetryHoldMin {
		t.Errorf("calendar first retried after %s, want it on the transient pace, before the %s hold",
			got, toolsListRetryHoldMin)
	}
	if got := attemptedAt["gmail"]; got < toolsListRetryHoldMin {
		t.Errorf("gmail first retried after %s, want it held for at least %s", got, toolsListRetryHoldMin)
	}
}

func TestToolsListRetryHoldFallsBetweenSixAndTwelveMinutes(t *testing.T) {
	lowest, highest := 12*time.Minute, time.Duration(0)
	for range 1000 {
		d := toolsListRetryHold()
		if d < 6*time.Minute || d >= 12*time.Minute {
			t.Fatalf("toolsListRetryHold() = %s, want [6m, 12m)", d)
		}
		lowest, highest = min(lowest, d), max(highest, d)
	}
	// Pods woken for the same minute must not all retry at once.
	if highest-lowest < 4*time.Minute {
		t.Errorf("1000 holds spanned %s..%s, want them spread over the window", lowest, highest)
	}
}

// Only a tools/list the transport turned away is held: the server answering
// tools/list with an error of its own is not a quota running out.
func TestConnectServerMarksOnlyAToolsListTheTransportTurnedAway(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"tools/list turned away", toolsListRejection(), true},
		{"initialize turned away", initializeRejection(), false},
		{"tools/list answered with an error", fmt.Errorf("%w: %w", errListingTools,
			&jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found"}), false},
	} {
		connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
			return nil, tc.err
		}
		mgr := NewManager()
		_ = mgr.ConnectServer(context.Background(), "gmail", config.MCPServerConfig{Enabled: true, Type: "http"})
		if got := mgr.toolsListTurnedAway("gmail"); got != tc.want {
			t.Errorf("%s: toolsListTurnedAway = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// After the hold, a server turned away again keeps the transient pace:
// waiting out the hold must not use up the fast rounds.
func TestRetryPendingServersKeepsTheTransientPaceAfterTheHold(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	transientRetryInterval = 100 * time.Millisecond
	setToolsListRetryHold(t, 200*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var attempts []time.Time
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		attempts = append(attempts, time.Now())
		if len(attempts) <= 2 {
			return nil, toolsListRejection()
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	retryUntilDone(t, mgr, cfg, "gmail")
	if len(attempts) != 3 {
		t.Fatalf("connect attempts = %d, want 3 (load, held retry, transient retry)", len(attempts))
	}
	if gap := attempts[2].Sub(attempts[1]); gap < transientRetryInterval/2 {
		t.Errorf("retry after the hold came %s later, want the transient pace (>= %s)", gap, transientRetryInterval/2)
	}
}

// With another pending server on a long step of the schedule, the held one is
// still released when its hold ends.
func TestRetryPendingServersReleasesTheHoldBetweenScheduleSteps(t *testing.T) {
	originalSchedule := retryBackoffSchedule
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, 10 * time.Second}
	setToolsListRetryHold(t, 100*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule = originalSchedule
		connectServerFunc = originalConnectServerFunc
	})

	loading := true
	gmailBack := make(chan time.Duration, 1)
	var start time.Time
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "supabase" {
			return nil, fmt.Errorf(`failed to connect: calling "initialize": sending "initialize": Unauthorized`)
		}
		if loading {
			return nil, toolsListRejection()
		}
		gmailBack <- time.Since(start)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	loading = false

	start = time.Now()
	runRetryLoop(t, mgr, cfg, "gmail", "supabase")

	select {
	case got := <-gmailBack:
		if got < toolsListRetryHoldMin {
			t.Errorf("gmail retried after %s, before its %s hold", got, toolsListRetryHoldMin)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gmail still held after 2s: the release waited for the schedule's 10s step")
	}
}

// Another server turned away on initialize keeps the round on the transient
// pace while the held one waits. The held server still gets the fast rounds
// after its release, instead of falling to the schedule's long step on its
// next 429.
func TestRetryPendingServersRestartsTheFastRoundsAtTheRelease(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = 4 * time.Millisecond
	setToolsListRetryHold(t, 300*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var gmailAttempts atomic.Int32
	gmailBack := make(chan struct{})
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "calendar" {
			return nil, initializeRejection()
		}
		// Load and the first retry after the hold are turned away; the next one
		// connects.
		if gmailAttempts.Add(1) <= 2 {
			return nil, toolsListRejection()
		}
		close(gmailBack)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	for _, name := range []string{"gmail", "calendar"} {
		_ = mgr.ConnectServer(context.Background(), name, cfg)
	}

	runRetryLoop(t, mgr, cfg, "gmail", "calendar")

	select {
	case <-gmailBack:
	case <-time.After(3 * time.Second):
		t.Fatalf("gmail not back 3s in (%d attempts): its retry after the hold fell to the schedule's 1h step",
			gmailAttempts.Load())
	}
}

// Waiting out the hold does not advance the schedule: a held server that then
// fails for another reason retries on the schedule's first steps.
func TestRetryPendingServersDoesNotAdvanceTheScheduleDuringTheHold(t *testing.T) {
	originalSchedule := retryBackoffSchedule
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, 20 * time.Millisecond, time.Hour}
	setToolsListRetryHold(t, 300*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule = originalSchedule
		connectServerFunc = originalConnectServerFunc
	})

	var attempts atomic.Int32
	back := make(chan struct{})
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		switch attempts.Add(1) {
		case 1:
			return nil, toolsListRejection()
		case 2:
			return nil, fmt.Errorf(`failed to connect: calling "initialize": sending "initialize": Unauthorized`)
		default:
			close(back)
			return &ServerConnection{Name: name, Config: cfg}, nil
		}
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	runRetryLoop(t, mgr, cfg, "gmail")

	select {
	case <-back:
	case <-time.After(3 * time.Second):
		t.Fatalf("gmail not back 3s in (%d attempts): the hold advanced the schedule to its 1h step", attempts.Load())
	}
}

// setToolsListRetryHold sets the hold window for one test.
func setToolsListRetryHold(t *testing.T, minimum, spread time.Duration) {
	t.Helper()
	originalMin, originalSpread := toolsListRetryHoldMin, toolsListRetryHoldSpread
	toolsListRetryHoldMin, toolsListRetryHoldSpread = minimum, spread
	t.Cleanup(func() {
		toolsListRetryHoldMin, toolsListRetryHoldSpread = originalMin, originalSpread
	})
}

// retryConfig is an MCP config with cfg under each of names.
func retryConfig(cfg config.MCPServerConfig, names []string) config.MCPConfig {
	servers := make(map[string]config.MCPServerConfig, len(names))
	for _, name := range names {
		servers[name] = cfg
	}
	return config.MCPConfig{Servers: servers}
}

// retryUntilDone runs RetryPendingServers until it returns. On a timeout it
// cancels the loop and waits for it before failing, so the loop never outlives
// the globals the test set.
func retryUntilDone(t *testing.T, mgr *Manager, cfg config.MCPServerConfig, names ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	workspace := t.TempDir()
	go func() {
		defer close(done)
		mgr.RetryPendingServers(ctx, retryConfig(cfg, names), workspace, names, nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("RetryPendingServers still running after 5s")
	}
}

// runRetryLoop runs RetryPendingServers in the background until the test ends.
func runRetryLoop(t *testing.T, mgr *Manager, cfg config.MCPServerConfig, names ...string) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	workspace := t.TempDir()
	go func() {
		defer close(done)
		mgr.RetryPendingServers(ctx, retryConfig(cfg, names), workspace, names, nil)
	}()
	stop := func() {
		cancel()
		<-done
	}
	// Registered after the globals' cleanups, so it runs first: the loop is
	// gone before what it reads is put back.
	t.Cleanup(stop)
	return stop
}

// The release runs only the held servers: another pending server keeps its own
// deadline instead of being retried early along with them.
func TestRetryPendingServersKeepsTheOthersDeadlineAtTheRelease(t *testing.T) {
	originalSchedule := retryBackoffSchedule
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, 400 * time.Millisecond, time.Hour}
	setToolsListRetryHold(t, 100*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule = originalSchedule
		connectServerFunc = originalConnectServerFunc
	})

	var supabaseAttempts atomic.Int32
	gmailLoaded := false
	gmailBack := make(chan struct{})
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "supabase" {
			supabaseAttempts.Add(1)
			return nil, fmt.Errorf(`failed to connect: calling "initialize": sending "initialize": Unauthorized`)
		}
		if !gmailLoaded {
			gmailLoaded = true
			return nil, toolsListRejection()
		}
		close(gmailBack)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	supabaseAttempts.Store(0)
	runRetryLoop(t, mgr, cfg, "gmail", "supabase")

	select {
	case <-gmailBack:
	case <-time.After(3 * time.Second):
		t.Fatal("gmail not back after its hold")
	}
	// supabase failed its first retry at ~1ms; its second is due 200-600ms
	// later, so at ~150ms it must not have run again.
	time.Sleep(50 * time.Millisecond)
	if got := supabaseAttempts.Load(); got != 1 {
		t.Errorf("supabase retried %d times by the release, want 1: the release ran it ahead of its schedule", got)
	}
}

// A server turned away on initialize all through the hold keeps its own budget
// of fast rounds: the release does not hand it new ones.
func TestRetryPendingServersKeepsTheOthersFastRoundsAtTheRelease(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = 2 * time.Millisecond
	setToolsListRetryHold(t, 150*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var calendarAttempts atomic.Int32
	gmailLoaded := false
	gmailBack := make(chan struct{})
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "calendar" {
			calendarAttempts.Add(1)
			return nil, initializeRejection()
		}
		if !gmailLoaded {
			gmailLoaded = true
			return nil, toolsListRejection()
		}
		close(gmailBack)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	runRetryLoop(t, mgr, cfg, "gmail", "calendar")

	select {
	case <-gmailBack:
	case <-time.After(3 * time.Second):
		t.Fatal("gmail not back after its hold")
	}
	time.Sleep(100 * time.Millisecond)
	if got := calendarAttempts.Load(); got != transientRetryMax {
		t.Errorf("calendar retried %d times, want %d: the release gave it new fast rounds", got, transientRetryMax)
	}
}

// A reload restarts the retry loop. The new loop keeps the release the first
// one drew instead of drawing another, so saves that leave MCP alone cannot
// keep a held server waiting.
func TestRetryPendingServersKeepsTheReleaseAcrossLoops(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, 300*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})

	gmailLoaded := false
	gmailBack := make(chan time.Time, 1)
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if !gmailLoaded {
			gmailLoaded = true
			return nil, toolsListRejection()
		}
		gmailBack <- time.Now()
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	start := time.Now()
	stopFirst := runRetryLoop(t, mgr, cfg, "gmail")
	time.Sleep(150 * time.Millisecond)
	stopFirst()
	runRetryLoop(t, mgr, cfg, "gmail")

	select {
	case at := <-gmailBack:
		if got := at.Sub(start); got > 400*time.Millisecond {
			t.Errorf("gmail back %s after the first loop started, want ~300ms: the second loop drew a new hold", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gmail not back after its hold")
	}
}

// The first retry waits the schedule's first step: pods that failed together at
// load do not all retry at once.
func TestRetryPendingServersWaitsTheFirstStepBeforeTheFirstRetry(t *testing.T) {
	originalSchedule := retryBackoffSchedule
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{200 * time.Millisecond}
	t.Cleanup(func() {
		retryBackoffSchedule = originalSchedule
		connectServerFunc = originalConnectServerFunc
	})

	var firstAt time.Duration
	start := time.Now()
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		firstAt = time.Since(start)
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	retryUntilDone(t, mgr, cfg, "drive")
	if firstAt < 100*time.Millisecond {
		t.Errorf("first retry after %s, want at least half the schedule's first step (100ms)", firstAt)
	}
}

// A loop restarted after the release (a reload that keeps the connections)
// does not hold again a server still turned away: it stays on the transient
// pace.
func TestRetryPendingServersDoesNotHoldAgainAfterTheRelease(t *testing.T) {
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	originalConnectServerFunc := connectServerFunc
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = 20 * time.Millisecond
	setToolsListRetryHold(t, 100*time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
		connectServerFunc = originalConnectServerFunc
	})

	var mu sync.Mutex
	var attempts []time.Time
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		mu.Lock()
		attempts = append(attempts, time.Now())
		mu.Unlock()
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	stopFirst := runRetryLoop(t, mgr, cfg, "gmail")
	time.Sleep(200 * time.Millisecond)
	stopFirst()
	restart := time.Now()
	runRetryLoop(t, mgr, cfg, "gmail")
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	var next time.Time
	for _, at := range attempts {
		if at.After(restart) {
			next = at
			break
		}
	}
	if next.IsZero() {
		t.Fatalf("no retry within 150ms of the restart: the second loop held gmail again")
	}
	if got := next.Sub(restart); got >= toolsListRetryHoldMin {
		t.Errorf("first retry %s after the restart, want the transient pace, under the %s hold",
			got, toolsListRetryHoldMin)
	}
}

// A server is held once until it connects: a reload during the hold keeps its
// release, one after it does not hold it again, and connecting clears it so a
// later rejection is held anew.
func TestHoldReleaseHoldsOnceUntilTheServerConnects(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Minute, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	reject := true
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if reject {
			return nil, toolsListRejection()
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	now := time.Now()
	release, held := mgr.holdRelease("gmail", now)
	if !held || release.Before(now.Add(time.Minute)) {
		t.Fatalf("holdRelease = (%s, %v), want held a minute or more", release.Sub(now), held)
	}
	if again, held := mgr.holdRelease("gmail", now.Add(time.Second)); !held || !again.Equal(release) {
		t.Errorf("during the hold: (%v, %v), want the same release, held", again.Sub(now), held)
	}
	if _, held := mgr.holdRelease("gmail", release.Add(time.Second)); held {
		t.Error("after the release: held again, want it on the transient pace")
	}

	reject = false
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	reject = true
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	later := release.Add(time.Hour)
	if renewed, held := mgr.holdRelease("gmail", later); !held || !renewed.After(later) {
		t.Errorf("after connecting and a new rejection: (%v, %v), want a new hold", renewed.Sub(later), held)
	}
}

// A server turned away while another one's hold is still ahead shares that
// release: a pod's held servers go back together.
func TestHoldReleaseSharesTheReleaseWhileItIsAhead(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Minute, time.Minute)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	now := time.Now()
	first, _ := mgr.holdRelease("gmail", now)

	_ = mgr.ConnectServer(context.Background(), "calendar", cfg)
	if second, held := mgr.holdRelease("calendar", now.Add(10*time.Second)); !held || !second.Equal(first) {
		t.Errorf("calendar held until %s, want gmail's release (%s)", second.Sub(now), first.Sub(now))
	}
}

// ToolsListRetryAt tells a caller how long a server turned away by the quota
// stays without tools: the end of its hold, or now once it is back on the
// transient pace. A server that never was turned away, or that connected
// since, has nothing to wait for (MST-683).
func TestToolsListRetryAtFollowsTheHoldUntilTheServerConnects(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Minute, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	failure := toolsListRejection()
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if failure != nil {
			return nil, failure
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	now := time.Now()

	if _, turnedAway := mgr.ToolsListRetryAt("gmail", now); turnedAway {
		t.Fatal("a server never connected reads as turned away")
	}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	floor := transientRetryInterval / 2
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); !turnedAway || !at.Equal(now.Add(floor)) {
		t.Fatalf("before the hold is drawn: (%v, %v), want the shortest gap between rounds", at.Sub(now), turnedAway)
	}
	release, _ := mgr.holdRelease("gmail", now)
	if !release.After(now) {
		t.Fatalf("reading the retry drew no hold: release %v", release.Sub(now))
	}
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", now.Add(time.Second)); !turnedAway || !at.Equal(release) {
		t.Errorf("during the hold: (%v, %v), want the release", at.Sub(now), turnedAway)
	}
	after := release.Add(time.Second)
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", after); !turnedAway || !at.Equal(after.Add(floor)) {
		t.Errorf("after the hold: (%v, %v), want the shortest gap between rounds", at.Sub(after), turnedAway)
	}

	failure = nil
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", after); turnedAway {
		t.Error("a connected server still reads as turned away")
	}

	failure = initializeRejection()
	_ = mgr.ConnectServer(context.Background(), "calendar", cfg)
	if _, turnedAway := mgr.ToolsListRetryAt("calendar", now); turnedAway {
		t.Error("a server refused at initialize reads as turned away by the quota")
	}
}

// The hold is drawn before anyone can ask, so the first answer after a load
// already says how long the server waits.
func TestHoldTurnedAwayDrawsTheHoldBeforeAnyRetry(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Minute, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	connectServerFunc = func(_ context.Context, name string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if name == "gmail" {
			return nil, toolsListRejection()
		}
		return nil, initializeRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	_ = mgr.ConnectServer(context.Background(), "calendar", cfg)

	now := time.Now()
	mgr.HoldTurnedAway([]string{"gmail", "calendar"}, now)
	at, turnedAway := mgr.ToolsListRetryAt("gmail", now)
	if !turnedAway || at.Before(now.Add(time.Minute)) {
		t.Fatalf("ToolsListRetryAt(gmail) = (%v, %v), want the hold a minute or more ahead", at.Sub(now), turnedAway)
	}
	if release, held := mgr.holdRelease("gmail", now.Add(time.Second)); !held || !release.Equal(at) {
		t.Errorf("the retry loop drew another hold: (%v, %v), want %v", release.Sub(now), held, at.Sub(now))
	}
	if _, turnedAway := mgr.ToolsListRetryAt("calendar", now); turnedAway {
		t.Error("a server refused at initialize got a hold")
	}
}

// A tools/list the server itself answered with an error is not the quota.
func TestToolsListRetryAtIgnoresAToolsListTheServerRefused(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		return nil, fmt.Errorf("%w: %w", errListingTools, &jsonrpc.Error{Code: -32603, Message: "internal error"})
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); turnedAway {
		t.Error("a tools/list error from the server reads as turned away by the quota")
	}
}

// After the hold, a caller hears when the next round actually runs: sleeping
// until a "now" that keeps moving would spin through the whole gap.
func TestToolsListRetryAtReportsTheNextRoundAfterTheHold(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	transientRetryInterval = time.Hour
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	runRetryLoop(t, mgr, cfg, "gmail")

	// The first round fails on the transient pace: the next one is drawn in
	// [30 min, 90 min) with the interval at an hour, and recorded as it ends.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.RLock()
		retry := mgr.listRetry["gmail"]
		mgr.mu.RUnlock()
		if retry.rounds == 1 {
			now := time.Now()
			if retry.next.Before(now.Add(25 * time.Minute)) {
				t.Fatalf(
					"next round recorded %v ahead, want the drawn transient delay (30-90 min)",
					retry.next.Sub(now),
				)
			}
			if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); !turnedAway || at.Before(retry.next) {
				t.Fatalf("ToolsListRetryAt = (%v, %v), want the recorded round", at.Sub(now), turnedAway)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the first round was never recorded")
}

// A tools/list the transport keeps turning away for transientRetryMax rounds
// of its own (a broken server, or a quota that does not free up) stops reading
// as a quota to wait out.
func TestToolsListRetryAtGivesUpAfterTheFastRounds(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	transientRetryInterval = time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	var attempts atomic.Int32
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		attempts.Add(1)
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); !turnedAway {
		t.Fatal("a fresh rejection does not read as turned away")
	}
	runRetryLoop(t, mgr, cfg, "gmail")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); !turnedAway {
			if got := int(attempts.Load()) - 1; got < transientRetryMax {
				t.Fatalf("gave up after %d retries, before the %d fast rounds ended", got, transientRetryMax)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("still turned away after %d retries", attempts.Load()-1)
}

// The cut-off is the server's own count of turned-away rounds.
func TestToolsListRetryAtStopsWhereTheFastRoundsEnd(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	now := time.Now()

	for range transientRetryMax - 1 {
		if !mgr.countTurnedAwayRound([]string{"gmail"}) {
			t.Fatal("fast rounds ran out before transientRetryMax")
		}
	}
	mgr.scheduleRetry([]string{"gmail"}, now.Add(time.Minute))
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); !turnedAway || !at.Equal(now.Add(time.Minute)) {
		t.Errorf("one fast round left: (%v, %v), want the next round", at.Sub(now), turnedAway)
	}
	if mgr.countTurnedAwayRound([]string{"gmail"}) {
		t.Error("fast rounds left after transientRetryMax")
	}
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", now); turnedAway {
		t.Error("the last fast round failed and the server still reads as waiting out the quota")
	}
}

// A server that failed at initialize for many rounds and then has its
// tools/list turned away by the quota gets its own fast rounds, and reads as
// waiting out the quota until the next one (MST-683).
func TestToolsListRetryAtCountsOnlyTurnedAwayRounds(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	transientRetryInterval = time.Hour
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	const initializeFailures = transientRetryMax + 6
	var calls atomic.Int32
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		if calls.Add(1) <= initializeFailures+1 {
			return nil, errors.New(`failed to connect: calling "initialize": unauthorized`)
		}
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	runRetryLoop(t, mgr, cfg, "gmail")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		now := time.Now()
		if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); turnedAway && at.After(now.Add(25*time.Minute)) {
			// On the slow pace (1ms here) more calls would land meanwhile.
			time.Sleep(20 * time.Millisecond)
			if got := calls.Load(); got != initializeFailures+2 {
				t.Errorf("calls = %d, want the fast pace to hold the loop after the first rejection", got)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("after %d initialize failures the quota rejection never read as a wait on the fast pace (calls %d)",
		initializeFailures, calls.Load())
}

// While a round runs the caller never hears "now": the earliest the next round
// can come is still ahead.
func TestToolsListRetryAtNeverReadsNowWhileARoundRuns(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalInterval := transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	transientRetryInterval = time.Hour
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		transientRetryInterval = originalInterval
	})
	inRound := make(chan struct{})
	var first atomic.Bool
	connectServerFunc = func(ctx context.Context, _ string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if first.CompareAndSwap(false, true) {
			return nil, toolsListRejection()
		}
		close(inRound)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	runRetryLoop(t, mgr, cfg, "gmail")

	<-inRound
	now := time.Now()
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); !turnedAway || !at.After(now) {
		t.Fatalf("during the round ToolsListRetryAt = (%v, %v), want a time ahead", at.Sub(now), turnedAway)
	}
}

// A loop canceled mid-round (a config reload replaced it) records nothing
// after the cancel, so it cannot overwrite the schedule of the loop that
// replaced it.
func TestToolsListRetryAtCanceledLoopRecordsNoRound(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	inRound := make(chan struct{})
	var looping atomic.Bool
	connectServerFunc = func(ctx context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if name == "gmail" || !looping.Load() {
			return nil, toolsListRejection()
		}
		close(inRound)
		<-ctx.Done()
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	_ = mgr.ConnectServer(context.Background(), "calendar", cfg)
	looping.Store(true)
	stop := runRetryLoop(t, mgr, cfg, "gmail", "calendar")

	<-inRound
	stop()
	mgr.mu.RLock()
	rounds := mgr.listRetry["gmail"].rounds
	mgr.mu.RUnlock()
	if rounds != 0 {
		t.Errorf("the canceled round was counted (%d rounds)", rounds)
	}
}

// Connecting ends the outage: the next tools/list the quota turns away draws a
// hold of its own instead of reading the old one as already over.
func TestHoldTurnedAwayDrawsANewHoldAfterTheServerConnected(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	setToolsListRetryHold(t, time.Minute, time.Millisecond)
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	var failure error
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if failure != nil {
			return nil, failure
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	failure = toolsListRejection()
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	start := time.Now()
	mgr.HoldTurnedAway([]string{"gmail"}, start)

	failure = nil
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	failure = toolsListRejection()
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	later := start.Add(2 * time.Minute)
	mgr.HoldTurnedAway([]string{"gmail"}, later)
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", later); !turnedAway || at.Before(later.Add(time.Minute)) {
		t.Fatalf(
			"ToolsListRetryAt(gmail) = (%v, %v), want a new hold a minute or more ahead",
			at.Sub(later),
			turnedAway,
		)
	}
}

// One turned-away server with fast rounds left keeps the pace fast, wherever it
// sits in the round; servers the quota did not turn away get no entry.
func TestCountTurnedAwayRoundKeepsAnyFastRoundLeft(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	connectServerFunc = func(_ context.Context, name string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if name == "calendar" {
			return nil, initializeRejection()
		}
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	for _, name := range []string{"gmail", "sheets", "calendar"} {
		_ = mgr.ConnectServer(context.Background(), name, cfg)
	}
	for range transientRetryMax {
		mgr.countTurnedAwayRound([]string{"sheets"})
	}
	if !mgr.countTurnedAwayRound([]string{"gmail", "sheets"}) {
		t.Error("gmail has fast rounds left, but sheets, counted last, ran out and set the pace")
	}
	mgr.scheduleRetry([]string{"gmail", "calendar"}, time.Now().Add(time.Minute))
	mgr.mu.RLock()
	_, recorded := mgr.listRetry["calendar"]
	mgr.mu.RUnlock()
	if recorded {
		t.Error("a server refused at initialize got a retry entry")
	}
}

// A loop canceled mid-handshake (a config reload replaced it) leaves the
// server as it was: still turned away, with the rounds it had.
func TestToolsListRetryAtSurvivesALoopCanceledMidHandshake(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalInterval := transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	transientRetryInterval = time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		transientRetryInterval = originalInterval
	})
	const quickRounds = 3
	inRound := make(chan struct{})
	var calls atomic.Int32
	connectServerFunc = func(ctx context.Context, _ string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if calls.Add(1) <= quickRounds+1 {
			return nil, toolsListRejection()
		}
		close(inRound)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	stop := runRetryLoop(t, mgr, cfg, "gmail")

	<-inRound
	stop()
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); !turnedAway {
		t.Fatal("canceling the loop mid-handshake cleared the quota rejection")
	}
	mgr.mu.RLock()
	rounds := mgr.listRetry["gmail"].rounds
	mgr.mu.RUnlock()
	if rounds != quickRounds {
		t.Errorf("rounds = %d after the cancel, want the %d it had", rounds, quickRounds)
	}
}

// One goroutine runs both tracks: while a round of the other track hangs, a
// held server whose release has passed still reads a time ahead.
func TestToolsListRetryAtStaysAheadWhileTheOtherTrackHangs(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule := retryBackoffSchedule
	setToolsListRetryHold(t, 30*time.Millisecond, time.Millisecond)
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule = originalSchedule
	})
	inRound := make(chan struct{})
	var looping atomic.Bool
	connectServerFunc = func(ctx context.Context, name string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if name == "gmail" {
			return nil, toolsListRejection()
		}
		if !looping.Load() {
			return nil, errors.New(`failed to connect: calling "initialize": unauthorized`)
		}
		close(inRound)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	_ = mgr.ConnectServer(context.Background(), "calendar", cfg)
	looping.Store(true)
	runRetryLoop(t, mgr, cfg, "gmail", "calendar")

	<-inRound
	time.Sleep(60 * time.Millisecond)
	now := time.Now()
	if at, turnedAway := mgr.ToolsListRetryAt("gmail", now); !turnedAway || !at.After(now) {
		t.Fatalf("past its release, behind a hanging round: (%v, %v), want a time ahead", at.Sub(now), turnedAway)
	}
}

// A round longer than the estimate written at its start (two handshakes that
// run long) still never reads "now".
func TestToolsListRetryAtStaysAheadThroughALongRound(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalInterval := transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	transientRetryInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		transientRetryInterval = originalInterval
	})
	inRound := make(chan struct{})
	var looping atomic.Bool
	var once sync.Once
	connectServerFunc = func(ctx context.Context, _ string, _ config.MCPServerConfig) (*ServerConnection, error) {
		if looping.Load() {
			once.Do(func() { close(inRound) })
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
			}
		}
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	_ = mgr.ConnectServer(context.Background(), "sheets", cfg)
	looping.Store(true)
	runRetryLoop(t, mgr, cfg, "gmail", "sheets")

	<-inRound
	time.Sleep(60 * time.Millisecond)
	now := time.Now()
	for _, name := range []string{"gmail", "sheets"} {
		if at, turnedAway := mgr.ToolsListRetryAt(name, now); !turnedAway || !at.After(now) {
			t.Errorf("%s 60ms into a long round: (%v, %v), want a time ahead", name, at.Sub(now), turnedAway)
		}
	}
}

// A handshake that completes even as its context is canceled connected the
// server: it no longer reads as turned away.
func TestToolsListRetryAtClearsAServerThatConnectedAsItsLoopWasCanceled(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	var failure error = toolsListRejection()
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if failure != nil {
			return nil, failure
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)

	failure = nil
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mgr.ConnectServer(canceled, "gmail", cfg); err != nil {
		t.Fatalf("ConnectServer: %v", err)
	}
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); turnedAway {
		t.Error("a connected server still reads as turned away")
	}
}

// Under a saturated quota the handshake is refused at either step: an
// initialize the transport turns away keeps the streak, so the cap is reached.
func TestToolsListRetryAtCountsInitializeRejectionsInTheStreak(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	retryBackoffSchedule = []time.Duration{time.Millisecond}
	transientRetryInterval = time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	var calls atomic.Int32
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		if calls.Add(1)%3 == 0 {
			return nil, initializeRejection()
		}
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	runRetryLoop(t, mgr, cfg, "gmail")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); !turnedAway {
			if got := int(calls.Load()) - 1; got < transientRetryMax || got > transientRetryMax+1 {
				t.Errorf("stopped reading as the quota after %d retries, want the cap (%d)", got, transientRetryMax)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never reached the cap: %d retries with initialize rejections mixed in", calls.Load()-1)
}

// A loop that starts with the server already past its fast rounds (a reload
// that carried the manager) keeps it on the backoff schedule.
func TestRetryPendingServersKeepsAServerPastItsFastRoundsOnTheBackoff(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	retryBackoffSchedule = []time.Duration{time.Millisecond, time.Hour}
	transientRetryInterval = time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	var calls atomic.Int32
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		calls.Add(1)
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	mgr.HoldTurnedAway([]string{"gmail"}, time.Now())
	for range transientRetryMax {
		mgr.countTurnedAwayRound([]string{"gmail"})
	}
	time.Sleep(5 * time.Millisecond)
	runRetryLoop(t, mgr, cfg, "gmail")

	time.Sleep(200 * time.Millisecond)
	if got := calls.Load() - 1; got != 1 {
		t.Errorf("%d retries, want 1 then the backoff schedule's hour", got)
	}
}

// The loop answers with its own schedule from the start: a reload that
// carried a turned-away server reads the new loop's first round at once.
func TestToolsListRetryAtReadsTheNewLoopsScheduleFromItsStart(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	originalSchedule, originalInterval := retryBackoffSchedule, transientRetryInterval
	setToolsListRetryHold(t, time.Millisecond, time.Millisecond)
	retryBackoffSchedule = []time.Duration{time.Hour}
	transientRetryInterval = time.Millisecond
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
		retryBackoffSchedule, transientRetryInterval = originalSchedule, originalInterval
	})
	connectServerFunc = func(context.Context, string, config.MCPServerConfig) (*ServerConnection, error) {
		return nil, toolsListRejection()
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	mgr.HoldTurnedAway([]string{"gmail"}, time.Now())
	time.Sleep(5 * time.Millisecond)
	runRetryLoop(t, mgr, cfg, "gmail")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		now := time.Now()
		if at, _ := mgr.ToolsListRetryAt("gmail", now); at.After(now.Add(25 * time.Minute)) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the new loop's first round (30-90 min out) never showed")
}

// Connecting ends the streak: the next outage counts its rounds from one.
func TestToolsListRetryAtStartsANewStreakAfterTheServerConnected(t *testing.T) {
	originalConnectServerFunc := connectServerFunc
	t.Cleanup(func() {
		connectServerFunc = originalConnectServerFunc
	})
	var failure error = toolsListRejection()
	connectServerFunc = func(_ context.Context, name string, cfg config.MCPServerConfig) (*ServerConnection, error) {
		if failure != nil {
			return nil, failure
		}
		return &ServerConnection{Name: name, Config: cfg}, nil
	}
	mgr := NewManager()
	cfg := config.MCPServerConfig{Enabled: true, Type: "http", URL: "http://example.test/mcp"}
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	for range transientRetryMax - 1 {
		mgr.countTurnedAwayRound([]string{"gmail"})
	}
	failure = nil
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	failure = toolsListRejection()
	_ = mgr.ConnectServer(context.Background(), "gmail", cfg)
	mgr.countTurnedAwayRound([]string{"gmail"})
	if _, turnedAway := mgr.ToolsListRetryAt("gmail", time.Now()); !turnedAway {
		t.Error("a new outage inherited the rounds of the one before the connect")
	}
}
