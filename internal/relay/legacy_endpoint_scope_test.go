package relay

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

)

func TestLegacyFailureHintExpiresWithoutBlockingEndpointScopes(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetFailureHintCache()
			t.Cleanup(resetFailureHintCache)

			const channelID = 993104
			const keyID = 63
			const modelName = "legacy-hint-fixture"
			recordFailureHint(channelID, keyID, modelName,
				RetryDecision{Scope: ScopeSameChannel, Reason: "rate limited", Code: http.StatusTooManyRequests, IsError: true},
				nil, 1)

			if _, ok := globalFailureHintCache.get(channelID, keyID, modelName); !ok {
				t.Fatal("legacy failure hint was not visible to an unscoped lookup")
			}
			for _, scope := range []string{"endpoint-a", "endpoint-b"} {
				if _, ok := globalFailureHintCache.get(channelID, keyID, modelName, scope); ok {
					t.Fatalf("legacy failure hint blocked independent endpoint %q", scope)
				}
			}

			// The one-second rate-limit cooldown caps this hint's TTL. synctest
			// advances the deadline without a wall-clock sleep.
			time.Sleep(2 * time.Second)
			if _, ok := globalFailureHintCache.get(channelID, keyID, modelName); ok {
				t.Fatal("legacy failure hint remained after its TTL")
			}
		})
	})

	t.Run("redis", func(t *testing.T) {
		mr := newRelayTestRedis(t)
		resetFailureHintCache()
		t.Cleanup(resetFailureHintCache)

		const channelID = 993105
		const keyID = 64
		const modelName = "legacy-hint-fixture"
		recordFailureHint(channelID, keyID, modelName,
			RetryDecision{Scope: ScopeSameChannel, Reason: "rate limited", Code: http.StatusTooManyRequests, IsError: true},
			nil, 1)

		if _, ok := globalFailureHintCache.get(channelID, keyID, modelName); !ok {
			t.Fatal("legacy Redis failure hint was not visible to an unscoped lookup")
		}
		for _, scope := range []string{"endpoint-a", "endpoint-b"} {
			if _, ok := globalFailureHintCache.get(channelID, keyID, modelName, scope); ok {
				t.Fatalf("legacy Redis failure hint blocked independent endpoint %q", scope)
			}
		}

		mr.FastForward(2 * time.Second)
		if _, ok := globalFailureHintCache.get(channelID, keyID, modelName); ok {
			t.Fatal("legacy Redis failure hint remained after its TTL")
		}
	})
}
