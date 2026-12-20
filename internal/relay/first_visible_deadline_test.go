package relay

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func firstVisibleTestAttempt(req *relayRequest) *relayAttempt {
	stream := true
	if req.internalRequest == nil {
		req.internalRequest = &model.InternalLLMRequest{Stream: &stream}
	}
	return &relayAttempt{relayRequest: req, firstTokenTimeOutSec: 2}
}

func TestFirstVisibleRecoveryStartsAtArrivalAndCandidateRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrival := time.Now()
		req := &relayRequest{firstVisibleDeadline: newFirstVisibleRecovery(arrival, 5)}
		time.Sleep(time.Second)
		first := firstVisibleTestAttempt(req)
		guard := first.withFirstVisibleDeadline(context.Background(), 2)
		defer guard.Close()
		time.Sleep(time.Second)
		retry := firstVisibleTestAttempt(req)
		retryGuard := retry.withFirstVisibleDeadline(context.Background(), 2)
		defer retryGuard.Close()
		if !req.recoveryDeadline().Equal(arrival.Add(5 * time.Second)) {
			t.Fatal("retry changed request recovery deadline")
		}
		if !retry.firstVisibleCandidateDeadline.Equal(first.firstVisibleCandidateDeadline.Add(time.Second)) {
			t.Fatal("retry did not restart candidate deadline")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !guard.TimedOut() || retryGuard.TimedOut() {
			t.Fatal("candidate timers were shared across attempts")
		}
		if !errors.Is(first.firstVisibleTimeoutError(), errFirstVisibleCandidateTimeout) {
			t.Fatal("candidate expiry attributed to total recovery")
		}
	})
}

func TestFirstVisibleDeadlineDoesNotOverrideEarlierBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := &relayRequest{firstVisibleDeadline: newFirstVisibleRecovery(time.Now(), 60)}
		attempt := firstVisibleTestAttempt(req)
		budgetCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		guard := attempt.withFirstVisibleDeadline(budgetCtx, 2)
		defer guard.Close()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if guard.TimedOut() || attempt.firstVisibleDeadlineApplies(guard.Context()) {
			t.Fatal("earlier request budget attributed to first-visible timeout")
		}
		if !errors.Is(attempt.firstVisibleTimeoutError(), context.DeadlineExceeded) {
			t.Fatal("request deadline identity was lost")
		}
	})
}

func TestFirstVisibleRecoveryStopsPermanentlyAfterDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := &relayRequest{firstVisibleDeadline: newFirstVisibleRecovery(time.Now(), 2)}
		attempt := firstVisibleTestAttempt(req)
		guard := attempt.withFirstVisibleDeadline(context.Background(), 0)
		defer guard.Close()
		guard.ResponseHeadersReceived()
		req.finishFirstVisibleRecovery()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if req.firstVisibleRecoveryExpired() || guard.Context().Err() != nil {
			t.Fatal("completed recovery cancelled a long stream")
		}
		cloned := *req
		if cloned.firstVisibleDeadline != req.firstVisibleDeadline || !cloned.recoveryDeadline().IsZero() {
			t.Fatal("request clone detached completed recovery state")
		}
	})
}

func TestFirstVisibleHeadersStopCandidateDispatchTimerOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := &relayRequest{firstVisibleDeadline: newFirstVisibleRecovery(time.Now(), 3)}
		attempt := firstVisibleTestAttempt(req)
		guard := attempt.withFirstVisibleDeadline(context.Background(), 1)
		defer guard.Close()
		guard.ResponseHeadersReceived()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if guard.TimedOut() || guard.Context().Err() != nil {
			t.Fatal("dispatch timer cut body after response headers")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if guard.Context().Err() == nil || !req.firstVisibleRecoveryExpired() {
			t.Fatal("headers disabled request recovery budget")
		}
	})
}

func TestFirstVisibleRecoverySettingInheritanceAndZero(t *testing.T) {
	cache := setting.GetCache()
	key := dbmodel.SettingKeyRelayFirstVisibleRecoveryTimeout
	previous, existed := cache.Get(key)
	t.Cleanup(func() {
		if existed {
			cache.Set(key, previous)
		} else {
			cache.Del(key)
		}
	})
	cache.Del(key)
	if _, err := effectiveFirstVisibleRecoveryTimeout(dbmodel.Group{}); err == nil {
		t.Fatal("missing setting was accepted")
	}
	cache.Set(key, "90")
	if got, err := effectiveFirstVisibleRecoveryTimeout(dbmodel.Group{}); err != nil || got != 90 {
		t.Fatalf("inherited global = %d, err=%v", got, err)
	}
	zero := 0
	if got, err := effectiveFirstVisibleRecoveryTimeout(dbmodel.Group{FirstVisibleRecoveryTimeoutSeconds: &zero}); err != nil || got != 0 {
		t.Fatalf("explicit zero = %d, err=%v", got, err)
	}
	synctest.Test(t, func(t *testing.T) {
		attempt := firstVisibleTestAttempt(&relayRequest{firstVisibleDeadline: newFirstVisibleRecovery(time.Now(), 0)})
		guard := attempt.withFirstVisibleDeadline(context.Background(), 1)
		defer guard.Close()
		time.Sleep(time.Second)
		synctest.Wait()
		if attempt.firstVisibleRecoveryExpired() || !guard.TimedOut() {
			t.Fatal("zero recovery disabled candidate timeout")
		}
	})
}

func TestFirstVisibleRecoverySettingRejectsInvalidGlobalState(t *testing.T) {
	cache := setting.GetCache()
	key := dbmodel.SettingKeyRelayFirstVisibleRecoveryTimeout
	previous, existed := cache.Get(key)
	t.Cleanup(func() {
		if existed {
			cache.Set(key, previous)
		} else {
			cache.Del(key)
		}
	})
	for _, value := range []string{"-1", "86401", "invalid"} {
		t.Run(value, func(t *testing.T) {
			cache.Set(key, value)
			if _, err := effectiveFirstVisibleRecoveryTimeout(dbmodel.Group{}); err == nil {
				t.Fatalf("invalid global timeout %q was accepted", value)
			}
		})
	}
}
