package handlers

import (
	"encoding/json"
	"testing"

	"github.com/lingyuins/octopus/internal/model"
)

func TestChannelCacheOptInPayload(t *testing.T) {
	for _, body := range []string{`{}`, `{"anthropic_auto_caching_enabled":false}`, `{"anthropic_auto_caching_enabled":true}`} {
		var payload channelRequestPayload
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.toChannel().AnthropicAutoCachingEnabled != (body == `{"anthropic_auto_caching_enabled":true}`) {
			t.Fatal("create payload lost explicit opt-in")
		}
		var update model.ChannelUpdateRequest
		if err := json.Unmarshal([]byte(body), &update); err != nil {
			t.Fatal(err)
		}
		if (update.AnthropicAutoCachingEnabled == nil) != (body == `{}`) {
			t.Fatal("update payload lost omission semantics")
		}
	}
}
