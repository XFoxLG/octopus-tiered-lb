package relay

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

type recoveryCandidate struct {
	channel *model.Channel
	model   string
	scope   string
}
type recoveryCandidates map[string]recoveryCandidate

func (c recoveryCandidates) observe(channel *model.Channel, modelName string, scopes ...string) {
	if len(scopes) == 0 {
		c[fmt.Sprintf("%d:%s", channel.ID, modelName)] = recoveryCandidate{channel: channel, model: modelName}
		return
	}
	for _, scope := range scopes {
		c[fmt.Sprintf("%d:%q:%q", channel.ID, modelName, scope)] = recoveryCandidate{channel: channel, model: modelName, scope: scope}
	}
}

// Every eligible candidate must have a known cooldown. Disabled, unsupported,
// missing-key and unknown-time targets cannot fabricate a global recovery ETA.
func (c recoveryCandidates) earliestRecovery(requestRejectedTargets map[string]bool) time.Time {
	if len(c) == 0 {
		return time.Time{}
	}
	var earliest time.Time
	for _, candidate := range c {
		var keyRemaining time.Duration
		eligible, recoverable := false, false
		allKeysCooling := true
		for _, key := range candidate.channel.Keys {
			modelListed := model.ModelMatches(key.SupportedModels, candidate.model)
			if !key.Enabled || key.ChannelKey == "" || (!modelListed && !candidate.channel.AutoSyncKeyModels) {
				continue
			}
			eligible = true
			if requestRejectedTargets[recoveryTargetKey(candidate.channel.ID, key.ID, candidate.model)] {
				continue
			}
			recoverable = true
			blocked, remaining := balancer.KeyCooldownRemaining(candidate.channel.ID, key.ID, candidate.model, candidate.scope)
			if !blocked || remaining <= 0 {
				allKeysCooling = false
				continue
			}
			if keyRemaining == 0 || remaining < keyRemaining {
				keyRemaining = remaining
			}
		}
		if !eligible {
			return time.Time{}
		}
		if !recoverable {
			continue
		}
		channelBlocked, channelRemaining := balancer.IsChannelRateLimited(candidate.channel.ID, candidate.model, candidate.scope)
		if channelBlocked && channelRemaining <= 0 {
			return time.Time{}
		}
		var remaining time.Duration
		if channelBlocked {
			remaining = channelRemaining
		}
		if allKeysCooling {
			remaining = max(remaining, keyRemaining)
		}
		if remaining <= 0 {
			return time.Time{}
		}
		until := time.Now().Add(remaining)
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}

type candidatesCoolingError struct{ until time.Time }

func (e *candidatesCoolingError) Error() string {
	return fmt.Sprintf("all eligible upstream targets are cooling down; earliest scheduled retry at %s", e.until.UTC().Format(time.RFC3339))
}

type modelTargetsUnavailableClientError struct{}

func (*modelTargetsUnavailableClientError) Error() string {
	return "当前没有上游接受分组配置的模型映射，请检查渠道模型名称，或稍后重试。"
}

func (e *candidatesCoolingError) clientMessage() string {
	beijing := time.FixedZone("UTC+08:00", 8*60*60)
	return fmt.Sprintf("所有可用上游目标均在冷却中，预计最早于 %s（北京时间，UTC+08:00）可重试。", e.until.In(beijing).Format("2006-01-02 15:04:05"))
}

func writeCandidatesCooling(c *gin.Context, err *candidatesCoolingError) {
	seconds := max(1, int(math.Ceil(time.Until(err.until).Seconds())))
	if c.Writer.Written() {
		writeClientTerminalError(c, nil, outbound.OutboundTypeOpenAIChat, http.StatusServiceUnavailable, errors.New(err.clientMessage()))
		return
	}
	c.Header("Retry-After", strconv.Itoa(seconds))
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": err.clientMessage(), "type": "upstream_unavailable", "code": "upstream_recovery_pending", "retry_after": seconds, "retry_at": err.until.UTC().Format(time.RFC3339)}})
}

func requestSpecificRecoveryFailure(decision RetryDecision) bool {
	if decision.UpstreamError == nil {
		return false
	}
	switch decision.UpstreamError.Category {
	case "insufficient_balance", "region_restricted", "protocol_no_route", "model_unavailable", "reasoning_incompatible":
		return true
	default:
		return false
	}
}

func recoveryTargetKey(channelID, keyID int, modelName string) string {
	return fmt.Sprintf("%d:%d:%s", channelID, keyID, modelName)
}
