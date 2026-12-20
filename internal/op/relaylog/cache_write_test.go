package relaylog

import (
	"context"
	"testing"

	"github.com/lingyuins/octopus/internal/model"
)

func TestCacheWriteDetailRetainsPersistedEvidenceAndLegacyFallback(t *testing.T) {
	for _, test := range []struct {
		content string
		stored  int
		want    int
	}{
		{`{"usage":{"cache_creation_input_tokens":240}}`, 0, 240},
		{`{"usage":{"cache_creation_input_tokens":240}}`, 320, 320},
		{`{"usage":{"input_tokens":120}}`, 0, 0},
		{`{}`, 0, 0},
		{`{"usage":{"cache_creation_input_tokens":-1}}`, 0, 0},
	} {
		restore := SetCacheForTest([]model.RelayLog{{ID: 888, CacheWriteTokens: test.stored, ResponseContent: test.content}})
		log, err := RelayLogGetByID(context.Background(), 888)
		restore()
		if err != nil || log == nil || log.CacheWriteTokens != test.want {
			t.Fatalf("cache-write detail = %v, err=%v, want %d", log, err, test.want)
		}
	}
}
