package relaylog

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
)

func TestRecentEndpointRequestObservationsUsesAttemptNetworkEvidence(t *testing.T) {
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "endpoint-observations.db"), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	restore := SetCacheForTest([]model.RelayLog{
		{
			ID:   501,
			Time: 10,
			Attempts: []model.ChannelAttempt{{
				ChannelID:  7,
				AttemptNum: 1,
				Status:     model.AttemptFailed,
				HTTPStatus: 503,
			}},
			Diagnostics: &model.RelayDiagnostics{Attempts: []model.RelayAttemptDiagnostics{{
				Attempt:    1,
				ChannelID:  7,
				EndpointID: "chat-main",
				Protocol:   "chat",
				Model:      "gemini-4-neon",
				StartedAt:  1000,
				EndedAt:    4000,
				UpstreamError: &model.RelayUpstreamError{
					StatusCode: 503,
					Code:       "temporarily_unavailable",
				},
				Network: &model.RelayNetworkDiagnostics{
					TimingSource:           "direct",
					PreparationAt:          1100,
					DispatchAt:             1300,
					HeaderFirstByteAt:      2100,
					ResponseHeadersAt:      2200,
					FirstBodyByteAt:        2300,
					FirstEffectiveOutputAt: 2400,
				},
			}}},
		},
		{
			ID:   502,
			Time: 9,
			Attempts: []model.ChannelAttempt{{
				ChannelID:  8,
				AttemptNum: 1,
				Status:     model.AttemptSuccess,
			}},
			Diagnostics: &model.RelayDiagnostics{Attempts: []model.RelayAttemptDiagnostics{{
				Attempt:    1,
				ChannelID:  8,
				EndpointID: "other-channel",
				Network:    &model.RelayNetworkDiagnostics{PreparationAt: 1000},
			}}},
		},
	})
	defer restore()

	got, err := RecentEndpointRequestObservations(context.Background(), 7, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("observations = %#v, want one matching real attempt", got)
	}
	observation := got[0]
	if observation.EndpointID != "chat-main" || observation.HTTPStatus != 503 ||
		observation.Status != string(model.AttemptFailed) || observation.ErrorCode != "temporarily_unavailable" {
		t.Fatalf("observation summary = %#v", observation)
	}
	if observation.Network == nil || observation.Network.FirstBodyByteAt != 2300 ||
		observation.Network.FirstEffectiveOutputAt != 2400 {
		t.Fatalf("network milestones were not preserved: %#v", observation.Network)
	}
}

func TestRecentEndpointRequestObservationsRejectsInvalidBounds(t *testing.T) {
	for _, tc := range []struct {
		channelID int
		limit     int
	}{
		{channelID: 0, limit: 1},
		{channelID: 1, limit: 0},
	} {
		if _, err := RecentEndpointRequestObservations(context.Background(), tc.channelID, tc.limit); err == nil {
			t.Fatalf("expected invalid request to fail: %+v", tc)
		}
	}
}
