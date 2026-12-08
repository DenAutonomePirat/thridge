package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slack-go/slack/slackevents"
)

func TestForwardSlackMessageIsIdempotent(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/v1/groups/group-slug/posts" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer theta-token" {
			t.Errorf("Authorization = %q, want bearer token", got)
		}
		if got := r.Header.Get("Idempotency-Key"); got != idempotencyKey("C123", "123.456") {
			t.Errorf("Idempotency-Key = %q", got)
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode post payload: %v", err)
		}
		if !strings.Contains(payload["bodyMarkdown"], "From Slack #theta (@U123)") ||
			!strings.Contains(payload["bodyMarkdown"], "Hello from Slack") {
			t.Errorf("unexpected bodyMarkdown: %q", payload["bodyMarkdown"])
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	state := &bridgeState{
		ThetaPostIDs:    make(map[int64]bool),
		SlackMessageIDs: make(map[string]bool),
		path:            statePath,
	}
	b := &bridge{
		cfg: config{
			thetaToken:  "theta-token",
			thetaGroup:  "group-slug",
			thetaAPIURL: server.URL + "/v1",
		},
		thetaHTTP: server.Client(),
		state:     state,
	}
	message := slackevents.MessageEvent{
		Channel:   "C123",
		User:      "U123",
		TimeStamp: "123.456",
		Text:      "Hello from Slack",
	}

	if err := b.forwardSlackMessage(context.Background(), message); err != nil {
		t.Fatalf("first forward: %v", err)
	}
	if err := b.forwardSlackMessage(context.Background(), message); err != nil {
		t.Fatalf("duplicate forward: %v", err)
	}
	if requests != 1 {
		t.Fatalf("Theta received %d requests, want 1", requests)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state was not persisted: %v", err)
	}
}
