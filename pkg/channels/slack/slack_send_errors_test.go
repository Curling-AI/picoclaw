package slack

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	slacksdk "github.com/slack-go/slack"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/media"
)

// The message tool's path: the manager's SendMessage through the real
// slack-go client. Every failure used to read "temporary failure", without
// Slack's reason, and went out four times: a refusal four times over, and a
// post Slack may have taken, again. (seucaranguejo fork)
func TestManagerSendMessage_PostsAgainOnlyWhatSlackSurelyDidNotTake(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantErr   error
		wantText  string
		wantPosts int
		wantIDs   []string
	}{
		{
			name:      "the proxy refuses the conversation",
			status:    http.StatusForbidden,
			body:      `{"ok":false,"error":"channel_not_allowed_by_proxy"}`,
			wantErr:   channels.ErrSendFailed,
			wantText:  "slack refused the message",
			wantPosts: 1,
		},
		{
			name:      "Slack refuses the post",
			status:    http.StatusOK,
			body:      `{"ok":false,"error":"not_in_channel"}`,
			wantErr:   channels.ErrSendFailed,
			wantText:  "not_in_channel",
			wantPosts: 1,
		},
		{
			name:      "no answer confirms the post",
			status:    http.StatusBadGateway,
			body:      `{"ok":false,"error":"upstream_unreachable"}`,
			wantErr:   channels.ErrUnconfirmed,
			wantText:  "may have been posted",
			wantPosts: 1,
		},
		{
			name:      "Slack takes the post",
			status:    http.StatusOK,
			body:      `{"ok":true,"channel":"C0TEST","ts":"1764700000.000100"}`,
			wantPosts: 1,
			wantIDs:   []string{"1764700000.000100"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/auth.test":
					_, _ = w.Write([]byte(`{"ok":true,"user_id":"UBOT","team_id":"T1"}`))
				case "/api/chat.postMessage":
					mu.Lock()
					posts++
					mu.Unlock()
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					t.Errorf("unexpected Slack call %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			m := startSlackManager(t, srv.URL+"/api")

			ids, err := m.SendMessage(context.Background(), bus.OutboundMessage{
				Channel: "slack",
				ChatID:  "C0TEST",
				Content: "resumo do dia",
			})

			mu.Lock()
			defer mu.Unlock()
			if posts != tc.wantPosts {
				t.Fatalf("chat.postMessage calls = %d, want %d", posts, tc.wantPosts)
			}
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("SendMessage() error = %v", err)
				}
			} else if !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("SendMessage() error = %v, want %v saying %q", err, tc.wantErr, tc.wantText)
			}
			if !reflect.DeepEqual(ids, tc.wantIDs) {
				t.Fatalf("SendMessage() ids = %v, want %v", ids, tc.wantIDs)
			}
		})
	}
}

func TestClassifyPostError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"rate limited", &slacksdk.RateLimitedError{}, channels.ErrRateLimit},
		{"ok false", slacksdk.SlackErrorResponse{Err: "channel_not_found"}, channels.ErrSendFailed},
		{"4xx", slacksdk.StatusCodeError{Code: http.StatusUnauthorized, Status: "401 Unauthorized"}, channels.ErrSendFailed},
		{"5xx", slacksdk.StatusCodeError{Code: http.StatusInternalServerError, Status: "500"}, channels.ErrUnconfirmed},
		{"connection never made", &url.Error{Op: "Post", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, channels.ErrTemporary},
		{"answer never came", &url.Error{Op: "Post", Err: context.DeadlineExceeded}, channels.ErrUnconfirmed},
		{"connection lost mid-request", &url.Error{Op: "Post", Err: &net.OpError{Op: "read", Err: errors.New("reset")}}, channels.ErrUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPostError(tc.err)
			if !errors.Is(got, tc.want) {
				t.Fatalf("classifyPostError(%v) = %v, want %v", tc.err, got, tc.want)
			}
			if !strings.Contains(got.Error(), tc.err.Error()) {
				t.Fatalf("classifyPostError(%v) = %q, lost Slack's reason", tc.err, got)
			}
		})
	}
}

func startSlackManager(t *testing.T, apiURL string) *channels.Manager {
	t.Helper()
	cfg := &config.SlackSettings{APIURL: apiURL}
	cfg.BotToken = *config.NewSecureString("xoxb-test")
	ch, err := NewSlackChannel(&config.Channel{Type: "slack", Enabled: true}, cfg, bus.NewMessageBus())
	if err != nil {
		t.Fatalf("NewSlackChannel() error = %v", err)
	}
	m, err := channels.NewManager(&config.Config{}, bus.NewMessageBus(), media.NewFileMediaStore())
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	m.RegisterChannel("slack", ch)
	if err = m.StartAll(context.Background()); err != nil {
		t.Fatalf("StartAll() error = %v", err)
	}
	t.Cleanup(func() { _ = m.StopAll(context.Background()) })
	return m
}
