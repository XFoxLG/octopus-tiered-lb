package relaylog

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	liveRequestLimit = 256
	liveTerminalTTL  = 10 * time.Minute
)

type LiveRequest struct {
	EndpointType     string `json:"endpoint_type"`
	TraceID          string `json:"trace_id"`
	InstanceID       string `json:"instance_id"`
	StartedAt        int64  `json:"started_at"`
	UpdatedAt        int64  `json:"updated_at"`
	State            string `json:"state"`
	RequestModel     string `json:"request_model"`
	ActualModel      string `json:"actual_model"`
	ChannelID        int    `json:"channel_id"`
	ChannelName      string `json:"channel_name"`
	APIKeyID         int    `json:"api_key_id"`
	Attempt          int    `json:"attempt"`
	HTTPStatus       int    `json:"http_status"`
	LogID            string `json:"log_id,omitempty"`
	Sequence          uint64 `json:"sequence"`
	GenerationOutcome string `json:"generation_outcome,omitempty"`
	UpstreamOutcome   string `json:"upstream_outcome,omitempty"`
	PersistenceState  string `json:"persistence_state,omitempty"`
	ClientWriteBytes int64  `json:"client_write_bytes,omitempty"`
	ClientDelivery   string `json:"client_delivery_state,omitempty"`
}

type liveRequestStore struct {
	mutex       sync.Mutex
	instance    string
	requests    map[string]LiveRequest
	subscribers map[chan LiveRequest]struct{}
}

func newLiveRequestStore() *liveRequestStore {
	return &liveRequestStore{instance: uuid.NewString(), requests: make(map[string]LiveRequest), subscribers: make(map[chan LiveRequest]struct{})}
}

var liveRequests = newLiveRequestStore()

func LiveInstanceID() string { return liveRequests.instance }

func liveLabel(value string) string {
	if len(value) > 256 {
		value = value[:256]
	}
	return strings.ToValidUTF8(value, "")
}

func UpdateLiveRequest(traceID string, update func(*LiveRequest)) {
	if traceID != "" {
		liveRequests.update(traceID, update)
	}
}

func (store *liveRequestStore) update(traceID string, update func(*LiveRequest)) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	now := time.Now().UnixMilli()
	entry, exists := store.requests[traceID]
	if !exists {
		entry = LiveRequest{TraceID: traceID, InstanceID: store.instance, StartedAt: now}
	}
	previous := entry
	update(&entry)
	if entry.State == "recorded" {
		entry.State = "completed"
	}
	// Request completion and log persistence are separate events. The caller
	// updates PersistenceState only when a log is queued or its transaction commits.
	if previous.State == "completed" || previous.State == "unavailable" {
		entry.State = previous.State
	}
	entry.RequestModel = liveLabel(entry.RequestModel)
	entry.ActualModel = liveLabel(entry.ActualModel)
	entry.ChannelName = liveLabel(entry.ChannelName)
	if exists && previous == entry {
		return
	}
	entry.UpdatedAt = now
	entry.Sequence = previous.Sequence + 1
	store.pruneExpiredTerminals(now)
	if !exists && len(store.requests) >= liveRequestLimit {
		oldestKey, oldestAt := "", now+1
		for key, candidate := range store.requests {
			if candidate.UpdatedAt < oldestAt {
				oldestKey, oldestAt = key, candidate.UpdatedAt
			}
		}
		delete(store.requests, oldestKey)
	}
	store.requests[traceID] = entry
	for subscriber := range store.subscribers {
		select {
		case subscriber <- entry:
		default:
			close(subscriber)
			delete(store.subscribers, subscriber)
		}
	}
	// Retain a bounded terminal tombstone so late persistence/attempt updates
	// cannot recreate an active request or reset its sequence.
}

func (store *liveRequestStore) pruneExpiredTerminals(now int64) {
	terminalTTLMilliseconds := int64(liveTerminalTTL / time.Millisecond)
	for key, candidate := range store.requests {
		if now-candidate.UpdatedAt > terminalTTLMilliseconds && (candidate.State == "unavailable" || candidate.State == "completed") {
			delete(store.requests, key)
		}
	}
}

func SubscribeLiveRequests() (chan LiveRequest, []LiveRequest, func()) {
	return liveRequests.subscribe()
}

func (store *liveRequestStore) subscribe() (chan LiveRequest, []LiveRequest, func()) {
	store.mutex.Lock()
	store.pruneExpiredTerminals(time.Now().UnixMilli())
	subscriber := make(chan LiveRequest, 64)
	store.subscribers[subscriber] = struct{}{}
	snapshot := make([]LiveRequest, 0, len(store.requests))
	for _, entry := range store.requests {
		snapshot = append(snapshot, entry)
	}
	store.mutex.Unlock()
	sort.Slice(snapshot, func(left, right int) bool { return snapshot[left].StartedAt > snapshot[right].StartedAt })
	return subscriber, snapshot, func() {
		store.mutex.Lock()
		defer store.mutex.Unlock()
		if _, exists := store.subscribers[subscriber]; exists {
			delete(store.subscribers, subscriber)
			close(subscriber)
		}
	}
}
