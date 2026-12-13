package server

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// testLogger returns a logger for tests that discards output.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestBrokerFanOut(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	// Subscribe two clients in the same org.
	ch1 := broker.Subscribe(orgID)
	ch2 := broker.Subscribe(orgID)

	// Broadcast an event to that org.
	event := formatSSE("akashi_decisions", `{"decision_id":"abc"}`)
	broker.broadcastToOrg(event, orgID, true)

	// Both should receive it.
	select {
	case got := <-ch1:
		if string(got) != string(event) {
			t.Errorf("ch1: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ch1: timed out waiting for event")
	}

	select {
	case got := <-ch2:
		if string(got) != string(event) {
			t.Errorf("ch2: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ch2: timed out waiting for event")
	}

	// Unsubscribe ch1, broadcast again — only ch2 should receive.
	broker.Unsubscribe(ch1)
	event2 := formatSSE("akashi_decisions", `{"decision_id":"def"}`)
	broker.broadcastToOrg(event2, orgID, true)

	select {
	case got := <-ch2:
		if string(got) != string(event2) {
			t.Errorf("ch2: got %q, want %q", got, event2)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ch2: timed out waiting for event after ch1 unsubscribed")
	}

	broker.Unsubscribe(ch2)
}

func TestBrokerOrgIsolation(t *testing.T) {
	org1 := uuid.New()
	org2 := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	ch1 := broker.Subscribe(org1)
	ch2 := broker.Subscribe(org2)

	// Broadcast to org1 only.
	event := formatSSE("akashi_decisions", `{"decision_id":"abc"}`)
	broker.broadcastToOrg(event, org1, true)

	// ch1 (org1) should receive it.
	select {
	case got := <-ch1:
		if string(got) != string(event) {
			t.Errorf("ch1: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ch1: timed out waiting for event")
	}

	// ch2 (org2) should NOT receive it.
	select {
	case got := <-ch2:
		t.Fatalf("ch2 (different org) received event it should not have: %q", got)
	case <-time.After(50 * time.Millisecond):
		// Expected: no event for org2.
	}

	broker.Unsubscribe(ch1)
	broker.Unsubscribe(ch2)
}

func TestBrokerDropsUnparseableOrgEvents(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	ch := broker.Subscribe(orgID)

	// Broadcast with hasOrgID=false — event must be dropped, not leaked to subscribers.
	event := formatSSE("akashi_decisions", `{"decision_id":"abc"}`)
	broker.broadcastToOrg(event, uuid.Nil, false)

	select {
	case got := <-ch:
		t.Fatalf("subscriber received event that should have been dropped: %q", got)
	case <-time.After(50 * time.Millisecond):
		// Expected: event dropped.
	}

	broker.Unsubscribe(ch)
}

// TestBrokerZeroUUIDOrg verifies that the zero UUID is treated as a valid org
// identifier (used by single-tenant / default-org deployments) and events are
// delivered when hasOrgID=true, regardless of whether orgID is uuid.Nil.
func TestBrokerZeroUUIDOrg(t *testing.T) {
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	// Subscribe a client whose org IS the zero UUID (default org).
	ch := broker.Subscribe(uuid.Nil)

	event := formatSSE("akashi_conflicts", `{"org_id":"00000000-0000-0000-0000-000000000000"}`)
	broker.broadcastToOrg(event, uuid.Nil, true) // hasOrgID=true: parse succeeded

	select {
	case got := <-ch:
		if string(got) != string(event) {
			t.Errorf("zero-UUID org: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("zero-UUID org subscriber did not receive event")
	}

	broker.Unsubscribe(ch)
}

func TestExtractOrgID(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantID  uuid.UUID
		wantOK  bool
	}{
		{
			name:    "valid org_id",
			payload: `{"org_id":"550e8400-e29b-41d4-a716-446655440000","decision_id":"abc"}`,
			wantID:  uuid.MustParse("550e8400-e29b-41d4-a716-446655440000"),
			wantOK:  true,
		},
		{
			// The zero UUID is a valid org_id for single-tenant / default-org deployments.
			// extractOrgID must return (uuid.Nil, true) — not (uuid.Nil, false).
			name:    "zero UUID org_id",
			payload: `{"org_id":"00000000-0000-0000-0000-000000000000"}`,
			wantID:  uuid.Nil,
			wantOK:  true,
		},
		{
			name:    "missing org_id",
			payload: `{"decision_id":"abc"}`,
			wantID:  uuid.Nil,
			wantOK:  false,
		},
		{
			name:    "invalid JSON",
			payload: `not json`,
			wantID:  uuid.Nil,
			wantOK:  false,
		},
		{
			name:    "empty org_id string",
			payload: `{"org_id":"","decision_id":"abc"}`,
			wantID:  uuid.Nil,
			wantOK:  false,
		},
		{
			name:    "malformed UUID",
			payload: `{"org_id":"not-a-uuid"}`,
			wantID:  uuid.Nil,
			wantOK:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotID, gotOK := extractOrgID(tt.payload)
			if gotID != tt.wantID || gotOK != tt.wantOK {
				t.Errorf("extractOrgID(%q) = (%v, %v), want (%v, %v)",
					tt.payload, gotID, gotOK, tt.wantID, tt.wantOK)
			}
		})
	}
}

func TestFormatSSE(t *testing.T) {
	got := string(formatSSE("akashi_decisions", `{"id":"123"}`))
	want := "event: akashi_decisions\ndata: {\"id\":\"123\"}\n\n"
	if got != want {
		t.Errorf("formatSSE single-line: got %q, want %q", got, want)
	}

	// Multi-line payloads: each line must be prefixed with "data: " per the SSE spec.
	gotMulti := string(formatSSE("test", "line1\nline2\nline3"))
	wantMulti := "event: test\ndata: line1\ndata: line2\ndata: line3\n\n"
	if gotMulti != wantMulti {
		t.Errorf("formatSSE multi-line: got %q, want %q", gotMulti, wantMulti)
	}
}

func TestBrokerSlowSubscriber(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	// Create a slow subscriber (small buffer that we won't read from).
	slow := broker.Subscribe(orgID)
	fast := broker.Subscribe(orgID)

	// Fill the slow subscriber's buffer.
	for range 65 {
		broker.broadcastToOrg(formatSSE("test", "fill"), orgID, true)
	}

	// Fast subscriber should still get events.
	event := formatSSE("test", "after-fill")
	broker.broadcastToOrg(event, orgID, true)

	select {
	case <-fast:
		// Got a buffered event — fast subscriber is not blocked.
	case <-time.After(100 * time.Millisecond):
		t.Fatal("fast subscriber should receive events even when slow subscriber is blocked")
	}

	broker.Unsubscribe(slow)
	broker.Unsubscribe(fast)
}

func TestBrokerClose(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	ch := broker.Subscribe(orgID)

	// Verify the channel is open by confirming we can send to it without panic.
	event := formatSSE("test", `{"id":"close-test"}`)
	broker.broadcastToOrg(event, orgID, true)

	select {
	case got := <-ch:
		if string(got) != string(event) {
			t.Errorf("got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for event before close")
	}

	// Unsubscribe closes the channel.
	broker.Unsubscribe(ch)

	// Reading from a closed channel returns the zero value immediately.
	// Verify the channel is closed by attempting a non-blocking receive.
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected channel to be closed after Unsubscribe, but received a value")
		}
		// ok == false means the channel is closed. This is the expected path.
	case <-time.After(100 * time.Millisecond):
		t.Fatal("channel was not closed after Unsubscribe")
	}

	// Verify the subscriber was removed from the map.
	broker.mu.RLock()
	_, exists := broker.subscribers[ch]
	broker.mu.RUnlock()
	if exists {
		t.Fatal("subscriber should be removed from map after Unsubscribe")
	}
}

func TestBrokerConcurrentSubscribe(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	const numGoroutines = 50
	channels := make([]chan []byte, numGoroutines)

	// Subscribe from multiple goroutines concurrently.
	var wg sync.WaitGroup
	for i := range numGoroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			channels[idx] = broker.Subscribe(orgID)
		}(i)
	}
	wg.Wait()

	// Verify all subscriptions were registered.
	broker.mu.RLock()
	count := len(broker.subscribers)
	broker.mu.RUnlock()
	if count != numGoroutines {
		t.Fatalf("expected %d subscribers, got %d", numGoroutines, count)
	}

	// Broadcast an event and verify all subscribers receive it.
	event := formatSSE("test", `{"concurrent":"true"}`)
	broker.broadcastToOrg(event, orgID, true)

	for i, ch := range channels {
		select {
		case got := <-ch:
			if string(got) != string(event) {
				t.Errorf("channel %d: got %q, want %q", i, got, event)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("channel %d: timed out waiting for event", i)
		}
	}

	// Unsubscribe all concurrently.
	for i := range numGoroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			broker.Unsubscribe(channels[idx])
		}(i)
	}
	wg.Wait()

	// Verify all subscribers were removed.
	broker.mu.RLock()
	remaining := len(broker.subscribers)
	broker.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 subscribers after cleanup, got %d", remaining)
	}
}

func TestNewBrokerInitializesFields(t *testing.T) {
	// NewBroker requires a real DB for the field assignment but we can test
	// the struct construction by verifying the broker is usable after creation.
	// We pass nil for db since we won't call Start (which needs the DB).
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	// Verify the broker is functional: subscribe, broadcast, unsubscribe.
	orgID := uuid.New()
	ch := broker.Subscribe(orgID)

	broker.mu.RLock()
	count := len(broker.subscribers)
	broker.mu.RUnlock()
	if count != 1 {
		t.Fatalf("expected 1 subscriber, got %d", count)
	}

	broker.Unsubscribe(ch)

	broker.mu.RLock()
	count = len(broker.subscribers)
	broker.mu.RUnlock()
	if count != 0 {
		t.Fatalf("expected 0 subscribers after unsubscribe, got %d", count)
	}
}

func TestBrokerBroadcastMultipleOrgs(t *testing.T) {
	// Verify that broadcasting to one org doesn't affect subscribers in other orgs,
	// even when multiple orgs have subscribers.
	org1 := uuid.New()
	org2 := uuid.New()
	org3 := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	ch1 := broker.Subscribe(org1)
	ch2 := broker.Subscribe(org2)
	ch3 := broker.Subscribe(org3)
	defer broker.Unsubscribe(ch1)
	defer broker.Unsubscribe(ch2)
	defer broker.Unsubscribe(ch3)

	// Broadcast to org2 only.
	event := formatSSE("akashi_decisions", `{"target":"org2"}`)
	broker.broadcastToOrg(event, org2, true)

	// Only ch2 should receive it.
	select {
	case got := <-ch2:
		if string(got) != string(event) {
			t.Errorf("ch2: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ch2: timed out")
	}

	// ch1 and ch3 should not receive anything.
	select {
	case <-ch1:
		t.Fatal("ch1 received event meant for org2")
	case <-ch3:
		t.Fatal("ch3 received event meant for org2")
	case <-time.After(50 * time.Millisecond):
		// Expected.
	}
}

func TestBrokerMultipleSubscribersSameOrg(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	const numSubs = 5
	channels := make([]chan []byte, numSubs)
	for i := range numSubs {
		channels[i] = broker.Subscribe(orgID)
	}

	event := formatSSE("test", `{"multi":"sub"}`)
	broker.broadcastToOrg(event, orgID, true)

	// All subscribers in the same org should receive the event.
	for i, ch := range channels {
		select {
		case got := <-ch:
			if string(got) != string(event) {
				t.Errorf("channel %d: got %q, want %q", i, got, event)
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("channel %d: timed out", i)
		}
	}

	// Unsubscribe one in the middle and verify others still work.
	broker.Unsubscribe(channels[2])
	event2 := formatSSE("test", `{"after":"unsub"}`)
	broker.broadcastToOrg(event2, orgID, true)

	for i, ch := range channels {
		if i == 2 {
			continue // This one was unsubscribed.
		}
		select {
		case got := <-ch:
			if string(got) != string(event2) {
				t.Errorf("channel %d after unsub: got %q, want %q", i, got, event2)
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("channel %d after unsub: timed out", i)
		}
	}

	// Clean up remaining.
	for i, ch := range channels {
		if i != 2 {
			broker.Unsubscribe(ch)
		}
	}
}

func TestBrokerDropsEventForFullBuffer(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	ch := broker.Subscribe(orgID)
	defer broker.Unsubscribe(ch)

	// Fill the channel buffer completely (buffer size is 64).
	for range cap(ch) {
		broker.broadcastToOrg(formatSSE("test", "fill"), orgID, true)
	}

	// The next broadcast should be dropped without blocking.
	done := make(chan struct{})
	go func() {
		broker.broadcastToOrg(formatSSE("test", "overflow"), orgID, true)
		close(done)
	}()

	select {
	case <-done:
		// broadcastToOrg returned without blocking — the overflow event was dropped.
	case <-time.After(1 * time.Second):
		t.Fatal("broadcastToOrg blocked on full buffer — slow subscriber should not block broadcast")
	}
}

func TestFormatSSEEmptyData(t *testing.T) {
	got := string(formatSSE("ping", ""))
	want := "event: ping\ndata: \n\n"
	if got != want {
		t.Errorf("formatSSE empty data: got %q, want %q", got, want)
	}
}

// TestNewBroker exercises the actual NewBroker constructor, which initializes
// the OTel metrics counter. We pass nil for db since we only test
// construction — Start is not called.
func TestNewBroker(t *testing.T) {
	logger := testLogger()
	broker := NewBroker(nil, logger)

	if broker == nil {
		t.Fatal("NewBroker returned nil")
		return
	}
	if broker.logger != logger {
		t.Error("NewBroker did not set logger")
	}
	if broker.subscribers == nil {
		t.Error("NewBroker did not initialize subscribers map")
	}

	// Verify the constructed broker is fully functional: subscribe, broadcast, unsubscribe.
	orgID := uuid.New()
	ch := broker.Subscribe(orgID)

	event := formatSSE("test", `{"new_broker":"true"}`)
	broker.broadcastToOrg(event, orgID, true)

	select {
	case got := <-ch:
		if string(got) != string(event) {
			t.Errorf("NewBroker subscriber: got %q, want %q", got, event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("NewBroker subscriber: timed out waiting for event")
	}

	broker.Unsubscribe(ch)

	broker.mu.RLock()
	count := len(broker.subscribers)
	broker.mu.RUnlock()
	if count != 0 {
		t.Fatalf("expected 0 subscribers after unsubscribe, got %d", count)
	}
}

// TestNewBrokerDroppedEventsMetric verifies that the droppedEvents counter
// from NewBroker does not panic when Add is called (i.e., the OTel meter
// was initialized successfully).
func TestNewBrokerDroppedEventsMetric(t *testing.T) {
	broker := NewBroker(nil, testLogger())

	// droppedEvents should be non-nil after NewBroker.
	if broker.droppedEvents == nil {
		t.Fatal("NewBroker did not initialize droppedEvents counter")
	}

	// broadcastToOrg with hasOrgID=false should increment the counter without panic.
	broker.broadcastToOrg(formatSSE("test", "drop"), uuid.Nil, false)
}

// TestBrokerListenWithRetry_ContextCancelled is intentionally omitted because
// listenWithRetry calls b.db.Listen which requires a real storage.DB.
// The listenWithRetry code path is exercised via integration tests that use
// the full server setup.

type mockSSEGrantStore struct {
	storage.Store
	agents   map[string]model.Agent
	grants   map[uuid.UUID]map[string]bool // grantee UUID -> granted agent IDs
	wildcard map[uuid.UUID]bool
	err      error
}

func (m *mockSSEGrantStore) HasAccess(_ context.Context, _, granteeID uuid.UUID, _, resourceID, _ string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	if resourceID == "*" {
		return m.wildcard[granteeID], nil
	}
	return m.grants[granteeID][resourceID], nil
}

func (m *mockSSEGrantStore) GetAgentByAgentID(_ context.Context, _ uuid.UUID, agentID string) (model.Agent, error) {
	if m.err != nil {
		return model.Agent{}, m.err
	}
	a, ok := m.agents[agentID]
	if !ok {
		return model.Agent{}, storage.ErrNotFound
	}
	return a, nil
}

func (m *mockSSEGrantStore) ListAgentIDsBySharedTags(_ context.Context, _ uuid.UUID, _ []string) ([]string, error) {
	if m.err != nil {
		return nil, m.err
	}
	return nil, nil
}

func (m *mockSSEGrantStore) ListGrantedAgentIDs(_ context.Context, _, granteeID uuid.UUID, _ string) (map[string]bool, error) {
	if m.err != nil {
		return nil, m.err
	}
	out := make(map[string]bool)
	for k, v := range m.grants[granteeID] {
		out[k] = v
	}
	return out, nil
}

func TestBrokerPerSubscriberGrantFiltering(t *testing.T) {
	orgID := uuid.New()
	broker := &Broker{
		subscribers: make(map[chan []byte]subscriber),
		logger:      testLogger(),
	}

	adminSubject := uuid.New()
	agentASubject := uuid.New()
	readerSubject := uuid.New()

	store := &mockSSEGrantStore{
		agents: map[string]model.Agent{
			"agent-a":  {ID: agentASubject, AgentID: "agent-a", OrgID: orgID, Role: model.RoleAgent},
			"reader-1": {ID: readerSubject, AgentID: "reader-1", OrgID: orgID, Role: model.RoleReader},
		},
		grants: map[uuid.UUID]map[string]bool{
			// agent-a can see itself (implicit) + agent-b (explicit grant), NOT agent-c.
			agentASubject: {"agent-b": true},
			// reader-1 has NO grants to any agent.
			readerSubject: {},
		},
	}

	grantCache := authz.NewGrantCache(30 * time.Second)
	ctx := context.Background()

	adminClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: adminSubject.String()}, AgentID: "admin", OrgID: orgID, Role: model.RoleAdmin}
	agentAClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: agentASubject.String()}, AgentID: "agent-a", OrgID: orgID, Role: model.RoleAgent}
	readerClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: readerSubject.String()}, AgentID: "reader-1", OrgID: orgID, Role: model.RoleReader}

	adminFilter := newSSEEventFilter(ctx, store, adminClaims, grantCache, testLogger())
	assert.Nil(t, adminFilter, "admin+ subscriber must use nil filter for zero-overhead org broadcast")

	agentAFilter := newSSEEventFilter(ctx, store, agentAClaims, grantCache, testLogger())
	require.NotNil(t, agentAFilter)

	readerFilter := newSSEEventFilter(ctx, store, readerClaims, grantCache, testLogger())
	require.NotNil(t, readerFilter)

	adminCh := broker.SubscribeWithFilter(orgID, adminFilter)
	agentACh := broker.SubscribeWithFilter(orgID, agentAFilter)
	readerCh := broker.SubscribeWithFilter(orgID, readerFilter)
	defer broker.Unsubscribe(adminCh)
	defer broker.Unsubscribe(agentACh)
	defer broker.Unsubscribe(readerCh)

	expectReceive := func(t *testing.T, ch chan []byte, label string, wantSubstr string) {
		t.Helper()
		select {
		case got := <-ch:
			assert.Contains(t, string(got), wantSubstr, "%s received unexpected payload", label)
		case <-time.After(150 * time.Millisecond):
			t.Fatalf("%s: timed out waiting for event containing %q", label, wantSubstr)
		}
	}
	expectDropped := func(t *testing.T, ch chan []byte, label string) {
		t.Helper()
		select {
		case got := <-ch:
			t.Fatalf("%s: expected event to be dropped, but received %q", label, string(got))
		case <-time.After(40 * time.Millisecond):
		}
	}

	send := func(channel, payload string) {
		ev := SSEEvent{Channel: channel, Payload: payload}
		broker.broadcastEvent(ev, formatSSE(channel, payload), orgID, true)
	}

	t.Run("decision for agent-a reaches admin and agent-a, dropped for ungranted reader", func(t *testing.T) {
		send(storage.ChannelDecisions, fmt.Sprintf(`{"org_id":%q,"decision_id":"d1","agent_id":"agent-a"}`, orgID))
		expectReceive(t, adminCh, "admin", `"d1"`)
		expectReceive(t, agentACh, "agent-a", `"d1"`)
		expectDropped(t, readerCh, "reader")
	})

	t.Run("decision for granted agent-b reaches admin and agent-a, dropped for ungranted reader", func(t *testing.T) {
		send(storage.ChannelDecisions, fmt.Sprintf(`{"org_id":%q,"decision_id":"d2","agent_id":"agent-b"}`, orgID))
		expectReceive(t, adminCh, "admin", `"d2"`)
		expectReceive(t, agentACh, "agent-a", `"d2"`)
		expectDropped(t, readerCh, "reader")
	})

	t.Run("decision for ungranted agent-c reaches only admin", func(t *testing.T) {
		send(storage.ChannelDecisions, fmt.Sprintf(`{"org_id":%q,"decision_id":"d3","agent_id":"agent-c"}`, orgID))
		expectReceive(t, adminCh, "admin", `"d3"`)
		expectDropped(t, agentACh, "agent-a")
		expectDropped(t, readerCh, "reader")
	})

	t.Run("conflict between agent-a and granted agent-b reaches admin and agent-a, dropped for reader", func(t *testing.T) {
		send(storage.ChannelConflicts, fmt.Sprintf(`{"org_id":%q,"conflict_id":"c1","agent_a":"agent-a","agent_b":"agent-b"}`, orgID))
		expectReceive(t, adminCh, "admin", `"c1"`)
		expectReceive(t, agentACh, "agent-a", `"c1"`)
		expectDropped(t, readerCh, "reader")
	})

	t.Run("conflict involving ungranted agent-c reaches only admin", func(t *testing.T) {
		send(storage.ChannelConflicts, fmt.Sprintf(`{"org_id":%q,"conflict_id":"c2","agent_a":"agent-a","agent_b":"agent-c"}`, orgID))
		expectReceive(t, adminCh, "admin", `"c2"`)
		expectDropped(t, agentACh, "agent-a")
		expectDropped(t, readerCh, "reader")
	})

	t.Run("payload without recognized agent fields fails closed for non-admins", func(t *testing.T) {
		send(storage.ChannelConflicts, fmt.Sprintf(`{"org_id":%q,"source":"scorer"}`, orgID))
		expectReceive(t, adminCh, "admin", `"scorer"`)
		expectDropped(t, agentACh, "agent-a")
		expectDropped(t, readerCh, "reader")

		send(storage.ChannelDecisions, fmt.Sprintf(`{"org_id":%q,"source":"assess","decision_id":"d4"}`, orgID))
		expectReceive(t, adminCh, "admin", `"assess"`)
		expectDropped(t, agentACh, "agent-a")
		expectDropped(t, readerCh, "reader")
	})
}

func TestExtractEventAgents_FailClosed(t *testing.T) {
	tests := []struct {
		name       string
		ev         SSEEvent
		wantAgents []string
		wantOK     bool
	}{
		{
			name:       "decision with agent_id",
			ev:         SSEEvent{Channel: storage.ChannelDecisions, Payload: `{"agent_id":"alice"}`},
			wantAgents: []string{"alice"},
			wantOK:     true,
		},
		{
			name:   "decision missing agent_id fails closed",
			ev:     SSEEvent{Channel: storage.ChannelDecisions, Payload: `{"decision_id":"123"}`},
			wantOK: false,
		},
		{
			name:       "conflict with both agent_a and agent_b",
			ev:         SSEEvent{Channel: storage.ChannelConflicts, Payload: `{"agent_a":"alice","agent_b":"bob"}`},
			wantAgents: []string{"alice", "bob"},
			wantOK:     true,
		},
		{
			name:   "conflict missing agent_b fails closed",
			ev:     SSEEvent{Channel: storage.ChannelConflicts, Payload: `{"agent_a":"alice"}`},
			wantOK: false,
		},
		{
			name:   "conflict with only agent_id fails closed",
			ev:     SSEEvent{Channel: storage.ChannelConflicts, Payload: `{"agent_id":"alice"}`},
			wantOK: false,
		},
		{
			name:   "invalid JSON fails closed",
			ev:     SSEEvent{Channel: storage.ChannelDecisions, Payload: `{bad json`},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := extractEventAgents(tt.ev)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantAgents, got)
		})
	}
}

func TestNewSSEEventFilter_NilClaimsAndStoreErrorFailClosed(t *testing.T) {
	ctx := context.Background()
	ev := SSEEvent{Channel: storage.ChannelDecisions, Payload: `{"agent_id":"alice"}`}

	nilClaimsFilter := newSSEEventFilter(ctx, &mockSSEGrantStore{}, nil, nil, testLogger())
	require.NotNil(t, nilClaimsFilter)
	assert.False(t, nilClaimsFilter(ev), "nil claims must fail closed")

	claims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: uuid.NewString()}, AgentID: "alice", OrgID: uuid.New(), Role: model.RoleAgent}
	nilStoreFilter := newSSEEventFilter(ctx, nil, claims, nil, testLogger())
	require.NotNil(t, nilStoreFilter)
	assert.False(t, nilStoreFilter(ev), "nil store for non-admin must fail closed")

	errStore := &mockSSEGrantStore{err: assert.AnError}
	errFilter := newSSEEventFilter(ctx, errStore, claims, nil, testLogger())
	require.NotNil(t, errFilter)
	assert.False(t, errFilter(ev), "DB error during grant lookup must fail closed")
}
