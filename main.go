package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

const (
	defaultThetaAPIURL = "https://api.theta.dk/v1"
	defaultPollPeriod  = 15 * time.Second
	maxThetaBodyRunes  = 8000
)

type config struct {
	slackBotToken string
	slackAppToken string
	thetaToken    string
	thetaGroup    string
	thetaAPIURL   string
	pollPeriod    time.Duration
	statePath     string
}

type thetaPost struct {
	ID        int64        `json:"id"`
	Author    *thetaAuthor `json:"author"`
	Title     *string      `json:"title"`
	BodyHTML  string       `json:"bodyHtml"`
	Excerpt   string       `json:"excerpt"`
	CreatedAt time.Time    `json:"createdAt"`
	Permalink string       `json:"permalink"`
}

type thetaAuthor struct {
	Name *string `json:"name"`
}

type thetaResponse struct {
	Data []thetaPost `json:"data"`
	Page struct {
		NextCursor *string `json:"nextCursor"`
	} `json:"page"`
	Meta struct {
		State     string `json:"state"`
		Unchanged bool   `json:"unchanged"`
	} `json:"meta"`
}

type bridgeState struct {
	Initialized     bool            `json:"initialized"`
	BaselineAt      time.Time       `json:"baselineAt"`
	ThetaState      string          `json:"thetaState,omitempty"`
	ThetaPostIDs    map[int64]bool  `json:"thetaPostIds"`
	SlackMessageIDs map[string]bool `json:"slackMessageIds"`
	mu              sync.Mutex
	path            string
}

type bridge struct {
	cfg          config
	slack        *slack.Client
	thetaHTTP    *http.Client
	state        *bridgeState
	slackChannel string
}

var htmlTags = regexp.MustCompile(`<[^>]*>`)

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}

	state, err := loadState(cfg.statePath)
	if err != nil {
		log.Fatal(err)
	}

	slackAPI := slack.New(cfg.slackBotToken, slack.OptionAppLevelToken(cfg.slackAppToken))
	socket := socketmode.New(slackAPI)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	b := &bridge{
		cfg:       cfg,
		slack:     slackAPI,
		thetaHTTP: &http.Client{Timeout: 20 * time.Second},
		state:     state,
	}

	channel, err := findSlackChannel(ctx, slackAPI, "theta")
	if err != nil {
		log.Fatal(err)
	}
	b.slackChannel = channel
	log.Printf("Bridging Theta group %q to Slack channel #theta", cfg.thetaGroup)

	go b.pollTheta(ctx)
	go b.handleSlackEvents(ctx, socket)
	go socket.Run()
	<-ctx.Done()
}

func loadConfig() (config, error) {
	cfg := config{
		slackBotToken: strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN")),
		slackAppToken: strings.TrimSpace(os.Getenv("SLACK_APP_TOKEN")),
		thetaToken:    strings.TrimSpace(os.Getenv("THETA_BEARER_TOKEN")),
		thetaGroup:    strings.TrimSpace(os.Getenv("THETA_GROUP_REF")),
		thetaAPIURL:   strings.TrimRight(strings.TrimSpace(os.Getenv("THETA_API_URL")), "/"),
		statePath:     strings.TrimSpace(os.Getenv("STATE_FILE")),
		pollPeriod:    defaultPollPeriod,
	}
	if cfg.slackBotToken == "" || cfg.slackAppToken == "" || cfg.thetaToken == "" || cfg.thetaGroup == "" {
		return config{}, errors.New("SLACK_BOT_TOKEN, SLACK_APP_TOKEN, THETA_BEARER_TOKEN, and THETA_GROUP_REF are required")
	}
	if !strings.HasPrefix(cfg.slackBotToken, "xoxb-") || !strings.HasPrefix(cfg.slackAppToken, "xapp-") {
		return config{}, errors.New("Slack tokens must use the xoxb- (bot) and xapp- (app) token formats")
	}
	if cfg.thetaAPIURL == "" {
		cfg.thetaAPIURL = defaultThetaAPIURL
	}
	if cfg.statePath == "" {
		cfg.statePath = "bridge-state.json"
	}
	if raw := strings.TrimSpace(os.Getenv("POLL_INTERVAL")); raw != "" {
		period, err := time.ParseDuration(raw)
		if err != nil || period < time.Second {
			return config{}, errors.New("POLL_INTERVAL must be a duration of at least 1s")
		}
		cfg.pollPeriod = period
	}
	return cfg, nil
}

func loadState(path string) (*bridgeState, error) {
	state := &bridgeState{
		ThetaPostIDs:    make(map[int64]bool),
		SlackMessageIDs: make(map[string]bool),
		path:            path,
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("decode state file: %w", err)
	}
	if state.ThetaPostIDs == nil {
		state.ThetaPostIDs = make(map[int64]bool)
	}
	if state.SlackMessageIDs == nil {
		state.SlackMessageIDs = make(map[string]bool)
	}
	state.path = path
	return state, nil
}

func (s *bridgeState) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace state file: %w", err)
	}
	return nil
}

func (b *bridge) pollTheta(ctx context.Context) {
	ticker := time.NewTicker(b.cfg.pollPeriod)
	defer ticker.Stop()
	for {
		b.state.mu.Lock()
		initialized := b.state.Initialized
		b.state.mu.Unlock()
		if !initialized {
			if err := b.initializeTheta(ctx); err != nil {
				log.Printf("initialize Theta polling: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := b.pollThetaOnce(ctx); err != nil {
				log.Printf("poll Theta: %v", err)
			}
		}
	}
}

func (b *bridge) initializeTheta(ctx context.Context) error {
	b.state.mu.Lock()
	initialized := b.state.Initialized
	b.state.mu.Unlock()
	if initialized {
		return nil
	}

	baselineAt := time.Now().UTC()
	response, err := b.getThetaPosts(ctx, "", "")
	if err != nil {
		return err
	}
	b.state.mu.Lock()
	for _, post := range response.Data {
		b.state.ThetaPostIDs[post.ID] = true
	}
	b.state.ThetaState = response.Meta.State
	b.state.BaselineAt = baselineAt
	b.state.Initialized = true
	b.state.mu.Unlock()
	if err := b.state.save(); err != nil {
		return err
	}
	log.Printf("Theta baseline set; existing posts will not be crossposted")
	return nil
}

func (b *bridge) pollThetaOnce(ctx context.Context) error {
	b.state.mu.Lock()
	currentState := b.state.ThetaState
	baselineAt := b.state.BaselineAt
	b.state.mu.Unlock()

	response, err := b.getThetaPosts(ctx, currentState, "")
	if err != nil {
		return err
	}
	if response.Meta.Unchanged {
		return nil
	}
	nextState := response.Meta.State

	for {
		for _, post := range response.Data {
			if post.CreatedAt.Before(baselineAt) {
				b.state.mu.Lock()
				if nextState != "" {
					b.state.ThetaState = nextState
				}
				b.state.mu.Unlock()
				return b.state.save()
			}
			if err := b.forwardThetaPost(ctx, post); err != nil {
				return err
			}
		}
		if response.Page.NextCursor == nil || *response.Page.NextCursor == "" {
			break
		}
		response, err = b.getThetaPosts(ctx, "", *response.Page.NextCursor)
		if err != nil {
			return err
		}
	}
	b.state.mu.Lock()
	if nextState != "" {
		b.state.ThetaState = nextState
	}
	b.state.mu.Unlock()
	return b.state.save()
}

func (b *bridge) getThetaPosts(ctx context.Context, state, cursor string) (thetaResponse, error) {
	query := url.Values{"sort": {"newest"}, "limit": {"100"}}
	if state != "" {
		query.Set("ifChanged", state)
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	endpoint := b.cfg.thetaAPIURL + "/groups/" + url.PathEscape(b.cfg.thetaGroup) + "/posts?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return thetaResponse{}, err
	}
	req.Header.Set("X-Theta-Client", "theta-slack-bridge/0.1.0")
	if b.cfg.thetaToken != "" {
		req.Header.Set("Authorization", "Bearer "+b.cfg.thetaToken)
	}
	resp, err := b.thetaHTTP.Do(req)
	if err != nil {
		return thetaResponse{}, fmt.Errorf("request Theta posts: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return thetaResponse{}, fmt.Errorf("Theta returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var result thetaResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return thetaResponse{}, fmt.Errorf("decode Theta posts: %w", err)
	}
	return result, nil
}

func (b *bridge) forwardThetaPost(ctx context.Context, post thetaPost) error {
	b.state.mu.Lock()
	if b.state.ThetaPostIDs[post.ID] {
		b.state.mu.Unlock()
		return nil
	}
	b.state.mu.Unlock()

	body := plainText(post.BodyHTML)
	if post.Title != nil && strings.TrimSpace(*post.Title) != "" {
		body = strings.TrimSpace(*post.Title) + "\n\n" + body
	}
	if strings.HasPrefix(body, "From Slack #theta") {
		b.state.mu.Lock()
		b.state.ThetaPostIDs[post.ID] = true
		b.state.mu.Unlock()
		return b.state.save()
	}
	if strings.TrimSpace(body) == "" {
		body = post.Excerpt
	}
	if post.Author != nil && post.Author.Name != nil && strings.TrimSpace(*post.Author.Name) != "" {
		body = fmt.Sprintf("*Theta — %s*\n%s", *post.Author.Name, body)
	} else {
		body = "Theta\n" + body
	}
	if post.Permalink != "" {
		body += "\n" + post.Permalink
	}
	if _, _, err := b.slack.PostMessageContext(ctx, b.slackChannel, slack.MsgOptionText(body, false)); err != nil {
		return fmt.Errorf("forward Theta post %d to Slack: %w", post.ID, err)
	}
	b.state.mu.Lock()
	b.state.ThetaPostIDs[post.ID] = true
	b.state.mu.Unlock()
	if err := b.state.save(); err != nil {
		return err
	}
	log.Printf("Forwarded Theta post %d to Slack", post.ID)
	return nil
}

func (b *bridge) handleSlackEvents(ctx context.Context, socket *socketmode.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-socket.Events:
			if !ok {
				return
			}
			if event.Type != socketmode.EventTypeEventsAPI {
				switch event.Type {
				case socketmode.EventTypeConnected:
					log.Printf("Connected to Slack Socket Mode")
				case socketmode.EventTypeConnectionError, socketmode.EventTypeInvalidAuth,
					socketmode.EventTypeIncomingError, socketmode.EventTypeErrorWriteFailed,
					socketmode.EventTypeErrorBadMessage:
					log.Printf("Slack Socket Mode %s: %v", event.Type, event.Data)
				}
				continue
			}
			apiEvent, ok := event.Data.(slackevents.EventsAPIEvent)
			if !ok {
				log.Printf("unexpected Slack Events API payload: %T", event.Data)
				continue
			}
			socket.Ack(*event.Request)
			if apiEvent.Type != slackevents.CallbackEvent {
				continue
			}
			message, ok := apiEvent.InnerEvent.Data.(*slackevents.MessageEvent)
			if !ok || message.Channel != b.slackChannel || message.User == "" || message.BotID != "" || message.SubType != "" {
				continue
			}
			if err := b.forwardSlackMessage(ctx, *message); err != nil {
				log.Printf("forward Slack message %s to Theta: %v", message.TimeStamp, err)
			}
		}
	}
}

func (b *bridge) forwardSlackMessage(ctx context.Context, message slackevents.MessageEvent) error {
	if strings.TrimSpace(message.Text) == "" {
		return nil
	}
	b.state.mu.Lock()
	if b.state.SlackMessageIDs[message.TimeStamp] {
		b.state.mu.Unlock()
		return nil
	}
	b.state.mu.Unlock()

	text := truncateRunes(strings.TrimSpace(message.Text), maxThetaBodyRunes-256)
	body := fmt.Sprintf("From Slack #theta (@%s):\n\n%s", message.User, text)
	payload, err := json.Marshal(map[string]string{"bodyMarkdown": body})
	if err != nil {
		return err
	}
	endpoint := b.cfg.thetaAPIURL + "/groups/" + url.PathEscape(b.cfg.thetaGroup) + "/posts"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Theta-Client", "theta-slack-bridge/0.1.0")
	req.Header.Set("Authorization", "Bearer "+b.cfg.thetaToken)
	req.Header.Set("Idempotency-Key", idempotencyKey(message.Channel, message.TimeStamp))

	resp, err := b.thetaHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("request Theta create post: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Theta returned %s: %s", resp.Status, strings.TrimSpace(string(responseBody)))
	}
	b.state.mu.Lock()
	b.state.SlackMessageIDs[message.TimeStamp] = true
	b.state.mu.Unlock()
	if err := b.state.save(); err != nil {
		return err
	}
	log.Printf("Forwarded Slack message %s to Theta", message.TimeStamp)
	return nil
}

func findSlackChannel(ctx context.Context, api *slack.Client, name string) (string, error) {
	cursor := ""
	for {
		channels, nextCursor, err := api.GetConversationsContext(ctx, &slack.GetConversationsParameters{
			Types:           []string{"public_channel", "private_channel"},
			Limit:           1000,
			Cursor:          cursor,
			ExcludeArchived: true,
		})
		if err != nil {
			return "", fmt.Errorf("list Slack channels: %w", err)
		}
		for _, channel := range channels {
			if channel.Name == name {
				return channel.ID, nil
			}
		}
		if nextCursor == "" {
			return "", fmt.Errorf("Slack channel #%s not found; invite the bot and grant channels:read (and groups:read for private channels)", name)
		}
		cursor = nextCursor
	}
}

func plainText(value string) string {
	value = strings.ReplaceAll(value, "<br>", "\n")
	value = strings.ReplaceAll(value, "<br/>", "\n")
	value = strings.ReplaceAll(value, "<br />", "\n")
	value = strings.ReplaceAll(value, "</p>", "\n\n")
	value = htmlTags.ReplaceAllString(value, "")
	return strings.TrimSpace(html.UnescapeString(value))
}

func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit]) + "\n\n[truncated]"
}

func idempotencyKey(channel, timestamp string) string {
	sum := sha256.Sum256([]byte(channel + ":" + timestamp))
	return "slack-" + hex.EncodeToString(sum[:])
}
