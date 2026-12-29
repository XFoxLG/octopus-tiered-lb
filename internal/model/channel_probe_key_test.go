package model

import "testing"

func TestGetChannelKeySkipsEmptyCredentials(t *testing.T) {
	channel := Channel{
		Keys: []ChannelKey{
			{ID: 1, Enabled: true, ChannelKey: ""},
			{ID: 2, Enabled: true, ChannelKey: " \t "},
			{ID: 3, Enabled: true, ChannelKey: "fixture-key"},
		},
	}
	if key := channel.GetChannelKey(); key.ID != 3 {
		t.Fatalf("selected key ID = %d, want non-empty key 3", key.ID)
	}
}
