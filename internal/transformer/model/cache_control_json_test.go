package model

import (
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer"
)

func TestCompatibleCacheControlIsInputOnly(t *testing.T) {
	const body = `{"model":"fixture","messages":[{"role":"user","content":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}],"cache_control":{"type":"ephemeral","ttl":"5m"},"tool_calls":[{"id":"fixture","type":"function","function":{"name":"fixture","arguments":"{}"},"cache_control":{"type":"ephemeral","ttl":"1h"}}]}],"tools":[{"type":"function","function":{"name":"fixture","parameters":{}},"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`
	var request InternalLLMRequest
	if err := transformer.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	controls := []*CacheControl{request.Messages[0].CacheControl, request.Messages[0].Content.MultipleContent[0].CacheControl, request.Messages[0].ToolCalls[0].CacheControl, request.Tools[0].CacheControl}
	for _, control := range controls {
		if control == nil || control.Type != "ephemeral" || control.TTL == "" {
			t.Fatal("compatible client marker missing")
		}
	}
	copy := CloneForAttempt(&request)
	copy.Messages[0].CacheControl.TTL = "1h"
	if request.Messages[0].CacheControl.TTL != "5m" {
		t.Fatal("cloned marker mutated client request")
	}
	wire, err := transformer.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "cache_control") {
		t.Fatal("generic wire gained a provider-only field")
	}
}
