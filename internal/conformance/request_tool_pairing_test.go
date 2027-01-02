package conformance

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestAnthropicRequestToResponsesPreservesParallelToolPairs(t *testing.T) {
	root := repoRoot(t)
	samples := loadSamples(t, filepath.Join(root, "conformance", "samples"))

	var fixture sample
	for _, candidate := range samples {
		if candidate.ID == "request-anthropic-to-responses-tool-pairing" {
			fixture = candidate
			break
		}
	}
	if fixture.ID == "" {
		t.Fatal("Anthropic-to-Responses tool-pairing fixture is missing")
	}

	got := runOurs(context.Background(), fixture)
	if got.Kind != "ok" {
		t.Fatalf("runOurs() kind = %q, error = %q", got.Kind, got.Error)
	}

	var body struct {
		Input []struct {
			Type      string          json:"type"
			Role      string          json:"role"
			Content   json.RawMessage json:"content"
			CallID    string          json:"call_id"
			Name      string          json:"name"
			Arguments string          json:"arguments"
			Output    json.RawMessage json:"output"
		} json:"input"
	}
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatalf("decode Responses request body: %v", err)
	}
	if len(body.Input) != 5 {
		t.Fatalf("Responses input item count = %d, want 5: %s", len(body.Input), got.Body)
	}
	if body.Input[0].Role != "user" {
		t.Fatalf("first Responses input role = %q, want user", body.Input[0].Role)
	}
	var userContent []struct {
		Type string json:"type"
		Text string json:"text"
	}
	if err := json.Unmarshal(body.Input[0].Content, &userContent); err != nil {
		t.Fatalf("decode initial user content: %v", err)
	}
	if len(userContent) != 1 || userContent[0].Type != "input_text" || userContent[0].Text != "Check the service status and format the region." {
		t.Fatalf("initial user content = %#v", userContent)
	}

	expectedPairs := []struct {
		callID   string
		name     string
		argument map[string]string
		result   string
	}{
		{callID: "toolu_fixture_lookup_status", name: "lookup_status", argument: map[string]string{"service": "gateway"}, result: "ready"},
		{callID: "toolu_fixture_format_region", name: "format_region", argument: map[string]string{"region": "north", "style": "compact"}, result: "N"},
	}

	for index, expected := range expectedPairs {
		call := body.Input[index+1]
		if call.Type != "function_call" || call.CallID != expected.callID || call.Name != expected.name {
			t.Fatalf("function call %d = %#v, want call_id=%q name=%q", index, call, expected.callID, expected.name)
		}
		var arguments map[string]string
		if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil {
			t.Fatalf("decode function call %q arguments: %v", call.CallID, err)
		}
		if len(arguments) != len(expected.argument) {
			t.Fatalf("function call %q arguments = %#v, want %#v", call.CallID, arguments, expected.argument)
		}
		for key, value := range expected.argument {
			if arguments[key] != value {
				t.Fatalf("function call %q argument %q = %q, want %q", call.CallID, key, arguments[key], value)
			}
		}

		output := body.Input[index+3]
		if output.Type != "function_call_output" || output.CallID != expected.callID {
			t.Fatalf("function output %d = %#v, want call_id=%q", index, output, expected.callID)
		}
		var result string
		if err := json.Unmarshal(output.Output, &result); err != nil {
			t.Fatalf("decode function output %q: %v", output.CallID, err)
		}
		if result != expected.result {
			t.Fatalf("function output %q = %q, want %q", output.CallID, result, expected.result)
		}
	}
}
