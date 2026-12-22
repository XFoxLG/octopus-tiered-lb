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
		t.Fatalf("buildRelayStreamSessionHash() collided for distinct seed values: %d", first)
	}
}
