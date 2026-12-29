package relay

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	inopenai "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	tmodel "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestCanHedgeKeepsProtectedScenariosSerial(t *testing.T) {
	originalDisposableFunc := balancer.DisposableChannelFunc
	t.Cleanup(func() { balancer.DisposableChannelFunc = originalDisposableFunc })
	balancer.DisposableChannelFunc = func(channelID int) bool { return channelID == 31 }

	newTest := func(mutate func(group *dbmodel.Group, req *relayRequest, attempt *relayAttempt)) *relayAttempt {
		group := &dbmodel.Group{
			ID:           1,
			Mode:         dbmodel.GroupModeRoundRobin,
			HedgeEnabled: true,
			Items: []dbmodel.GroupItem{
				{ID: 1, GroupID: 1, ChannelID: 11, ModelName: "gpt-test"},
				{ID: 2, GroupID: 1, ChannelID: 21, ModelName: "gpt-test"},
			},
		}
		stream := true
		internalRequest := &tmodel.InternalLLMRequest{Model: "gpt-test", Stream: &stream}
		request := &relayRequest{
			group:           group,
			internalRequest: internalRequest,
			inAdapter:       &inopenai.ChatInbound{},
			hedgeRemaining:  2,
		}
		attempt := &relayAttempt{
			relayRequest: request,
			channel: &dbmodel.Channel{
				ID:      11,
				Name:    "primary",
				Enabled: true,
			},
			usedKey:     dbmodel.ChannelKey{ID: 111},
			adapterType: outbound.OutboundTypeOpenAIChat,
		}
		attempt.iter = balancer.NewIterator(*group, 7, "gpt-test", nil)
		if !attempt.iter.Next() {
			t.Fatal("iterator has no primary candidate")
		}
		if mutate != nil {
			mutate(group, request, attempt)
		}
		return attempt
	}

	tests := []struct {
		name   string
		mutate func(*dbmodel.Group, *relayRequest, *relayAttempt)
		want   bool
	}{
		{name: "eligible pair", mutate: nil, want: true},
		{
			name: "default disabled",
			mutate: func(group *dbmodel.Group, _ *relayRequest, _ *relayAttempt) {
				group.HedgeEnabled = false
			},
		},
		{
			name: "failover group",
			mutate: func(group *dbmodel.Group, _ *relayRequest, _ *relayAttempt) {
				group.Mode = dbmodel.GroupModeFailover
			},
		},
		{
			name: "sticky candidate",
			mutate: func(group *dbmodel.Group, _ *relayRequest, attempt *relayAttempt) {
				group.SessionKeepTime = 60
				balancer.SetSticky(7, "gpt-test", 11, 111, "gpt-test")
				t.Cleanup(func() { balancer.RemoveSticky(7, "gpt-test") })
				attempt.iter = balancer.NewIterator(*group, 7, "gpt-test", nil)
				if !attempt.iter.Next() {
					t.Fatal("iterator has no sticky candidate")
				}
			},
		},
		{
			name: "one-time channel in group",
			mutate: func(group *dbmodel.Group, _ *relayRequest, _ *relayAttempt) {
				group.Items = append(group.Items, dbmodel.GroupItem{
					ID: 3, GroupID: group.ID, ChannelID: 31, ModelName: "gpt-test",
				})
			},
		},
		{
			name: "disposable current candidate",
			mutate: func(_ *dbmodel.Group, _ *relayRequest, attempt *relayAttempt) {
				attempt.channel.Disposable = true
			},
		},
		{
			name: "non-streaming",
			mutate: func(_ *dbmodel.Group, request *relayRequest, _ *relayAttempt) {
				request.internalRequest.Stream = nil
			},
		},
		{
			name: "only one forwarded attempt allowed",
			mutate: func(_ *dbmodel.Group, request *relayRequest, _ *relayAttempt) {
				request.hedgeRemaining = 1
			},
		},
		{
			name: "unsupported outbound adapter",
			mutate: func(_ *dbmodel.Group, _ *relayRequest, attempt *relayAttempt) {
				attempt.adapterType = outbound.OutboundTypeGemini
			},
		},
		{
			name: "Catie Tasks transport",
			mutate: func(_ *dbmodel.Group, _ *relayRequest, attempt *relayAttempt) {
				attempt.channel.ConnectionConfig = &dbmodel.ConnectionConfig{
					Version:   dbmodel.ConnectionConfigVersionTasks,
					Selection: "same_protocol",
					Endpoints: []dbmodel.ChannelEndpoint{{
						ID:          "chat",
						Protocol:    "chat",
						URL:         "https://example.com/v1",
						URLMode:     "base",
						Auth:        "bearer",
						ForwardMode: "convert",
						Transport:   dbmodel.EndpointTransportCatieTasks,
						TaskAPIURL:  "https://example.com/v1/openai/tasks",
					}},
					Catalog: dbmodel.ModelCatalog{Format: "manual"},
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			attempt := newTest(test.mutate)
			if got := attempt.canHedge(); got != test.want {
				t.Fatalf("canHedge() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCanHedgeHasNoCandidateForSingleCandidateGroup(t *testing.T) {
	stream := true
	group := dbmodel.Group{
		ID:           2,
		Mode:         dbmodel.GroupModeRoundRobin,
		HedgeEnabled: true,
		Items:        []dbmodel.GroupItem{{ID: 1, GroupID: 2, ChannelID: 41, ModelName: "gpt-test"}},
	}
	request := &relayRequest{
		group:           &group,
		internalRequest: &tmodel.InternalLLMRequest{Model: "gpt-test", Stream: &stream},
		inAdapter:       &inopenai.ChatInbound{},
		hedgeRemaining:  2,
	}
	attempt := &relayAttempt{
		relayRequest: request,
		channel:      &dbmodel.Channel{ID: 41, Name: "only", Enabled: true},
		usedKey:      dbmodel.ChannelKey{ID: 411},
		adapterType:  outbound.OutboundTypeOpenAIChat,
	}
	attempt.iter = balancer.NewIterator(group, 7, "gpt-test", nil)
	if !attempt.iter.Next() {
		t.Fatal("iterator setup failed")
	}
	if attempt.canHedge() {
		t.Fatal("single-candidate group must stay serial")
	}
}

func TestHedgeBackupExcludesBackgroundReplayEndpoint(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	for _, test := range []struct {
		name                     string
		backgroundReplay         bool
		firstEndpointCooling    bool
		wantAnswer               string
		wantBackupCalls          int32
	}{
		{
			name:             "background replay backup is ineligible",
			backgroundReplay: true,
			wantAnswer:       "primary answer",
		},
		{
			name:            "ordinary direct backup wins",
			wantAnswer:      "backup answer",
			wantBackupCalls: 1,
		},
		{
			name:                 "backup availability follows its first endpoint",
			firstEndpointCooling: true,
			wantAnswer:           "primary answer",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var backupCalls atomic.Int32
			fixtureID := prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
				answer := "primary answer"
				if dbmodel.EndpointIDFromRequest(request) == "backup-chat" {
					backupCalls.Add(1)
					answer = "backup answer"
				} else {
					timer := time.NewTimer(100 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				response := newIndependentFixtureResponse(request, http.StatusOK,
					`data: {"choices":[{"index":0,"delta":{"content":"`+answer+`"}}]}`+"\n\n"+
						`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
						"data: [DONE]\n\n")
				response.Header.Set("Content-Type", "text/event-stream")
				return response, nil
			})
			backupID := fixtureID + 10000
			version := dbmodel.ConnectionConfigVersionDirect
			if test.backgroundReplay {
				version = dbmodel.ConnectionConfigVersionMedia
			}
			backup := dbmodel.Channel{
				ID: backupID, Name: "hedge-backup-fixture", Enabled: true,
				Type: outbound.OutboundTypeOpenAIChat, RelayRetryCountOverride: -1,
				ConnectionConfig: &dbmodel.ConnectionConfig{
					Version: version, Selection: "configured", Catalog: dbmodel.ModelCatalog{Format: "manual"},
					Endpoints: []dbmodel.ChannelEndpoint{{
						ID: "backup-chat", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base",
						Auth: "bearer", ForwardMode: "convert", BackgroundReplay: test.backgroundReplay,
					}},
				},
				Keys: []dbmodel.ChannelKey{{ID: backupID, ChannelID: backupID, Enabled: true, ChannelKey: "fixture-only-key"}},
			}
			if test.firstEndpointCooling {
				backup.ConnectionConfig.Endpoints = append(backup.ConnectionConfig.Endpoints, dbmodel.ChannelEndpoint{
					ID: "backup-secondary", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default",
				})
			}
			if err := backup.ConnectionConfig.Validate(); err != nil {
				t.Fatal(err)
			}
			if test.firstEndpointCooling {
				balancer.RecordKeyCooldownWithRetryAfter(backupID, backupID, "creative-fixture", http.StatusTooManyRequests, time.Minute, "backup-chat")
				t.Cleanup(func() { balancer.RemoveChannelKeyCooldowns(backupID) })
			}
			ch.GetCache().Set(backupID, backup)
			ch.GetKeyCache().Set(backupID, backup.Keys[0])
			t.Cleanup(func() { ch.GetCache().Del(backupID); ch.GetKeyCache().Del(backupID) })
			group.GetCache().Set(fixtureID, dbmodel.Group{
				ID: fixtureID, Name: "creative-fixture", EndpointType: dbmodel.EndpointTypeChat,
				Mode: dbmodel.GroupModeAuto, OutboundFormat: "chat_only",
				RelayRetryCount: -1, RelayRouteRetries: -1, HedgeEnabled: true, HedgeDelayMs: 1, SessionKeepTime: 60,
				Items: []dbmodel.GroupItem{
					{ChannelID: fixtureID, ModelName: "creative-fixture", Priority: 1, Weight: 1},
					{ChannelID: backupID, ModelName: "creative-fixture", Priority: 2, Weight: 1},
				},
			})
			group.RebuildIndexes()
			if err := setting.SetString(dbmodel.SettingKeyRelayMaxTotalAttempts, "2"); err != nil {
				t.Fatal(err)
			}
			const promptCacheKey = "hedge-backup-affinity-fixture"
			balancer.RemoveStickyFor(890000, "creative-fixture", promptCacheKey)
			t.Cleanup(func() {
				balancer.RemoveStickyFor(890000, "creative-fixture", promptCacheKey)
			})
			requestBody := `{"model":"creative-fixture","prompt_cache_key":"` + promptCacheKey + `","stream":true,"messages":[{"role":"user","content":"fixture prompt"}]}`
			recorder := serveIndependentFixtureRequest(requestBody)
			wantChannelID := fixtureID
			if test.wantAnswer == "backup answer" {
				wantChannelID = backupID
			}
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), test.wantAnswer) || backupCalls.Load() != test.wantBackupCalls {
				t.Fatalf("hedge response status=%d backup_calls=%d body=%s", recorder.Code, backupCalls.Load(), recorder.Body.String())
			}
			if test.firstEndpointCooling {
				logs, lock := relaylog.GetCacheAndLock()
				lock.Lock()
				defer lock.Unlock()
				if len(logs) != 1 || len(logs[0].Attempts) != 1 {
					t.Fatalf("cooled first endpoint should not start a backup lane: %+v", logs)
				}
			}
			sticky := balancer.GetStickyFor(890000, "creative-fixture", promptCacheKey, time.Minute)
			if sticky == nil || sticky.ChannelID != wantChannelID || sticky.ChannelKeyID != wantChannelID {
				t.Fatalf("hedge winner affinity = %+v, want channel/key %d", sticky, wantChannelID)
			}
		})
	}
}

func TestRecordUnselectedHedgeFailureSkipsCancelledLane(t *testing.T) {
	channelID, keyID, modelName := 987654, 987655, "hedge-cancel-model"
	channel := dbmodel.Channel{ID: channelID, Name: "cancelled-lane", CircuitBreakerThreshold: 1}
	ch.GetCache().Set(channelID, channel)
	t.Cleanup(func() {
		ch.GetCache().Del(channelID)
		balancer.RemoveChannelEntries(channelID)
	})

	lane := &relayAttempt{
		relayRequest: &relayRequest{
			internalRequest: &tmodel.InternalLLMRequest{Model: modelName},
		},
		channel: &channel,
		usedKey: dbmodel.ChannelKey{ID: keyID},
	}
	recordUnselectedHedgeFailure(lane, http.StatusBadGateway, errHedgeLost, time.Millisecond)

	if tripped, _ := balancer.IsTripped(channelID, keyID, modelName); tripped {
		t.Fatal("cancelled hedge lane must not update channel health")
	}
}

func TestRecordUnselectedHedgeFailureSkipsRobinInsufficientOutput(t *testing.T) {
	channelID, keyID, modelName := 987656, 987657, "hedge-robin-empty-model"
	channel := dbmodel.Channel{ID: channelID, Name: "robin-empty-lane", CircuitBreakerThreshold: 1}
	ch.GetCache().Set(channelID, channel)
	t.Cleanup(func() {
		ch.GetCache().Del(channelID)
		balancer.RemoveChannelEntries(channelID)
	})

	lane := &relayAttempt{
		relayRequest: &relayRequest{
			internalRequest: &tmodel.InternalLLMRequest{Model: modelName},
		},
		channel: &channel,
		usedKey: dbmodel.ChannelKey{ID: keyID},
	}
	recordUnselectedHedgeFailure(lane, http.StatusOK, errRobinInsufficientOutput, time.Millisecond)

	if tripped, _ := balancer.IsTripped(channelID, keyID, modelName); tripped {
		t.Fatal("empty Robin envelope must not update channel health")
	}
}
