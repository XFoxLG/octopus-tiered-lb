package relaylog

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/model"
)

func TestLiveRequestsLifecycleAndBounds(t *testing.T) {
	store := newLiveRequestStore()
	subscriber := make(chan LiveRequest, 16)
	store.subscribers[subscriber] = struct{}{}
	for _, state := range []string{"received", "waiting", "attempt", "streaming", "completed", "recorded"} {
		store.update("trace", func(entry *LiveRequest) { entry.State = state; entry.RequestModel = strings.Repeat("x", 1000) })
		if state != "recorded" {
			got := <-subscriber
			if got.State != state || got.TraceID != "trace" || len(got.RequestModel) > 256 || got.InstanceID == "" || got.Sequence == 0 {
				t.Fatalf("invalid state: %+v", got)
			}
			if got.PersistenceState != "" {
				t.Fatalf("live state update fabricated persistence state: %+v", got)
			}
		}
	}
	if entry := store.requests["trace"]; entry.State != "completed" || entry.PersistenceState != "" {
		t.Fatalf("terminal tombstone was not retained independently: %+v", entry)
	}
	if len(subscriber) != 0 {
		t.Fatalf("recorded compatibility event was emitted despite terminal deduplication: %d", len(subscriber))
	}
	for index := 0; index < liveRequestLimit+10; index++ {
		store.update(fmt.Sprint(index), func(entry *LiveRequest) { entry.State = "waiting" })
	}
	if len(store.requests) != liveRequestLimit {
		t.Fatalf("unbounded requests: %d", len(store.requests))
	}
	if len(store.subscribers) != 0 {
		t.Fatal("slow subscriber was not disconnected for resync")
	}
}

func TestLiveRequestsResubscribeSnapshotRecoversLatestTerminal(t *testing.T) {
	store := newLiveRequestStore()
	store.update("terminal-trace", func(entry *LiveRequest) { entry.State = "streaming" })

	stalledSubscriber, _, unsubscribe := store.subscribe()
	defer unsubscribe()
	for index := 0; index < cap(stalledSubscriber); index++ {
		traceID := fmt.Sprintf("queued-trace-%d", index)
		store.update(traceID, func(entry *LiveRequest) { entry.State = "waiting" })
	}
	if len(stalledSubscriber) != cap(stalledSubscriber) {
		t.Fatalf("subscriber queue has %d events, want full capacity %d", len(stalledSubscriber), cap(stalledSubscriber))
	}

	store.update("terminal-trace", func(entry *LiveRequest) {
		entry.State = "completed"
		entry.HTTPStatus = 200
	})
	if len(store.subscribers) != 0 {
		t.Fatal("slow subscriber remained registered after queue overflow")
	}
	for range stalledSubscriber {
	}

	resubscribed, snapshot, unsubscribeResubscribed := store.subscribe()
	defer unsubscribeResubscribed()
	for _, entry := range snapshot {
		if entry.TraceID == "terminal-trace" {
			if entry.State != "completed" || entry.HTTPStatus != 200 || entry.Sequence != 2 {
				t.Fatalf("resubscription snapshot missed latest terminal state or sequence: %+v", entry)
			}
			store.update("terminal-trace", func(current *LiveRequest) { current.PersistenceState = "ready" })
			update := <-resubscribed
			if update.State != "completed" || update.PersistenceState != "ready" || update.Sequence != entry.Sequence+1 {
				t.Fatalf("resubscribed stream did not continue from snapshot sequence: %+v", update)
			}
			return
		}
	}
	t.Fatal("resubscription snapshot omitted the terminal trace")
}

func TestLiveTerminalTTLExpiresBeforeSubscribeSnapshot(t *testing.T) {
	store := newLiveRequestStore()
	now := time.Now().UnixMilli()
	oldTimestamp := now - int64(11*time.Minute/time.Millisecond)
	recentTimestamp := now - int64(time.Minute/time.Millisecond)
	store.requests["expired-completed"] = LiveRequest{TraceID: "expired-completed", UpdatedAt: oldTimestamp, State: "completed"}
	store.requests["expired-unavailable"] = LiveRequest{TraceID: "expired-unavailable", UpdatedAt: oldTimestamp, State: "unavailable"}
	store.requests["recent-completed"] = LiveRequest{TraceID: "recent-completed", UpdatedAt: recentTimestamp, State: "completed"}
	store.requests["active"] = LiveRequest{TraceID: "active", UpdatedAt: oldTimestamp, State: "streaming"}

	_, snapshot, unsubscribe := store.subscribe()
	defer unsubscribe()

	snapshotTraces := make(map[string]bool, len(snapshot))
	for _, entry := range snapshot {
		snapshotTraces[entry.TraceID] = true
	}
	for _, traceID := range []string{"expired-completed", "expired-unavailable"} {
		if snapshotTraces[traceID] {
			t.Errorf("expired terminal request %q remained in subscription snapshot", traceID)
		}
		if _, exists := store.requests[traceID]; exists {
			t.Errorf("expired terminal request %q remained in store", traceID)
		}
	}
	for _, traceID := range []string{"recent-completed", "active"} {
		if !snapshotTraces[traceID] {
			t.Errorf("request %q was omitted from subscription snapshot", traceID)
		}
		if _, exists := store.requests[traceID]; !exists {
			t.Errorf("request %q was removed from store", traceID)
		}
	}
}

func TestLiveTerminalStateRejectsLateAttempt(t *testing.T) {
	store := newLiveRequestStore()
	store.update("trace", func(entry *LiveRequest) { entry.State = "completed" })
	sequence := store.requests["trace"].Sequence
	store.update("trace", func(entry *LiveRequest) { entry.State = "attempt"; entry.Attempt = 2 })
	entry := store.requests["trace"]
	if entry.State != "completed" || entry.Sequence <= sequence || entry.PersistenceState != "" {
		t.Fatalf("late update revived terminal state or fabricated persistence: %+v", entry)
	}
}

func TestLivePersistenceUpdatesDoNotChangeTerminalState(t *testing.T) {
	store := newLiveRequestStore()
	store.update("trace", func(entry *LiveRequest) {
		entry.State = "completed"
		entry.PersistenceState = "pending"
	})
	store.update("trace", func(entry *LiveRequest) {
		entry.State = "completed"
		entry.PersistenceState = "ready"
	})
	entry := store.requests["trace"]
	if entry.State != "completed" || entry.PersistenceState != "ready" {
		t.Fatalf("persistence transition changed completion state: %+v", entry)
	}
}

func TestRelayLogAddCompletionDoesNotRegressFinalPersistenceState(t *testing.T) {
	traceID := "trace-fallback-completed-before-add-defer"
	UpdateLiveRequest(traceID, func(entry *LiveRequest) {
		entry.State = "completed"
		entry.LogID = "987654324"
		entry.PersistenceState = "unavailable"
	})
	completeRelayLogAddLiveState(traceID, 987654324, "failed", "success", true, true, nil)
	_, snapshot, unsubscribe := SubscribeLiveRequests()
	defer unsubscribe()
	found := false
	for _, entry := range snapshot {
		if entry.TraceID == traceID {
			found = true
			if entry.State != "completed" || entry.LogID != "987654324" || entry.PersistenceState != "unavailable" {
				t.Fatalf("late RelayLogAdd completion regressed fallback result: %+v", entry)
			}
			if entry.GenerationOutcome != "failed" || entry.UpstreamOutcome != "success" {
				t.Fatalf("known terminal outcomes were not carried: %+v", entry)
			}
			break
		}
	}
	if !found {
		t.Fatalf("live request %q was not found", traceID)
	}
	for _, tc := range []struct {
		name    string
		current string
		want    string
	}{
		{name: "pending remains pending", current: "pending", want: "pending"},
		{name: "ready remains ready", current: "ready", want: "ready"},
		{name: "completed fallback remains unavailable", current: "unavailable", want: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayLogPersistenceStateAfterEnqueue(tc.current, true, true, nil)
			if got != tc.want {
				t.Fatalf("persistence state after enqueue = %q, want %q", got, tc.want)
			}
		})
	}
	if got := relayLogPersistenceStateAfterEnqueue("ready", false, false, nil); got != "unavailable" {
		t.Fatalf("disabled persistence state = %q, want unavailable", got)
	}
}

func TestRelayLogAddCompletionLeavesUnknownOutcomesUnknown(t *testing.T) {
	store := newLiveRequestStore()
	store.update("trace-unknown", func(entry *LiveRequest) {
		entry.State = "completed"
		entry.PersistenceState = model.RelayLogPersistencePending
	})
	completeRelayLogAddLiveState("trace-unknown", 0, "", "", true, true, nil)
	entry := store.requests["trace-unknown"]
	if entry.GenerationOutcome != "" || entry.UpstreamOutcome != "" || entry.PersistenceState != model.RelayLogPersistencePending {
		t.Fatalf("missing outcomes were invented or persistence was conflated: %+v", entry)
	}
}

func TestPersistedRelayLogUpdatesOutcomesAndPersistenceIndependently(t *testing.T) {
	traceID := "trace-persisted-outcomes"
	UpdateLiveRequest(traceID, func(entry *LiveRequest) {
		entry.State = "completed"
		entry.PersistenceState = model.RelayLogPersistencePending
	})
	updatePersistedRelayLogLiveState(model.RelayLog{
		ID:                987654325,
		TraceID:           traceID,
		GenerationOutcome: "failed",
		UpstreamOutcome:   "success",
		PersistenceState:  model.RelayLogPersistenceReady,
	})
	_, snapshot, unsubscribe := SubscribeLiveRequests()
	defer unsubscribe()
	for _, entry := range snapshot {
		if entry.TraceID == traceID {
			if entry.State != "completed" || entry.GenerationOutcome != "failed" || entry.UpstreamOutcome != "success" || entry.PersistenceState != model.RelayLogPersistenceReady {
				t.Fatalf("transaction commit did not independently update terminal observability: %+v", entry)
			}
			return
		}
	}
	t.Fatalf("live request %q was not found", traceID)
}

func TestLiveRequestsNoDuplicateEvents(t *testing.T) {
	store := newLiveRequestStore()
	subscriber := make(chan LiveRequest, 4)
	store.subscribers[subscriber] = struct{}{}
	update := func(entry *LiveRequest) { entry.State = "streaming" }
	store.update("trace", update)
	store.update("trace", update)
	if len(subscriber) != 1 {
		t.Fatalf("per-token duplicate event: %d", len(subscriber))
	}
}

func TestLiveRequestCarriesWriterAcceptanceWithoutChangingTerminalState(t *testing.T) {
	store := newLiveRequestStore()
	store.update("trace", func(entry *LiveRequest) {
		entry.State = "streaming"
		entry.ClientWriteBytes = 42
		entry.ClientDelivery = "writer_accepted"
	})
	store.update("trace", func(entry *LiveRequest) { entry.State = "completed" })
	entry := store.requests["trace"]
	if entry.State != "completed" || entry.ClientWriteBytes != 42 || entry.ClientDelivery != "writer_accepted" {
		t.Fatalf("writer acceptance was not retained independently from terminal state: %+v", entry)
	}
}
