package relaylog

import (
	"errors"
	"testing"

	"github.com/lingyuins/octopus/internal/model"
)

func TestRelayLogPersistenceStateAfterEnqueue(t *testing.T) {
	tests := []struct { name string; current string; expected bool; queued bool; err error; want string }{
		{name: "queued", expected: true, queued: true, want: model.RelayLogPersistencePending},
		{name: "disabled", expected: false, queued: true, want: model.RelayLogPersistenceUnavailable},
		{name: "queue full", expected: true, queued: false, want: model.RelayLogPersistenceUnavailable},
		{name: "enqueue error", expected: true, queued: true, err: errors.New("write failed"), want: model.RelayLogPersistenceUnavailable},
		{name: "ready stays ready", current: model.RelayLogPersistenceReady, expected: true, queued: true, want: model.RelayLogPersistenceReady},
		{name: "unavailable stays unavailable", current: model.RelayLogPersistenceUnavailable, expected: true, queued: true, want: model.RelayLogPersistenceUnavailable},
	}
	for _, tt := range tests { t.Run(tt.name, func(t *testing.T) { if got := relayLogPersistenceStateAfterEnqueue(tt.current, tt.expected, tt.queued, tt.err); got != tt.want { t.Fatalf("state=%q, want %q", got, tt.want) } }) }
}
