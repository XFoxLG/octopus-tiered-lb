package relaylog

import (
	"testing"

	"github.com/lingyuins/octopus/internal/model"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

func TestSnapshotCacheDoesNotAliasMutableRelayLogFields(t *testing.T) {
	requestContent := "request-content"
	responseContent := "response-content"
	one := int64(1)
	two := int64(2)
	three := int64(3)
	four := int64(4)
	trueValue := true
	falseValue := false
	connectionReused := true
	searchUnits := 1.5
	relayLog := model.RelayLog{
		ID:              1,
		RequestContent:  requestContent,
		ResponseContent: responseContent,
		Attempts:        []model.ChannelAttempt{{ChannelName: "attempt"}},
		Contents: []model.RelayLogCapturedContent{{
			Text: "captured-text",
			Data: []byte("captured-data"),
		}},
		NonChatUsage: &transmodel.NonChatUsageSummary{
			NonChatCounters: transmodel.NonChatCounters{
				InputTokens:  &one,
				OutputTokens: &two,
			},
			Counts:      transmodel.NonChatCounts{RerankResults: &three},
			FirstByteMS: &four,
		},
		Diagnostics: &model.RelayDiagnostics{
			OutboundMaxTokens: &one,
			OutputTextPresent: &trueValue,
			RoutingConflicts:  []string{"initial"},
			Task:              &model.RelayTaskDiagnostics{TaskID: "task"},
			Network: &model.RelayNetworkDiagnostics{
				ConnectionReused: &connectionReused,
			},
			Probe: &model.ChannelProbeEvidence{
				FinishReasons:   map[string]string{"initial": "finish"},
				RequestBudgetMS: &two,
				Network: &model.RelayNetworkDiagnostics{
					ConnectionReused: &connectionReused,
				},
				Task: &model.RelayTaskDiagnostics{TaskID: "probe-task"},
			},
			Attempts: []model.RelayAttemptDiagnostics{{
				Network:           &model.RelayNetworkDiagnostics{ConnectionReused: &connectionReused},
				UpstreamError:     &model.RelayUpstreamError{Code: "initial"},
				OutboundMaxTokens: &three,
				OutputTextPresent: &trueValue,
				Stream:            &model.RelayStreamDiagnostics{FailureKind: "initial"},
				Task:              &model.RelayTaskDiagnostics{TaskID: "attempt-task"},
			}},
			NonChatUsage: &transmodel.NonChatObservation{
				Processing: transmodel.NonChatCounters{InputTokens: &one},
				Billed:     transmodel.NonChatCounters{OutputTokens: &two},
				Units:      transmodel.NonChatUnits{SearchUnits: &searchUnits},
				Sources: []transmodel.NonChatUsageSource{{
					Path:  "initial",
					Value: &three,
				}},
				Issues:  []transmodel.NonChatUsageIssue{{Path: "initial"}},
				Summary: transmodel.NonChatUsageSummary{FirstByteMS: &four},
			},
		},
	}

	restore := SetCacheForTest([]model.RelayLog{relayLog})
	t.Cleanup(restore)

	snapshot := SnapshotCache()
	if len(snapshot) != 1 {
		t.Fatalf("snapshot length = %d, want 1", len(snapshot))
	}
	snapshot[0].Attempts[0].ChannelName = "snapshot-attempt"
	snapshot[0].Contents[0].Data[0] = 'S'
	snapshot[0].Contents[0].Text = "snapshot-text"
	*snapshot[0].NonChatUsage.InputTokens = 10
	*snapshot[0].Diagnostics.OutboundMaxTokens = 11
	snapshot[0].Diagnostics.RoutingConflicts[0] = "snapshot"
	snapshot[0].Diagnostics.Task.TaskID = "snapshot-task"
	*snapshot[0].Diagnostics.Network.ConnectionReused = false
	snapshot[0].Diagnostics.Probe.FinishReasons["initial"] = "snapshot"
	*snapshot[0].Diagnostics.Probe.RequestBudgetMS = 12
	*snapshot[0].Diagnostics.Probe.Network.ConnectionReused = falseValue
	snapshot[0].Diagnostics.Probe.Task.TaskID = "snapshot-probe-task"
	*snapshot[0].Diagnostics.Attempts[0].OutboundMaxTokens = 13
	snapshot[0].Diagnostics.Attempts[0].UpstreamError.Code = "snapshot"
	snapshot[0].Diagnostics.Attempts[0].Stream.FailureKind = "snapshot"
	snapshot[0].Diagnostics.Attempts[0].Task.TaskID = "snapshot-attempt-task"
	*snapshot[0].Diagnostics.NonChatUsage.Processing.InputTokens = 14
	*snapshot[0].Diagnostics.NonChatUsage.Units.SearchUnits = 2.5
	snapshot[0].Diagnostics.NonChatUsage.Sources[0].Path = "snapshot"
	*snapshot[0].Diagnostics.NonChatUsage.Sources[0].Value = 15
	snapshot[0].Diagnostics.NonChatUsage.Issues[0].Path = "snapshot"
	*snapshot[0].Diagnostics.NonChatUsage.Summary.FirstByteMS = 16

	cache, cacheLock := GetCacheAndLock()
	cacheLock.Lock()
	defer cacheLock.Unlock()
	cached := cache[0]
	if cached.Attempts[0].ChannelName != "attempt" {
		t.Fatalf("cached attempt changed through snapshot: %q", cached.Attempts[0].ChannelName)
	}
	if string(cached.Contents[0].Data) != "captured-data" || cached.Contents[0].Text != "captured-text" {
		t.Fatalf("cached content changed through snapshot: %#v", cached.Contents[0])
	}
	if *cached.NonChatUsage.InputTokens != 1 {
		t.Fatalf("cached non-chat usage changed through snapshot: %d", *cached.NonChatUsage.InputTokens)
	}
	if *cached.Diagnostics.OutboundMaxTokens != 1 || cached.Diagnostics.RoutingConflicts[0] != "initial" {
		t.Fatalf("cached diagnostics changed through snapshot: %#v", cached.Diagnostics)
	}
	if cached.Diagnostics.Probe.FinishReasons["initial"] != "finish" || *cached.Diagnostics.Probe.RequestBudgetMS != 2 {
		t.Fatalf("cached probe changed through snapshot: %#v", cached.Diagnostics.Probe)
	}
	if *cached.Diagnostics.Attempts[0].OutboundMaxTokens != 3 || cached.Diagnostics.Attempts[0].UpstreamError.Code != "initial" {
		t.Fatalf("cached attempt diagnostics changed through snapshot: %#v", cached.Diagnostics.Attempts[0])
	}
	if *cached.Diagnostics.NonChatUsage.Processing.InputTokens != 1 ||
		*cached.Diagnostics.NonChatUsage.Units.SearchUnits != 1.5 ||
		cached.Diagnostics.NonChatUsage.Sources[0].Path != "initial" ||
		*cached.Diagnostics.NonChatUsage.Sources[0].Value != 3 ||
		cached.Diagnostics.NonChatUsage.Issues[0].Path != "initial" ||
		*cached.Diagnostics.NonChatUsage.Summary.FirstByteMS != 4 {
		t.Fatalf("cached diagnostics non-chat usage changed through snapshot: %#v", cached.Diagnostics.NonChatUsage)
	}
}

func TestRelayLogFlushBatchReleaseDoesNotMutateSharedCacheContents(t *testing.T) {
	restore := SetCacheForTest([]model.RelayLog{{
		ID:              1,
		Time:            1,
		RequestContent:  "request-body",
		ResponseContent: "response-body",
		Contents: []model.RelayLogCapturedContent{{
			RelayLogContentRef: model.RelayLogContentRef{
				Boundary:  model.RelayLogBoundaryClientIngress,
				Kind:      "body",
				State:     model.RelayLogContentStateReady,
				Complete:  true,
				CreatedAt: 1,
			},
			Data: []byte("captured-payload"),
			Text: "captured text",
		}},
	}})
	t.Cleanup(restore)

	relayLogCacheLock.Lock()
	batch := cloneRelayLogFlushBatch(relayLogCache)
	relayLogCacheLock.Unlock()

	batch[0].Contents[0].RelayLogID = 99
	releaseRelayLogFlushBatchPayloads(batch)
	snapshot := SnapshotCache()
	if len(snapshot) != 1 {
		t.Fatalf("cache length after batch release = %d, want 1", len(snapshot))
	}
	cached := snapshot[0]
	if cached.RequestContent != "request-body" || cached.ResponseContent != "response-body" {
		t.Fatalf("batch release mutated cached request bodies: %#v", cached)
	}
	if len(cached.Contents) != 1 ||
		cached.Contents[0].RelayLogID != 0 ||
		string(cached.Contents[0].Data) != "captured-payload" ||
		cached.Contents[0].Text != "captured text" {
		t.Fatalf("batch release mutated cached boundary content: %#v", cached.Contents)
	}
}
