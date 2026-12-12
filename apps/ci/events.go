package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	upstream "hanzo.ai/ci"
)

// EventKindRunCompleted is the canonical CI completion event emitted onto /v1/auto/events.
const EventKindRunCompleted = "ci.run.completed"

// RunCompletedEvent is the structured payload emitted to /v1/auto/events when a
// native Factory workflow run reaches a terminal completed state.
type RunCompletedEvent struct {
	Event          string    `json:"event"`
	IdempotencyKey string    `json:"idempotencyKey"`
	Org            string    `json:"org"`
	Repo           string    `json:"repo"`
	RunID          int64     `json:"runId"`
	SHA            string    `json:"sha"`
	Branch         string    `json:"branch,omitempty"`
	Workflow       string    `json:"workflow"`
	Conclusion     string    `json:"conclusion"`
	URL            string    `json:"url,omitempty"`
	Artifacts      []string  `json:"artifacts,omitempty"`
	CompletedAt    time.Time `json:"completedAt"`
}

// RunCompletedKey returns the deterministic idempotency key for a completed run.
func RunCompletedKey(org, repo, sha string, runID int64) string {
	return fmt.Sprintf("%s:%s/%s:%s:%d", EventKindRunCompleted, strings.TrimSpace(org), strings.TrimSpace(repo), strings.TrimSpace(sha), runID)
}

// EventPublisher publishes authenticated, idempotent ci.run.completed events to
// /v1/auto/events. Duplicate observations of the same (org, repo, sha, runID)
// are suppressed safely under concurrent access.
type EventPublisher struct {
	endpoint string
	token    string
	client   *http.Client
	log      *slog.Logger

	mu      sync.Mutex
	emitted map[string]struct{}
}

// NewEventPublisher constructs an authenticated /v1/auto/events publisher.
// Refuses empty endpoint or token so unauthenticated emission is impossible.
func NewEventPublisher(baseURL, bearerToken string, client *http.Client, log *slog.Logger) (*EventPublisher, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	tok := strings.TrimSpace(bearerToken)
	if base == "" {
		return nil, errors.New("ci events: base URL is required")
	}
	if tok == "" {
		return nil, errors.New("ci events: bearer token is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if log == nil {
		log = slog.Default()
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/v1/auto/events") {
		endpoint += "/v1/auto/events"
	}
	return &EventPublisher{
		endpoint: endpoint,
		token:    tok,
		client:   client,
		log:      log,
		emitted:  make(map[string]struct{}),
	}, nil
}

func newEventPublisherFromEnv(log *slog.Logger) *EventPublisher {
	base := strings.TrimSpace(os.Getenv("CI_AUTO_EVENTS_URL"))
	tok := strings.TrimSpace(os.Getenv("CI_AUTO_EVENTS_TOKEN"))
	if base == "" || tok == "" {
		return nil
	}
	p, err := NewEventPublisher(base, tok, nil, log)
	if err != nil {
		return nil
	}
	return p
}

// Publish sends one ci.run.completed event with Bearer auth and Idempotency-Key.
// Returns (true, nil) when published, (false, nil) when already emitted (deduped),
// or (false, err) on transport/HTTP failure (releasing the key so a retry can succeed).
func (p *EventPublisher) Publish(ctx context.Context, ev RunCompletedEvent) (bool, error) {
	if p == nil {
		return false, nil
	}
	if ev.Event == "" {
		ev.Event = EventKindRunCompleted
	}
	if ev.IdempotencyKey == "" {
		ev.IdempotencyKey = RunCompletedKey(ev.Org, ev.Repo, ev.SHA, ev.RunID)
	}
	if ev.CompletedAt.IsZero() {
		ev.CompletedAt = time.Now().UTC()
	}

	p.mu.Lock()
	if _, seen := p.emitted[ev.IdempotencyKey]; seen {
		p.mu.Unlock()
		return false, nil
	}
	p.emitted[ev.IdempotencyKey] = struct{}{}
	p.mu.Unlock()

	body, err := json.Marshal(ev)
	if err != nil {
		p.forget(ev.IdempotencyKey)
		return false, fmt.Errorf("ci events: marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		p.forget(ev.IdempotencyKey)
		return false, fmt.Errorf("ci events: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Idempotency-Key", ev.IdempotencyKey)
	if ev.Org != "" {
		req.Header.Set("X-Org-Id", ev.Org)
	}

	res, err := p.client.Do(req)
	if err != nil {
		p.forget(ev.IdempotencyKey)
		return false, fmt.Errorf("ci events: post %s: %w", p.endpoint, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		p.forget(ev.IdempotencyKey)
		return false, fmt.Errorf("ci events: %s answered HTTP %d", p.endpoint, res.StatusCode)
	}
	return true, nil
}

func (p *EventPublisher) forget(key string) {
	p.mu.Lock()
	delete(p.emitted, key)
	p.mu.Unlock()
}

// ObserveExecution emits ci.run.completed for a completed upstream execution (best-effort, deduped).
func (p *EventPublisher) ObserveExecution(ctx context.Context, ex upstream.Execution) {
	if p == nil || ex.Status != "completed" || ex.ID <= 0 {
		return
	}
	ev := RunCompletedEvent{
		Event:          EventKindRunCompleted,
		IdempotencyKey: RunCompletedKey(ex.Org, ex.Repo, ex.SHA, ex.ID),
		Org:            ex.Org,
		Repo:           ex.Repo,
		RunID:          ex.ID,
		SHA:            ex.SHA,
		Branch:         ex.Branch,
		Workflow:       ex.Workflow,
		Conclusion:     ex.Conclusion,
		URL:            ex.URL,
		CompletedAt:    ex.EndedAt,
	}
	if _, err := p.Publish(ctx, ev); err != nil {
		p.log.Warn("ci events: failed to publish ci.run.completed", "key", ev.IdempotencyKey, "err", err)
	}
}

// ObserveDetail emits ci.run.completed for a completed RunDetail including artifact digests.
func (p *EventPublisher) ObserveDetail(ctx context.Context, d *RunDetail) {
	if p == nil || d == nil || d.Status != "completed" || d.ID <= 0 {
		return
	}
	ev := RunCompletedEvent{
		Event:          EventKindRunCompleted,
		IdempotencyKey: RunCompletedKey(d.Org, d.Repo, d.Commit, d.ID),
		Org:            d.Org,
		Repo:           d.Repo,
		RunID:          d.ID,
		SHA:            d.Commit,
		Branch:         d.Ref,
		Workflow:       d.Workflow,
		Conclusion:     d.Conclusion,
		URL:            d.URL,
		Artifacts:      d.Artifacts,
		CompletedAt:    d.EndedAt,
	}
	if _, err := p.Publish(ctx, ev); err != nil {
		p.log.Warn("ci events: failed to publish ci.run.completed", "key", ev.IdempotencyKey, "err", err)
	}
}
