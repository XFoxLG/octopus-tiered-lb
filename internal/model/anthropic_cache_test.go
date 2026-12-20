package model

import (
	"context"
	"io"
	"strings"
	"testing"

	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestChannelAutomaticCachingRequiresBothOptIns(t *testing.T) {
	original := AnthropicAutoCachingEnabledFunc
	t.Cleanup(func() { AnthropicAutoCachingEnabledFunc = original })
	for _, test := range []struct {
		global, channel bool
		protocol        string
		mode            string
		want            bool
	}{
		{true, false, "messages", "convert", false},
		{false, true, "messages", "convert", false},
		{true, true, "messages", "convert", true},
		{true, true, "chat", "convert", false},
		{true, true, "messages", "raw", false},
		{true, true, "messages", "passthrough", false},
	} {
		AnthropicAutoCachingEnabledFunc = func() bool { return test.global }
		endpoint := connectionFixture(test.protocol)
		endpoint.ForwardMode = test.mode
		channel := Channel{AnthropicAutoCachingEnabled: test.channel}
		plan := ConnectionPlan{Endpoint: &endpoint, AdapterType: endpoint.AdapterType()}
		if test.mode == "raw" {
			plan.AdapterType = outbound.OutboundTypeRaw
		} else if test.mode == "passthrough" {
			plan.AdapterType = outbound.OutboundTypePassthrough
		}
		request := connectionRequest(tm.APIFormatAnthropicMessage)
		request.RawRequest = []byte(`{ "model": "test-model", "messages": [{"role":"user","content":"fixture"}] }`)
		request.RawPath = "/v1/messages"
		built, err := channel.BuildConnectionRequest(context.Background(), plan, plan.Adapter(), request, "")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(built.Body)
		built.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), `"cache_control"`) != test.want {
			t.Fatalf("global=%v channel=%v protocol=%s mode=%s wrong cache marker", test.global, test.channel, test.protocol, test.mode)
		}
		if (test.mode == "raw" || test.mode == "passthrough") && string(body) != string(request.RawRequest) {
			t.Fatal("passthrough body changed")
		}
	}
}

func TestAnthropicAutomaticCachingSettingDefaultAndValidation(t *testing.T) {
	found := false
	for _, setting := range DefaultSettings() {
		if setting.Key == SettingKeyAnthropicAutoCachingEnabled {
			found = setting.Value == "true"
		}
	}
	if !found {
		t.Fatal("automatic caching default must be enabled")
	}
	for _, value := range []string{"true", "false", "invalid"} {
		setting := Setting{Key: SettingKeyAnthropicAutoCachingEnabled, Value: value}
		err := setting.Validate()
		if (err == nil) != (value != "invalid") {
			t.Fatalf("value %q validation = %v", value, err)
		}
	}
}
