package relay

import "testing"

func TestBuildRelayStreamSessionHashPreservesLargeIntegerPrecision(t *testing.T) {
	first := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","seed":9007199254740992,"stream":true}`),
	)
	second := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","seed":9007199254740993,"stream":true}`),
	)

	if first == second {
		t.Fatalf("buildRelayStreamSessionHash() collided for distinct integer seed values: %d", first)
	}
}

func TestBuildRelayStreamSessionHashNormalizesNestedObjectFormatting(t *testing.T) {
	first := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","model":"gpt-4o","metadata":{"b":2,"a":1},"stream":true,"last_event_id":3}`),
	)
	second := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte("{ \"last_event_id\": 9, \"stream\": true, \"metadata\": { \"a\": 1, \"b\": 2 }, \"model\": \"gpt-4o\", \"conversation_id\": \"conv-2\" }"),
	)

	if first != second {
		t.Fatalf("buildRelayStreamSessionHash() mismatch for equivalent JSON objects: %d != %d", first, second)
	}
}

func TestBuildRelayStreamSessionHashPreservesDecimalPrecision(t *testing.T) {
	first := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","seed":0.1000000000000000001,"stream":true}`),
	)
	second := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","seed":0.1000000000000000002,"stream":true}`),
	)

	if first == second {
		t.Fatalf("buildRelayStreamSessionHash() collided for distinct decimal seed values: %d", first)
	}
}

func TestBuildRelayStreamSessionHashPreservesArrayOrder(t *testing.T) {
	first := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","input":[1,2],"stream":true}`),
	)
	second := buildRelayStreamSessionHash(
		"chat",
		0,
		1,
		[]byte(`{"conversation_id":"conv-1","input":[2,1],"stream":true}`),
	)

	if first == second {
		t.Fatalf("buildRelayStreamSessionHash() collided for requests with different array order: %d", first)
	}
}
