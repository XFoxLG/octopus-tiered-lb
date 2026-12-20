package channel

import (
	"context"
	"testing"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
)

func TestAnthropicAutomaticCachingChannelRoundTrip(t *testing.T) {
	setupBatchGroupTest(t)
	channel := &model.Channel{Name: "cache-opt-in", GroupID: 1, Enabled: true}
	if err := Create(channel, context.Background()); err != nil {
		t.Fatal(err)
	}
	if channel.AnthropicAutoCachingEnabled {
		t.Fatal("new channel opted in implicitly")
	}
	for _, enabled := range []bool{true, false} {
		updated, err := Update(&model.ChannelUpdateRequest{ID: channel.ID, AnthropicAutoCachingEnabled: &enabled}, context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if updated.AnthropicAutoCachingEnabled != enabled {
			t.Fatal("cache did not reflect update")
		}
		name := "cache-opt-in-renamed"
		if _, err := Update(&model.ChannelUpdateRequest{ID: channel.ID, Name: &name}, context.Background()); err != nil {
			t.Fatal(err)
		}
		var stored model.Channel
		if err := db.GetDB().First(&stored, channel.ID).Error; err != nil {
			t.Fatal(err)
		}
		if stored.AnthropicAutoCachingEnabled != enabled {
			t.Fatal("stored opt-in changed during unrelated update")
		}
	}
}
