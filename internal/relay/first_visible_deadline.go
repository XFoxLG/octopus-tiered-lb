package relay

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

type firstVisibleDeadlineState struct {
	mu       sync.Mutex
	deadline time.Time
}

type firstVisibleDispatchGuard struct {
	ctx      context.Context
	parent   context.Context
	request  *relayRequest
	cancel   context.CancelFunc
	timer    *time.Timer
	timedOut atomic.Bool
}

type firstVisibleResponseBody struct {
	io.ReadCloser
	timeoutSeconds int
	parent         context.Context
	mu             sync.Mutex
	timedOut       bool
	completed      bool
	stopped        bool
	closeOnce      sync.Once
	timer          *time.Timer
}

func (body *firstVisibleResponseBody) Read(payload []byte) (int, error) {
	n, err := body.ReadCloser.Read(payload)
	body.mu.Lock()
	if err == io.EOF {
		body.completed = true
	}
	timedOut := body.timedOut
	body.mu.Unlock()
	if timedOut {
		return n, fmt.Errorf("%w (%ds)", errFirstVisibleOutputTimeout, body.timeoutSeconds)
	}
	return n, err
}

func (body *firstVisibleResponseBody) Close() error {
	var closeErr error
	body.closeOnce.Do(func() {
		closeErr = body.ReadCloser.Close()
	})
	return closeErr
}

func (body *firstVisibleResponseBody) Stop() {
	if body == nil {
		return
	}
	body.mu.Lock()
	body.stopped = true
	if body.timer != nil {
		body.timer.Stop()
	}
	body.mu.Unlock()
}

func (g *firstVisibleDispatchGuard) watchResponseBody(body io.ReadCloser, timeoutSeconds int) *firstVisibleResponseBody {
	watched := &firstVisibleResponseBody{
		ReadCloser:     body,
		timeoutSeconds: timeoutSeconds,
		parent:         g.parent,
	}
	if g == nil || timeoutSeconds <= 0 || g.request == nil {
		return watched
	}
	remaining, ok := g.request.remainingFirstVisibleDeadline()
	if !ok {
		return watched
	}
	if remaining <= 0 {
		watched.mu.Lock()
		watched.timedOut = true
		watched.mu.Unlock()
		_ = watched.Close()
		return watched
	}

	watched.timer = time.AfterFunc(remaining, func() {
		watched.mu.Lock()
		if watched.stopped || watched.completed || watched.parent.Err() != nil {
			watched.mu.Unlock()
			return
		}
		watched.timedOut = true
		watched.mu.Unlock()
		_ = watched.Close()
	})
	return watched
}

func (req *relayRequest) ensureFirstVisibleDeadlineState() *firstVisibleDeadlineState {
	if req == nil {
		return nil
	}
	if req.firstVisibleDeadline == nil {
		req.firstVisibleDeadline = &firstVisibleDeadlineState{}
	}
	return req.firstVisibleDeadline
}

// withFirstVisibleDeadline attaches the request-wide first visible output
// deadline to an upstream attempt. The absolute deadline is armed exactly once
// and includes DNS, dial, TLS, HTTP response headers, retry, hedge, and protocol
// fallback time. Paths that arm the deadline are all real upstream dispatches.
func (req *relayRequest) withFirstVisibleDeadline(parent context.Context, seconds int) *firstVisibleDispatchGuard {
	if req == nil || seconds <= 0 {
		return &firstVisibleDispatchGuard{ctx: parent, parent: parent, request: req, cancel: func() {}}
	}

	state := req.ensureFirstVisibleDeadlineState()
	state.mu.Lock()
	if state.deadline.IsZero() {
		startedAt := req.requestStartedAt
		if startedAt.IsZero() {
			startedAt = time.Now()
		}
		state.deadline = startedAt.Add(time.Duration(seconds) * time.Second)
	}
	deadline := state.deadline
	state.mu.Unlock()

	ctx, cancel := context.WithCancel(parent)
	guard := &firstVisibleDispatchGuard{ctx: ctx, parent: parent, request: req, cancel: cancel}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		guard.timedOut.Store(true)
		cancel()
		return guard
	}
	guard.timer = time.AfterFunc(remaining, func() {
		// A whole-request or attempt deadline expiring first must retain its
		// original attribution. Only the request-wide first-visible timer owns
		// this cancellation when the parent is still live.
		if parent.Err() == nil {
			guard.timedOut.Store(true)
		}
		cancel()
	})
	return guard
}

func (g *firstVisibleDispatchGuard) Context() context.Context {
	if g == nil || g.ctx == nil {
		return context.Background()
	}
	return g.ctx
}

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
		g.cancel()
	}
}

// firstVisibleDeadlineApplies verifies that ctx's expiry is the first-visible
// deadline rather than an earlier whole-request or per-attempt timeout.
func (req *relayRequest) firstVisibleDeadlineApplies(ctx context.Context) bool {
	if req == nil || ctx == nil {
		return false
	}

	state := req.firstVisibleDeadline
	if state == nil {
		return false
	}
	state.mu.Lock()
	firstVisible := state.deadline
	state.mu.Unlock()
	if firstVisible.IsZero() || time.Now().Before(firstVisible) {
		return false
	}

	ctxDeadline, ok := ctx.Deadline()
	return !ok || firstVisible.Before(ctxDeadline)
}

func (req *relayRequest) remainingFirstVisibleDeadline() (time.Duration, bool) {
	if req == nil {
		return 0, false
	}
	state := req.firstVisibleDeadline
	if state == nil {
		return 0, false
	}
	state.mu.Lock()
	deadline := state.deadline
	state.mu.Unlock()
	if deadline.IsZero() {
		return 0, false
	}
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	return remaining, true
}
