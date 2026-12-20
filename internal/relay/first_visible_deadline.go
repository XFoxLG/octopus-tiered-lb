package relay

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

// The recovery deadline belongs to the request. Candidate deadlines belong to
// individual attempts, including speculative hedge lanes.
type firstVisibleDeadlineState struct {
	mu       sync.Mutex
	deadline time.Time
	finished bool
}

func newFirstVisibleRecovery(receivedAt time.Time, seconds int) *firstVisibleDeadlineState {
	if seconds <= 0 {
		return nil
	}
	return &firstVisibleDeadlineState{deadline: receivedAt.Add(time.Duration(seconds) * time.Second)}
}

func effectiveFirstVisibleRecoveryTimeout(group dbmodel.Group) (int, error) {
	if group.FirstVisibleRecoveryTimeoutSeconds != nil {
		seconds := *group.FirstVisibleRecoveryTimeoutSeconds
		if seconds < 0 || seconds > 86400 {
			return 0, fmt.Errorf("group %d first-visible recovery timeout is out of range: %d", group.ID, seconds)
		}
		return seconds, nil
	}
	seconds, err := setting.GetInt(dbmodel.SettingKeyRelayFirstVisibleRecoveryTimeout)
	if err != nil {
		return 0, fmt.Errorf("read global first-visible recovery timeout: %w", err)
	}
	if seconds < 0 || seconds > 86400 {
		return 0, fmt.Errorf("global first-visible recovery timeout is out of range: %d", seconds)
	}
	return seconds, nil
}

func isStreamingChatRequest(endpointType string, request *model.InternalLLMRequest) bool {
	return request != nil && request.Stream != nil && *request.Stream &&
		dbmodel.IsConversationEndpointType(endpointType) &&
		request.EmbeddingInput == nil && request.Audio == nil &&
		!slices.Contains(request.Modalities, "image") && !slices.Contains(request.Modalities, "audio")
}

func (req *relayRequest) ensureFirstVisibleDeadlineState() *firstVisibleDeadlineState {
	if req.firstVisibleDeadline == nil {
		req.firstVisibleDeadline = &firstVisibleDeadlineState{}
	}
	return req.firstVisibleDeadline
}

func (req *relayRequest) recoveryDeadline() time.Time {
	if req == nil || req.firstVisibleDeadline == nil {
		return time.Time{}
	}
	state := req.firstVisibleDeadline
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.finished {
		return time.Time{}
	}
	return state.deadline
}

func (req *relayRequest) firstVisibleRecoveryExpired() bool {
	deadline := req.recoveryDeadline()
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

func (req *relayRequest) finishFirstVisibleRecovery() {
	if req == nil || req.firstVisibleDeadline == nil {
		return
	}
	state := req.firstVisibleDeadline
	state.mu.Lock()
	state.finished = true
	state.mu.Unlock()
}

func (ra *relayAttempt) finishFirstVisibleRecovery() {
	if ra.c != nil {
		if writer, ok := ra.c.Writer.(*relayHedgeWriter); ok && !writer.Written() {
			return
		}
	}
	ra.relayRequest.finishFirstVisibleRecovery()
}

type firstVisibleDispatchGuard struct {
	ctx           context.Context
	cancel        context.CancelFunc
	timer         *time.Timer
	recoveryTimer *time.Timer
	timedOut      atomic.Bool
}

func (ra *relayAttempt) firstVisibleTimeoutEnabled() bool {
	if ra == nil || ra.taskState != nil {
		return false
	}
	// Direct internal sendRequest callers can supply a candidate timeout before
	// a parsed request is attached.
	if ra.relayRequest == nil {
		return true
	}
	if ra.internalRequest == nil && ra.groupEndpointType == "" {
		return true
	}
	return isStreamingChatRequest(ra.groupEndpointType, ra.internalRequest)
}

func (req *relayRequest) firstVisibleRecoveryEnabled() bool {
	return req != nil && isStreamingChatRequest(req.groupEndpointType, req.internalRequest)
}

func firstVisibleRecoveryAppliesToPlan(req *relayRequest, plan dbmodel.ConnectionPlan) bool {
	if !req.firstVisibleRecoveryEnabled() {
		return false
	}
	return plan.Endpoint == nil || plan.Endpoint.EffectiveTransport() != dbmodel.EndpointTransportCatieTasks
}

func (ra *relayAttempt) withFirstVisibleDeadline(parent context.Context, seconds int) *firstVisibleDispatchGuard {
	ctx, cancel := context.WithCancel(parent)
	guard := &firstVisibleDispatchGuard{ctx: ctx, cancel: cancel}
	ra.firstVisibleParent = parent
	ra.firstVisibleCandidateDeadline = time.Time{}
	if !ra.firstVisibleTimeoutEnabled() {
		return guard
	}
	if seconds > 0 {
		ra.firstVisibleCandidateDeadline = time.Now().Add(time.Duration(seconds) * time.Second)
		guard.timer = time.AfterFunc(time.Until(ra.firstVisibleCandidateDeadline), func() {
			if parent.Err() == nil {
				guard.timedOut.Store(true)
			}
			cancel()
		})
	}
	if deadline := ra.recoveryDeadline(); !deadline.IsZero() {
		guard.recoveryTimer = time.AfterFunc(time.Until(deadline), func() {
			if parent.Err() == nil && ra.firstVisibleRecoveryExpired() {
				cancel()
			}
		})
	}
	return guard
}

func (g *firstVisibleDispatchGuard) Context() context.Context { return g.ctx }

func (g *firstVisibleDispatchGuard) ResponseHeadersReceived() {
	if g != nil && g.timer != nil {
		g.timer.Stop()
	}
}

func (g *firstVisibleDispatchGuard) TimedOut() bool {
	return g != nil && g.timedOut.Load()
}

func (g *firstVisibleDispatchGuard) Close() {
	if g != nil {
		if g.timer != nil {
			g.timer.Stop()
		}
		if g.recoveryTimer != nil {
			g.recoveryTimer.Stop()
		}
		g.cancel()
	}
}

func (ra *relayAttempt) firstVisibleDeadline() time.Time {
	if !ra.firstVisibleTimeoutEnabled() {
		return time.Time{}
	}
	deadline := ra.recoveryDeadline()
	candidate := ra.firstVisibleCandidateDeadline
	if !candidate.IsZero() && (deadline.IsZero() || candidate.Before(deadline)) {
		deadline = candidate
	}
	return deadline
}

func (ra *relayAttempt) remainingFirstVisibleDeadline() (time.Duration, bool) {
	deadline := ra.firstVisibleDeadline()
	if deadline.IsZero() {
		return 0, false
	}
	return max(time.Until(deadline), 0), true
}

func (ra *relayAttempt) firstVisibleDeadlineApplies(ctx context.Context) bool {
	deadline := ra.firstVisibleDeadline()
	if deadline.IsZero() || time.Now().Before(deadline) {
		return false
	}
	if ra.firstVisibleParent != nil && ra.firstVisibleParent.Err() != nil {
		return false
	}
	if ctx == nil {
		return true
	}
	ctxDeadline, ok := ctx.Deadline()
	return !ok || deadline.Before(ctxDeadline)
}

func (ra *relayAttempt) firstVisibleTimeoutError() error {
	if ra != nil && ra.firstVisibleParent != nil && ra.firstVisibleParent.Err() != nil {
		return ra.firstVisibleParent.Err()
	}
	if ra != nil && ra.operationCtx != nil && ra.operationCtx.Err() != nil {
		return ra.operationCtx.Err()
	}
	if ra != nil && ra.firstVisibleRecoveryExpired() {
		return errFirstVisibleOutputTimeout
	}
	// Keep the existing first-visible error identity for callers that recognize
	// output timeouts, while exposing candidate attribution to routing.
	seconds := 0
	if ra != nil {
		seconds = ra.firstTokenTimeOutSec
	}
	return fmt.Errorf("%w: %w (%ds)", errFirstVisibleCandidateTimeout, errFirstVisibleOutputTimeout, seconds)
}
