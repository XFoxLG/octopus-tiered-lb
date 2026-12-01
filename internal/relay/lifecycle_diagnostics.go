package relay

import (
	"context"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
)

// ensureDiagnosticsLocked creates the diagnostics envelope on the first
// observed request milestone. Callers must hold trace.mutex.
func (trace *relayRequestTrace) ensureDiagnosticsLocked() *model.RelayDiagnostics {
	if trace.diagnostics == nil {
		trace.diagnostics = &model.RelayDiagnostics{
			Version:    model.RelayDiagnosticsVersion,
			RequestID:  trace.id,
			InstanceID: relaylog.LiveInstanceID(),
			ReceivedAt: trace.startedAt.UnixMilli(),
		}
	}
	return trace.diagnostics
}

func (trace *relayRequestTrace) recordTaskSnapshot(attempt int, snapshot catietasks.Snapshot) {
	if trace == nil || snapshot.Transport == "" {
		return
	}
	task := &model.RelayTaskDiagnostics{
		Transport:            snapshot.Transport,
		SubmissionState:      snapshot.SubmissionState,
		Status:               snapshot.Status,
		Done:                 snapshot.Done,
		Cursor:               snapshot.Cursor,
		PollCount:            snapshot.PollCount,
		QueryRetryCount:      snapshot.QueryRetryCount,
		CancelState:          snapshot.CancelState,
		RequestID:            snapshot.RequestID,
		CFRay:                snapshot.CFRay,
		RndrID:               snapshot.RndrID,
		StartedAt:            snapshot.StartedAt,
		DeadlineAt:           snapshot.DeadlineAt,
		SubmissionDispatchAt: snapshot.SubmissionDispatchAt,
		SubmissionHeadersAt:  snapshot.SubmissionHeadersAt,
		FirstChunkAt:         snapshot.FirstChunkAt,
		LastObservedAt:       snapshot.LastObservedAt,
		CancelledAt:          snapshot.CancelledAt,
		TimedOut:             snapshot.TimedOut,
		TerminalReported:     snapshot.TerminalReported,
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	diagnostics := trace.ensureDiagnosticsLocked()
	for i := range diagnostics.Attempts {
		if diagnostics.Attempts[i].Attempt == attempt {
			diagnostics.Attempts[i].Task = task
			return
		}
	}
	diagnostics.Attempts = append(diagnostics.Attempts, model.RelayAttemptDiagnostics{
		Attempt: attempt,
		Task:    task,
	})
}

func (trace *relayRequestTrace) recordExternalTaskSnapshot(attempt int, task model.RelayTaskDiagnostics) {
	if trace == nil || task.Transport == "" {
		return
	}
	taskCopy := task
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.Task = &taskCopy
	for i := range diagnostics.Attempts {
		if diagnostics.Attempts[i].Attempt == attempt {
			diagnostics.Attempts[i].Task = &taskCopy
			return
		}
	}
	diagnostics.Attempts = append(diagnostics.Attempts, model.RelayAttemptDiagnostics{
		Attempt: attempt,
		Task:    &taskCopy,
	})
}

func (trace *relayRequestTrace) recordBackgroundReplay(attempt int) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	diagnostics := trace.ensureDiagnosticsLocked()
	for i := range diagnostics.Attempts {
		if diagnostics.Attempts[i].Attempt == attempt {
			diagnostics.Attempts[i].BackgroundReplayCount++
			return
		}
	}
	diagnostics.Attempts = append(diagnostics.Attempts, model.RelayAttemptDiagnostics{
		Attempt:               attempt,
		BackgroundReplayCount: 1,
	})
}

func (trace *relayRequestTrace) recordAttemptNetwork(attempt, channelID int, protocol string, network *model.RelayNetworkDiagnostics, endpointID, modelName string, keyID int, lane string) {
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	d := trace.ensureDiagnosticsLocked()
	for i := range d.Attempts {
		if d.Attempts[i].Attempt == attempt {
			item := &d.Attempts[i]
			item.ChannelID, item.Protocol = channelID, protocol
			item.Network, item.EndpointID, item.Model, item.KeyID, item.HedgeLane = network, endpointID, modelName, keyID, lane
			return
		}
	}
	d.Attempts = append(d.Attempts, model.RelayAttemptDiagnostics{Attempt: attempt, ChannelID: channelID, Protocol: protocol, Network: network, EndpointID: endpointID, Model: modelName, KeyID: keyID, HedgeLane: lane, StartedAt: network.PreparationAt})
}

func (trace *relayRequestTrace) setOperationDeadline(ctx context.Context, source string) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.DeadlineSource = source
	if deadline, ok := ctx.Deadline(); ok {
		diagnostics.DeadlineAt = deadline.UnixMilli()
	}
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordRobinEnvelope(attempt int, classification RobinEnvelopeClassification) {
	if trace == nil || classification.Kind == RobinEnvelopeNormalContent ||
		classification.Reason == RobinReasonEmptyResponse {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.RobinEnvelopeKind = string(classification.Kind)
	diagnostics.RobinEnvelopeReason = string(classification.Reason)
	for i := range diagnostics.Attempts {
		item := &diagnostics.Attempts[i]
		if item.Attempt == attempt {
			item.RobinEnvelopeKind = diagnostics.RobinEnvelopeKind
			item.RobinEnvelopeReason = diagnostics.RobinEnvelopeReason
			break
		}
	}
}

func (trace *relayRequestTrace) recordReasoningBufferStrategy(strategy string, applied bool) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.ReasoningBufferStrategy = strategy
	diagnostics.ReasoningBufferApplied = applied
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordStreamChunk(attempt int, reasoningBytes int, visible bool, visibleBytes, toolDeltas int) {
	if trace == nil {
		return
	}
	now := time.Now().UnixMilli()
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	if reasoningBytes > 0 {
		diagnostics.ReasoningChunksReceived++
		diagnostics.ReasoningContentBytes += int64(reasoningBytes)
		if diagnostics.FirstReasoningAt == 0 {
			diagnostics.FirstReasoningAt = now
		}
		diagnostics.LastReasoningAt = now
	}
	if visible {
		diagnostics.VisibleChunks++
		diagnostics.VisibleContentBytes += int64(max(0, visibleBytes))
	}
	diagnostics.ToolDeltaCount += int64(max(0, toolDeltas))
	for i := range diagnostics.Attempts {
		item := &diagnostics.Attempts[i]
		if item.Attempt != attempt {
			continue
		}
		if visibleBytes > 0 && item.OutputTextPresent == nil {
			present := true
			item.OutputTextPresent = &present
		}
		break
	}
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordKeepalive(at time.Time, phase string) {
	if trace == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	atMillis := at.UnixMilli()
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.KeepalivePings++
	if diagnostics.FirstKeepaliveAt == 0 {
		diagnostics.FirstKeepaliveAt = atMillis
	}
	diagnostics.LastKeepaliveAt = atMillis
	diagnostics.LastKeepalivePhase = phase
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordReasoningBuffered(frameBytes int) {
	if trace == nil || frameBytes <= 0 {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.ReasoningChunksBuffered++
	diagnostics.ReasoningFrameBytes += int64(frameBytes)
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordReasoningBufferOverflow(droppedChunks, droppedBytes int) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.ReasoningBufferOverflows++
	diagnostics.ReasoningChunksBuffered -= int64(max(0, droppedChunks))
	if diagnostics.ReasoningChunksBuffered < 0 {
		diagnostics.ReasoningChunksBuffered = 0
	}
	diagnostics.ReasoningBufferDropped += int64(max(0, droppedBytes))
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) recordReasoningBufferFlush(chunks int) {
	if trace == nil || chunks <= 0 {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	diagnostics.ReasoningChunksFlushed += int64(chunks)
	diagnostics.ReasoningBufferFlushAt = time.Now().UnixMilli()
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) markRuntimeTerminal(ctx context.Context, terminalSource string, err error) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	if trace.diagnostics != nil && trace.diagnostics.TerminalAt == 0 {
		trace.diagnostics.TerminalAt = time.Now().UnixMilli()
		trace.diagnostics.TerminalSource = terminalSource
		trace.diagnostics.PersistenceState = model.RelayLogPersistencePending
		if err != nil && ctx != nil && ctx.Err() != nil {
			trace.diagnostics.CancelledAt = trace.diagnostics.TerminalAt
			trace.diagnostics.CancelReason = context.Cause(ctx).Error()
		}
	}
	trace.mutex.Unlock()
	relaylog.UpdateLiveRequest(trace.id, func(entry *relaylog.LiveRequest) {
		entry.State = "completed"
		entry.PersistenceState = model.RelayLogPersistencePending
	})
}

func (trace *relayRequestTrace) markAttemptOutputTextPresent(attempt int, present *bool, channelID int, protocol string) {
	if trace == nil || present == nil {
		return
	}
	trace.mutex.Lock()
	diagnostics := trace.ensureDiagnosticsLocked()
	found := false
	for i := range diagnostics.Attempts {
		item := &diagnostics.Attempts[i]
		if item.Attempt != attempt {
			continue
		}
		found = true
		if item.OutputTextPresent == nil {
			item.OutputTextPresent = present
		}
		break
	}
	// Hedge lanes deliberately remove the request trace before forwarding, so
	// only the selected lane can publish this attempt afterward.
	if !found && present != nil {
		diagnostics.Attempts = append(diagnostics.Attempts, model.RelayAttemptDiagnostics{
			Attempt:           attempt,
			ChannelID:         channelID,
			Protocol:          protocol,
			OutputTextPresent: present,
		})
	}
	trace.mutex.Unlock()
}

func (trace *relayRequestTrace) startDiagnosticAttempt(attempt, channel int, protocol string, ctx context.Context) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	trace.ensureDiagnosticsLocked()
	item := model.RelayAttemptDiagnostics{Attempt: attempt, ChannelID: channel, Protocol: protocol, StartedAt: time.Now().UnixMilli()}
	if deadline, ok := ctx.Deadline(); ok {
		item.DeadlineAt = deadline.UnixMilli()
	}
	trace.diagnostics.Attempts = append(trace.diagnostics.Attempts, item)
}

func (trace *relayRequestTrace) recordUpstreamError(attempt int, err error) {
	if trace == nil {
		return
	}
	evidence := upstreamErrorEvidence(err)
	if evidence == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	for i := range trace.ensureDiagnosticsLocked().Attempts {
		if trace.diagnostics.Attempts[i].Attempt == attempt {
			trace.diagnostics.Attempts[i].UpstreamError = evidence
			return
		}
	}
}

func (trace *relayRequestTrace) streamDiagnosticsLocked(attempt int) *model.RelayStreamDiagnostics {
	diagnostics := trace.ensureDiagnosticsLocked()
	for i := range diagnostics.Attempts {
		item := &diagnostics.Attempts[i]
		if item.Attempt != attempt {
			continue
		}
		stream := &model.RelayStreamDiagnostics{}
		if item.Stream != nil {
			*stream = *item.Stream
		}
		item.Stream = stream
		return stream
	}

	diagnostics.Attempts = append(diagnostics.Attempts, model.RelayAttemptDiagnostics{
		Attempt: attempt,
		Stream:  &model.RelayStreamDiagnostics{},
	})
	return diagnostics.Attempts[len(diagnostics.Attempts)-1].Stream
}

func (trace *relayRequestTrace) recordIncompleteStreamEvent(attempt int, eventIndex, eventBytes int64) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	stream := trace.streamDiagnosticsLocked(attempt)
	stream.IncompleteEventIndex = eventIndex
	stream.IncompleteEventBytes = eventBytes
}

func (trace *relayRequestTrace) recordStreamFailure(attempt int, stage, kind string, eventIndex, eventBytes int64) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	stream := trace.streamDiagnosticsLocked(attempt)
	stream.FailureStage = stage
	stream.FailureKind = kind
	stream.FailureEventIndex = eventIndex
	stream.FailureEventBytes = eventBytes
}

func (trace *relayRequestTrace) endDiagnosticAttempt(attempt int, ctx context.Context, terminal bool, outputTextPresent *bool) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	if trace.diagnostics == nil {
		return
	}
	for i := range trace.diagnostics.Attempts {
		item := &trace.diagnostics.Attempts[i]
		if item.Attempt != attempt {
			continue
		}
		item.EndedAt = time.Now().UnixMilli()
		if terminal {
			item.TerminalSource = item.Protocol
		}
		if outputTextPresent != nil && item.OutputTextPresent == nil {
			item.OutputTextPresent = outputTextPresent
		}
		if ctx.Err() != nil {
			item.CancelReason = context.Cause(ctx).Error()
		}
	}
}

func (trace *relayRequestTrace) diagnosticsSnapshot() *model.RelayDiagnostics {
	if trace == nil {
		return nil
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	if trace.diagnostics == nil {
		return nil
	}
	result := *trace.diagnostics
	result.Attempts = append([]model.RelayAttemptDiagnostics(nil), result.Attempts...)
	result.RoutingConflicts = append([]string(nil), result.RoutingConflicts...)
	result.WriterAcceptedBytes = trace.clientWriteBytes
	return &result
}

func (req *relayRequest) clientCancelled() bool {
	return req.streamSession == nil && isClientDisconnected(req.clientCtx)
}

func (trace *relayRequestTrace) recordRoutingConflicts(conflicts []string) {
	if trace == nil || len(conflicts) == 0 {
		return
	}
	trace.mutex.Lock()
	defer trace.mutex.Unlock()
	if trace.diagnostics == nil {
		return
	}
	for _, conflict := range conflicts {
		if len(trace.diagnostics.RoutingConflicts) >= 64 {
			break
		}
		trace.diagnostics.RoutingConflicts = append(trace.diagnostics.RoutingConflicts, conflict)
	}
}
