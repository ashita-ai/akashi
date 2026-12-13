package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/telemetry"
)

// SSEEvent represents a single Postgres LISTEN/NOTIFY notification before
// delivery to SSE subscribers.
type SSEEvent struct {
	Channel string
	Payload string
}

// subscriber tracks an SSE subscriber's channel, org scope, and optional
// per-event authorization predicate. A nil allow function permits all events
// for orgID (used for admin+ subscribers with zero per-event overhead).
type subscriber struct {
	orgID uuid.UUID
	allow func(SSEEvent) bool
}

// Broker fans out Postgres LISTEN/NOTIFY messages to SSE subscribers.
// It runs a background goroutine that calls db.WaitForNotification in a loop
// and sends each payload only to subscribers in the matching org.
type Broker struct {
	db     *storage.DB
	logger *slog.Logger

	mu          sync.RWMutex
	subscribers map[chan []byte]subscriber

	droppedEvents metric.Int64Counter // events dropped due to unparseable org_id or slow subscribers
}

// NewBroker creates a new SSE broker. Call Start to begin listening.
func NewBroker(db *storage.DB, logger *slog.Logger) *Broker {
	meter := telemetry.Meter("akashi/broker")
	dropped, _ := meter.Int64Counter("akashi.broker.dropped_events",
		metric.WithDescription("Events dropped due to unparseable org_id or slow subscribers"),
	)
	return &Broker{
		db:            db,
		logger:        logger,
		subscribers:   make(map[chan []byte]subscriber),
		droppedEvents: dropped,
	}
}

// Start begins listening on the decisions and conflicts channels.
// It blocks, so call it in a goroutine. Returns when ctx is cancelled.
// Each Listen call is retried with exponential backoff (up to 5 attempts)
// to handle transient connection issues during startup.
func (b *Broker) Start(ctx context.Context) {
	// Subscribe to the notification channels with retry.
	for _, ch := range []string{storage.ChannelDecisions, storage.ChannelConflicts} {
		if err := b.listenWithRetry(ctx, ch); err != nil {
			b.logger.Error("broker: failed to listen after retries, giving up",
				"channel", ch, "error", err)
			return
		}
	}

	b.logger.Info("broker: listening for notifications",
		"channels", []string{storage.ChannelDecisions, storage.ChannelConflicts})

	const (
		baseBackoff = 1 * time.Second
		maxBackoff  = 30 * time.Second
	)
	backoff := baseBackoff
	consecutiveErrors := 0

	for {
		channel, payload, err := b.db.WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // Shutting down.
			}
			consecutiveErrors++

			// Exponential backoff with jitter to avoid tight spin during
			// persistent database outages. The storage layer has its own
			// internal reconnect backoff, but if that exhausts its retries
			// we need to pace the outer loop as well.
			jitter := time.Duration(rand.Int64N(int64(backoff / 2))) //nolint:gosec // jitter doesn't need crypto-strength randomness
			sleep := backoff + jitter
			b.logger.Warn("broker: notification error, backing off before retry",
				"error", err,
				"consecutive_errors", consecutiveErrors,
				"backoff", sleep)

			timer := time.NewTimer(sleep)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}

			// Grow backoff for next failure, capped at maxBackoff.
			backoff = min(backoff*2, maxBackoff)

			// Re-issue LISTEN in case the underlying connection was replaced.
			for _, ch := range []string{storage.ChannelDecisions, storage.ChannelConflicts} {
				if listenErr := b.db.Listen(ctx, ch); listenErr != nil {
					if ctx.Err() != nil {
						return
					}
					b.logger.Warn("broker: re-listen failed after reconnect",
						"channel", ch, "error", listenErr)
				}
			}
			continue
		}

		// Success — reset backoff state.
		if consecutiveErrors > 0 {
			b.logger.Info("broker: notification loop recovered",
				"after_errors", consecutiveErrors)
		}
		backoff = baseBackoff
		consecutiveErrors = 0

		// Extract org_id from the notification payload for tenant isolation.
		orgID, ok := extractOrgID(payload)
		if !ok {
			b.logger.Warn("broker: could not extract org_id from notification payload",
				"channel", channel)
		}

		// Format as SSE event.
		event := formatSSE(channel, payload)
		b.broadcastEvent(SSEEvent{Channel: channel, Payload: payload}, event, orgID, ok)
	}
}

// listenWithRetry attempts to subscribe to a Postgres LISTEN channel with
// exponential backoff. Returns nil on success, or the last error after 5 attempts.
func (b *Broker) listenWithRetry(ctx context.Context, ch string) error {
	const maxAttempts = 5
	var err error
	for attempt := range maxAttempts {
		if err = b.db.Listen(ctx, ch); err == nil {
			return nil
		}
		backoff := time.Duration(1<<attempt) * time.Second
		b.logger.Warn("broker: listen failed, retrying",
			"channel", ch, "attempt", attempt+1, "backoff", backoff, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return fmt.Errorf("broker: listen %s failed after %d attempts: %w", ch, maxAttempts, err)
}

// Subscribe returns a channel that receives SSE-formatted events scoped to
// the given org. Only notifications whose payload contains a matching org_id
// are delivered to this subscriber.
func (b *Broker) Subscribe(orgID uuid.UUID) chan []byte {
	return b.SubscribeWithFilter(orgID, nil)
}

// SubscribeWithFilter returns a channel that receives SSE-formatted events
// scoped to the given org and permitted by allow. When allow is nil, all
// events for orgID are delivered (admin+ fast path).
func (b *Broker) SubscribeWithFilter(orgID uuid.UUID, allow func(SSEEvent) bool) chan []byte {
	ch := make(chan []byte, 64) // Buffer to avoid blocking the broadcast loop.
	b.mu.Lock()
	b.subscribers[ch] = subscriber{orgID: orgID, allow: allow}
	b.mu.Unlock()
	return ch
}

// Unsubscribe removes a subscriber channel and closes it.
// The close is performed under the lock to prevent a race with broadcastEvent
// sending on a channel that has been deleted from the map but not yet closed.
func (b *Broker) Unsubscribe(ch chan []byte) {
	b.mu.Lock()
	delete(b.subscribers, ch)
	close(ch)
	b.mu.Unlock()
}

// broadcastToOrg parses the SSE-formatted event and broadcasts it to matching
// subscribers in the given org.
func (b *Broker) broadcastToOrg(event []byte, orgID uuid.UUID, hasOrgID bool) {
	b.broadcastEvent(parseSSEEvent(event), event, orgID, hasOrgID)
}

type filteredSubscriber struct {
	ch    chan []byte
	allow func(SSEEvent) bool
}

// broadcastEvent sends an event only to subscribers belonging to the given org
// whose optional filter predicate allows ev.
// hasOrgID must be true for the event to be routed; false means the org_id
// could not be parsed and the event is dropped rather than leaked to all tenants.
// The zero UUID is a valid org_id (used by the default org in single-tenant
// deployments), so hasOrgID is the authoritative parse-success indicator.
// Slow subscribers that have a full buffer are skipped to prevent one slow
// client from blocking all others.
func (b *Broker) broadcastEvent(ev SSEEvent, event []byte, orgID uuid.UUID, hasOrgID bool) {
	if !hasOrgID {
		b.logger.Warn("broker: dropping event with unparseable org_id")
		if b.droppedEvents != nil {
			b.droppedEvents.Add(context.Background(), 1)
		}
		return
	}

	var toCheck []filteredSubscriber

	b.mu.RLock()
	for ch, sub := range b.subscribers {
		if sub.orgID != orgID {
			continue
		}
		if sub.allow == nil {
			b.trySend(ch, event, orgID)
			continue
		}
		toCheck = append(toCheck, filteredSubscriber{ch: ch, allow: sub.allow})
	}
	b.mu.RUnlock()

	if len(toCheck) == 0 {
		return
	}

	// Evaluate per-subscriber predicates outside b.mu so a grant-cache miss
	// (database lookup) never blocks Subscribe or Unsubscribe.
	var approved []chan []byte
	for _, sub := range toCheck {
		if sub.allow(ev) {
			approved = append(approved, sub.ch)
		}
	}
	if len(approved) == 0 {
		return
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, ch := range approved {
		if _, exists := b.subscribers[ch]; !exists {
			continue
		}
		b.trySend(ch, event, orgID)
	}
}

func (b *Broker) trySend(ch chan []byte, event []byte, orgID uuid.UUID) {
	select {
	case ch <- event:
	default:
		b.logger.Warn("broker: dropped event for slow subscriber",
			"org_id", orgID,
			"buffer_cap", cap(ch),
			"event_size", len(event))
		if b.droppedEvents != nil {
			b.droppedEvents.Add(context.Background(), 1)
		}
	}
}

// newSSEEventFilter builds a per-subscriber SSE event predicate for claims.
//   - admin+: returns nil (unrestricted within org, zero per-event overhead).
//   - nil claims: returns a deny-all predicate (fail-closed).
//   - non-admin (agent/reader): extracts agent identifiers from the event JSON
//     payload and verifies all involved agents against authz.LoadGrantedSet.
//     Events with no recognized agent fields or lookup errors are dropped
//     (fail-closed).
func newSSEEventFilter(
	subCtx context.Context,
	store storage.Store,
	claims *auth.Claims,
	cache *authz.GrantCache,
	logger *slog.Logger,
) func(SSEEvent) bool {
	if claims == nil {
		return func(SSEEvent) bool { return false }
	}
	if model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		return nil
	}

	return func(ev SSEEvent) bool {
		agents, ok := extractEventAgents(ev)
		if !ok || store == nil {
			return false
		}
		checkCtx, cancel := context.WithTimeout(subCtx, 2*time.Second)
		defer cancel()
		granted, err := authz.LoadGrantedSet(checkCtx, store, claims, cache)
		if err != nil {
			if logger != nil {
				logger.Warn("broker: grant lookup failed for SSE subscriber, dropping event",
					"agent_id", claims.AgentID,
					"org_id", claims.OrgID,
					"error", err)
			}
			return false
		}
		return agentsAllowedByGrants(agents, granted)
	}
}

// extractEventAgents parses the JSON payload of an SSE event and returns the
// agent ID(s) involved in the event. Fails closed (returns false) if the JSON
// is malformed or lacks recognized non-empty agent fields:
//   - ChannelConflicts: requires BOTH agent_a and agent_b.
//   - ChannelDecisions: requires agent_id.
//   - Other channels: requires both agent_a & agent_b if either is present,
//     otherwise agent_id.
func extractEventAgents(ev SSEEvent) ([]string, bool) {
	var p struct {
		AgentID string `json:"agent_id"`
		AgentA  string `json:"agent_a"`
		AgentB  string `json:"agent_b"`
	}
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return nil, false
	}

	switch ev.Channel {
	case storage.ChannelConflicts:
		if p.AgentA != "" && p.AgentB != "" {
			return []string{p.AgentA, p.AgentB}, true
		}
		return nil, false
	case storage.ChannelDecisions:
		if p.AgentID != "" {
			return []string{p.AgentID}, true
		}
		return nil, false
	default:
		if p.AgentA != "" || p.AgentB != "" {
			if p.AgentA != "" && p.AgentB != "" {
				return []string{p.AgentA, p.AgentB}, true
			}
			return nil, false
		}
		if p.AgentID != "" {
			return []string{p.AgentID}, true
		}
		return nil, false
	}
}

// agentsAllowedByGrants reports whether every agent in agents is permitted by
// granted (where a nil granted map represents unrestricted/wildcard access).
func agentsAllowedByGrants(agents []string, granted map[string]bool) bool {
	if len(agents) == 0 {
		return false
	}
	if granted == nil {
		return true
	}
	for _, a := range agents {
		if a == "" || !granted[a] {
			return false
		}
	}
	return true
}

// parseSSEEvent extracts the event name and data payload from a formatted SSE
// frame produced by formatSSE.
func parseSSEEvent(raw []byte) SSEEvent {
	var ev SSEEvent
	var dataLines []string
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case strings.HasPrefix(line, "event: "):
			ev.Channel = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
		}
	}
	ev.Payload = strings.Join(dataLines, "\n")
	return ev
}

// extractOrgID parses the notification payload JSON to extract the org_id field.
// Returns (id, true) on success — including when org_id is the zero UUID, which
// is a valid org identifier for single-tenant / default-org deployments.
// Returns (uuid.Nil, false) if the payload is not valid JSON, lacks an org_id
// field, or the value cannot be parsed as a UUID.
func extractOrgID(payload string) (uuid.UUID, bool) {
	var p struct {
		OrgID string `json:"org_id"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return uuid.Nil, false
	}
	if p.OrgID == "" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(p.OrgID)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// formatSSE formats a notification as a Server-Sent Events message.
// Per the SSE spec, each line in a multi-line data field must be
// prefixed with "data: " to avoid desynchronizing the client parser.
func formatSSE(eventType, data string) []byte {
	var buf bytes.Buffer
	buf.WriteString("event: ")
	buf.WriteString(eventType)
	buf.WriteByte('\n')
	for _, line := range strings.Split(data, "\n") {
		buf.WriteString("data: ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}
