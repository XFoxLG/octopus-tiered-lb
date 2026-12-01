package store

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/redis/go-redis/v9"
)

func TestRedisChannelDelayRoundTrip(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer c.Close()

	ds := newRedisChannelDelay(c)
	ctx := context.Background()

	if err := ds.SetDelay(ctx, 1, "https://a.com", 50); err != nil {
		t.Fatalf("SetDelay: %v", err)
	}
	if err := ds.SetDelay(ctx, 1, "https://b.com", 120); err != nil {
		t.Fatalf("SetDelay b: %v", err)
	}

	delays, err := ds.GetDelays(ctx, 1)
	if err != nil {
		t.Fatalf("GetDelays: %v", err)
	}
	if delays["https://a.com"] != 50 || delays["https://b.com"] != 120 {
		t.Fatalf("unexpected delays: %#v", delays)
	}

	if err := ds.DeleteChannel(ctx, 1); err != nil {
		t.Fatalf("DeleteChannel: %v", err)
	}
	delays, _ = ds.GetDelays(ctx, 1)
	if len(delays) != 0 {
		t.Fatalf("delays should be empty after delete, got %#v", delays)
	}
}

func TestRedisEndpointConnectivityRoundTripAndSecretFreeJSON(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	delayStore := newRedisChannelDelay(client)
	observation := model.ChannelEndpointConnectivity{
		EndpointID:     "chat-main",
		URLFingerprint: model.EndpointURLFingerprint("https://api.example/v1?token=secret-value"),
		ObservedAt:     time.Now().UnixMilli(),
		ElapsedMS:      123,
		StatusCode:     401,
		ErrorCode:      "request_error",
	}
	if err := delayStore.SetEndpointConnectivity(context.Background(), 17, observation); err != nil {
		t.Fatal(err)
	}
	raw, err := client.HGet(context.Background(), withPrefix("delay:17"), "endpoint:chat-main").Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("secret-value")) || bytes.Contains(raw, []byte("api.example")) {
		t.Fatalf("stored diagnostics leaked URL data: %s", raw)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["url_fingerprint"]; !ok {
		t.Fatalf("stored diagnostics missing URL fingerprint: %s", raw)
	}
	if _, ok := wire["observation"]; !ok {
		t.Fatalf("stored diagnostics missing observation: %s", raw)
	}

	got, err := delayStore.GetEndpointConnectivity(context.Background(), 17)
	if err != nil {
		t.Fatal(err)
	}
	if got["chat-main"] != observation {
		t.Fatalf("round trip = %#v, want %#v", got["chat-main"], observation)
	}
}

func TestMemoryEndpointConnectivityRoundTripAndDelete(t *testing.T) {
	delayStore := &memoryChannelDelay{}
	observation := model.ChannelEndpointConnectivity{EndpointID: "endpoint-a", ObservedAt: 123, ElapsedMS: 45}
	if err := delayStore.SetEndpointConnectivity(context.Background(), 4, observation); err != nil {
		t.Fatal(err)
	}
	got, err := delayStore.GetEndpointConnectivity(context.Background(), 4)
	if err != nil || got["endpoint-a"] != observation {
		t.Fatalf("GetEndpointConnectivity = %#v, %v", got, err)
	}
	if err := delayStore.DeleteChannel(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	got, err = delayStore.GetEndpointConnectivity(context.Background(), 4)
	if err != nil || len(got) != 0 {
		t.Fatalf("after DeleteChannel = %#v, %v", got, err)
	}
}
