// Command oracle-cliproxyapi is a test-only conformance oracle.
//
// It exposes CLIProxyAPI's public SDK translation entry points
// (sdk/translator + sdk/translator/builtin) as a small stdin/stdout CLI so the
// Octopus conformance harness can compare request and response transformations
// across three independent implementations:
//
//	octopus (our engine)  vs  axonhub (primary oracle)  vs  cliproxyapi (secondary oracle)
//
// Upstream project: https://github.com/router-for-me/CLIProxyAPI (MIT).
// Pinned in go.mod; see ../../README.md for the licensing note.
//
// Protocol (one JSON object on stdin -> one JSON object on stdout):
//
//	{"from":"anthropic","to":"chat","model":"...","stream":false,"request":{...}}
//
//	{"ok":true,"body":{...}}                            translated request body
//	{"ok":false,"unsupported":true}                     no registered transformer
//	{"ok":false,"error":"..."}                          translation rejected/failed
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	// The builtin package is the official SDK registration entry point
	// ("exposes the built-in translator registrations for SDK users").
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	_ "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

type oracleInput struct {
	Side             string                `json:"side"`
	From             string                `json:"from"`
	To               string                `json:"to"`
	Model            string                `json:"model"`
	Stream           bool                  `json:"stream"`
	Request          json.RawMessage       `json:"request"`
	UpstreamResponse json.RawMessage       `json:"upstream_response"`
	UpstreamStream   []responseStreamFrame `json:"upstream_stream"`
}

type responseStreamFrame struct {
	Event string          `json:"event,omitempty"`
	Data  json.RawMessage `json:"data"`
}

type responseStreamEvent struct {
	Event string          `json:"event,omitempty"`
	Data  json.RawMessage `json:"data"`
}

type oracleOutput struct {
	OK          bool                  `json:"ok"`
	Unsupported bool                  `json:"unsupported,omitempty"`
	Error       string                `json:"error,omitempty"`
	Body        json.RawMessage       `json:"body,omitempty"`
	Events      []responseStreamEvent `json:"events,omitempty"`
}

// mapFormat 把本仓库对拍词表（我方 inbound/outbound 命名）映射到
// CLIProxyAPI SDK 的 Format。CLIProxyAPI 在请求方向上的语义与我方一致：
// from = 客户端（入站）协议，to = 上游（出站）协议。
func mapFormat(name string) (sdktranslator.Format, bool) {
	switch name {
	case "chat", "openai_chat":
		return sdktranslator.FormatOpenAI, true
	case "responses", "openai_responses":
		return sdktranslator.FormatOpenAIResponse, true
	case "anthropic":
		return sdktranslator.FormatClaude, true
	case "gemini":
		return sdktranslator.FormatGemini, true
	default:
		return "", false
	}
}

func run(in oracleInput) oracleOutput {
	if in.Side == "response" {
		return runResponse(in)
	}
	from, okFrom := mapFormat(in.From)
	to, okTo := mapFormat(in.To)
	if !okFrom || !okTo {
		return oracleOutput{OK: false, Unsupported: true}
	}
	if !sdktranslator.HasRequestTransformerByFormatName(from, to) {
		return oracleOutput{OK: false, Unsupported: true}
	}

	translated := sdktranslator.TranslateRequestByFormatName(from, to, in.Model, in.Request, in.Stream)
	if len(translated) == 0 {
		return oracleOutput{OK: false, Error: fmt.Sprintf("empty translation %s -> %s", in.From, in.To)}
	}
	if !json.Valid(translated) {
		return oracleOutput{OK: false, Error: fmt.Sprintf("translation %s -> %s returned invalid JSON", in.From, in.To)}
	}
	return oracleOutput{OK: true, Body: json.RawMessage(translated)}
}

func runResponse(in oracleInput) oracleOutput {
	upstreamFormat, okUpstream := mapFormat(in.To)
	clientFormat, okClient := mapFormat(in.From)
	if !okUpstream || !okClient {
		return oracleOutput{OK: false, Unsupported: true}
	}

	ctx := context.Background()
	if !in.Stream {
		if len(in.UpstreamResponse) == 0 || !json.Valid(in.UpstreamResponse) {
			return oracleOutput{OK: false, Error: "upstream_response is empty or invalid JSON"}
		}
		// CLIProxyAPI keys response registrations by client format then upstream format.
		if !sdktranslator.HasNonStreamResponseTransformer(clientFormat, upstreamFormat) {
			return oracleOutput{OK: false, Unsupported: true}
		}
		body := sdktranslator.TranslateNonStream(
			ctx, upstreamFormat, clientFormat, in.Model, in.Request, in.Request, in.UpstreamResponse, nil,
		)
		if len(body) == 0 || !json.Valid(body) {
			return oracleOutput{OK: false, Error: "non-stream response translator returned empty or invalid JSON"}
		}
		return oracleOutput{OK: true, Body: json.RawMessage(body)}
	}

	// Keep the same client-to-upstream ordering used by the response registry.
	if !sdktranslator.HasStreamResponseTransformer(clientFormat, upstreamFormat) {
		return oracleOutput{OK: false, Unsupported: true}
	}
	var state any
	var events []responseStreamEvent
	for i, frame := range in.UpstreamStream {
		data, err := decodeResponseStreamData(frame.Data)
		if err != nil {
			return oracleOutput{OK: false, Error: fmt.Sprintf("upstream_stream[%d].data: %v", i, err)}
		}
		// The pinned SDK dispatches on Anthropic JSON `type` and requires `data:` at byte zero.
		sseData := append([]byte("data: "), data...)
		chunks := sdktranslator.TranslateStream(
			ctx, upstreamFormat, clientFormat, in.Model, in.Request, in.Request, sseData, &state,
		)
		for _, chunk := range chunks {
			chunkEvents, err := parseResponseStreamChunk(chunk)
			if err != nil {
				return oracleOutput{OK: false, Error: fmt.Sprintf("stream translator returned invalid output at upstream_stream[%d]: %v", i, err)}
			}
			events = append(events, chunkEvents...)
		}
	}
	return oracleOutput{OK: true, Events: events}
}

func parseResponseStreamChunk(chunk []byte) ([]responseStreamEvent, error) {
	trimmed := bytes.TrimSpace(chunk)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty chunk")
	}
	if json.Valid(trimmed) {
		return []responseStreamEvent{{Data: append(json.RawMessage(nil), trimmed...)}}, nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return []responseStreamEvent{{Data: normalizeResponseStreamData(trimmed)}}, nil
	}

	text := strings.ReplaceAll(string(chunk), "\r\n", "\n")
	var events []responseStreamEvent
	var eventName string
	var dataLines []string
	flush := func() {
		if eventName == "" && dataLines == nil {
			return
		}
		data := strings.Join(dataLines, "\n")
		events = append(events, responseStreamEvent{
			Event: eventName,
			Data:  normalizeResponseStreamData([]byte(data)),
		})
		eventName = ""
		dataLines = nil
	}

	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasColon := strings.Cut(line, ":")
		if !hasColon {
			value = ""
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			eventName = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	flush()
	if len(events) == 0 {
		return nil, fmt.Errorf("chunk contained no JSON value or SSE data field")
	}
	return events, nil
}

func normalizeResponseStreamData(data []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(data)
	if json.Valid(trimmed) {
		return append(json.RawMessage(nil), trimmed...)
	}
	encoded, _ := json.Marshal(string(data))
	return encoded
}

func decodeResponseStreamData(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil, fmt.Errorf("missing or invalid JSON data")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []byte(text), nil
	}
	return append([]byte(nil), raw...), nil
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		emit(oracleOutput{OK: false, Error: fmt.Sprintf("read stdin: %v", err)})
		return
	}
	var in oracleInput
	if err := json.Unmarshal(raw, &in); err != nil {
		emit(oracleOutput{OK: false, Error: fmt.Sprintf("decode input: %v", err)})
		return
	}
	emit(runPanicSafe(in))
}

// runPanicSafe 把上游库的 panic 也折叠成 error 结果，保证对拍进程永远
// 输出一行合法 JSON，而不是让整个 harness 因为子进程崩溃而失去信息。
func runPanicSafe(in oracleInput) (out oracleOutput) {
	defer func() {
		if r := recover(); r != nil {
			out = oracleOutput{OK: false, Error: fmt.Sprintf("panic: %v", r)}
		}
	}()
	return run(in)
}

func emit(out oracleOutput) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "encode output: %v\n", err)
		os.Exit(1)
	}
}
