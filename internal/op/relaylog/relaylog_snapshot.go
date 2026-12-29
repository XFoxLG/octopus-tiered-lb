package relaylog

import (
	"slices"

	"github.com/lingyuins/octopus/internal/model"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

// SnapshotCache returns a point-in-time copy of the in-memory relay log cache.
// It reads the slice header and copies mutable fields while holding the cache
// lock so callers can inspect the result while RelayLogAdd appends new records.
func SnapshotCache() []model.RelayLog {
	relayLogCacheLock.Lock()
	defer relayLogCacheLock.Unlock()
	if len(relayLogCache) == 0 {
		return nil
	}
	snapshot := make([]model.RelayLog, len(relayLogCache))
	for index := range relayLogCache {
		snapshot[index] = cloneRelayLog(relayLogCache[index])
	}
	return snapshot
}

func cloneRelayLogFlushBatch(cache []model.RelayLog) []model.RelayLog {
	batch := make([]model.RelayLog, len(cache))
	for index := range cache {
		batch[index] = cache[index]
		batch[index].Contents = slices.Clone(cache[index].Contents)
	}
	return batch
}

func releaseRelayLogFlushBatchPayloads(batch []model.RelayLog) {
	for index := range batch {
		batch[index].RequestContent = ""
		batch[index].ResponseContent = ""
		batch[index].Contents = nil
	}
}

func cloneRelayLog(relayLog model.RelayLog) model.RelayLog {
	clone := relayLog
	clone.NonChatUsage = cloneNonChatUsageSummary(relayLog.NonChatUsage)
	clone.Diagnostics = cloneRelayDiagnostics(relayLog.Diagnostics)
	clone.Attempts = slices.Clone(relayLog.Attempts)
	if relayLog.Contents != nil {
		clone.Contents = make([]model.RelayLogCapturedContent, len(relayLog.Contents))
		for index, content := range relayLog.Contents {
			clone.Contents[index] = content
			clone.Contents[index].Data = slices.Clone(content.Data)
		}
	}
	return clone
}

func cloneRelayDiagnostics(diagnostics *model.RelayDiagnostics) *model.RelayDiagnostics {
	if diagnostics == nil {
		return nil
	}
	clone := *diagnostics
	clone.NonChatUsage = cloneNonChatObservation(diagnostics.NonChatUsage)
	clone.OutboundMaxTokens = clonePointer(diagnostics.OutboundMaxTokens)
	clone.OutputTextPresent = clonePointer(diagnostics.OutputTextPresent)
	clone.RoutingConflicts = slices.Clone(diagnostics.RoutingConflicts)
	clone.Task = cloneRelayTaskDiagnostics(diagnostics.Task)
	clone.Probe = cloneChannelProbeEvidence(diagnostics.Probe)
	clone.Network = cloneRelayNetworkDiagnostics(diagnostics.Network)
	if diagnostics.Attempts != nil {
		clone.Attempts = make([]model.RelayAttemptDiagnostics, len(diagnostics.Attempts))
		for index, attempt := range diagnostics.Attempts {
			clone.Attempts[index] = cloneRelayAttemptDiagnostics(attempt)
		}
	}
	return &clone
}

func cloneRelayAttemptDiagnostics(attempt model.RelayAttemptDiagnostics) model.RelayAttemptDiagnostics {
	clone := attempt
	clone.Network = cloneRelayNetworkDiagnostics(attempt.Network)
	clone.UpstreamError = clonePointer(attempt.UpstreamError)
	clone.OutboundMaxTokens = clonePointer(attempt.OutboundMaxTokens)
	clone.OutputTextPresent = clonePointer(attempt.OutputTextPresent)
	clone.Stream = cloneRelayStreamDiagnostics(attempt.Stream)
	clone.Task = cloneRelayTaskDiagnostics(attempt.Task)
	return clone
}

func cloneRelayStreamDiagnostics(stream *model.RelayStreamDiagnostics) *model.RelayStreamDiagnostics {
	if stream == nil {
		return nil
	}
	clone := *stream
	return &clone
}

func cloneRelayTaskDiagnostics(task *model.RelayTaskDiagnostics) *model.RelayTaskDiagnostics {
	if task == nil {
		return nil
	}
	clone := *task
	return &clone
}

func cloneRelayNetworkDiagnostics(network *model.RelayNetworkDiagnostics) *model.RelayNetworkDiagnostics {
	if network == nil {
		return nil
	}
	clone := *network
	clone.ConnectionReused = clonePointer(network.ConnectionReused)
	return &clone
}

func cloneChannelProbeEvidence(probe *model.ChannelProbeEvidence) *model.ChannelProbeEvidence {
	if probe == nil {
		return nil
	}
	clone := *probe
	clone.Network = cloneRelayNetworkDiagnostics(probe.Network)
	clone.RequestStream = clonePointer(probe.RequestStream)
	clone.RequestBudgetMS = clonePointer(probe.RequestBudgetMS)
	clone.RequestStartToDispatchMS = clonePointer(probe.RequestStartToDispatchMS)
	clone.ResponseHeadersMS = clonePointer(probe.ResponseHeadersMS)
	clone.FirstBodyByteMS = clonePointer(probe.FirstBodyByteMS)
	clone.FirstEffectiveOutputMS = clonePointer(probe.FirstEffectiveOutputMS)
	clone.ResponseCompleteMS = clonePointer(probe.ResponseCompleteMS)
	clone.TerminalMS = clonePointer(probe.TerminalMS)
	if probe.FinishReasons != nil {
		clone.FinishReasons = make(map[string]string, len(probe.FinishReasons))
		for key, value := range probe.FinishReasons {
			clone.FinishReasons[key] = value
		}
	}
	clone.Task = cloneRelayTaskDiagnostics(probe.Task)
	return &clone
}

func cloneNonChatUsageSummary(usage *transmodel.NonChatUsageSummary) *transmodel.NonChatUsageSummary {
	if usage == nil {
		return nil
	}
	clone := *usage
	clone.NonChatCounters = cloneNonChatCounters(usage.NonChatCounters)
	clone.Counts = cloneNonChatCounts(usage.Counts)
	clone.FirstByteMS = clonePointer(usage.FirstByteMS)
	clone.ResponseMS = clonePointer(usage.ResponseMS)
	return &clone
}

func cloneNonChatObservation(observation *transmodel.NonChatObservation) *transmodel.NonChatObservation {
	if observation == nil {
		return nil
	}
	clone := *observation
	clone.Processing = cloneNonChatCounters(observation.Processing)
	clone.Billed = cloneNonChatCounters(observation.Billed)
	clone.Units.SearchUnits = clonePointer(observation.Units.SearchUnits)
	if observation.Sources != nil {
		clone.Sources = make([]transmodel.NonChatUsageSource, len(observation.Sources))
		for index, source := range observation.Sources {
			clone.Sources[index] = source
			clone.Sources[index].Value = clonePointer(source.Value)
		}
	}
	clone.Issues = slices.Clone(observation.Issues)
	clone.Summary = *cloneNonChatUsageSummary(&observation.Summary)
	return &clone
}

func cloneNonChatCounters(counters transmodel.NonChatCounters) transmodel.NonChatCounters {
	return transmodel.NonChatCounters{
		InputTokens:  clonePointer(counters.InputTokens),
		OutputTokens: clonePointer(counters.OutputTokens),
		TotalTokens:  clonePointer(counters.TotalTokens),
	}
}

func cloneNonChatCounts(counts transmodel.NonChatCounts) transmodel.NonChatCounts {
	return transmodel.NonChatCounts{
		EmbeddingInputItems: clonePointer(counts.EmbeddingInputItems),
		EmbeddingVectors:    clonePointer(counts.EmbeddingVectors),
		EmbeddingDimensions: clonePointer(counts.EmbeddingDimensions),
		RerankDocuments:     clonePointer(counts.RerankDocuments),
		RerankTopN:          clonePointer(counts.RerankTopN),
		RerankResults:       clonePointer(counts.RerankResults),
	}
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}
