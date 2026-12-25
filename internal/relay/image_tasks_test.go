package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestImageTaskRecoveryQueriesExactReturnedTaskOnceWithoutResubmission(t *testing.T) {
	allowPrivateTestTarget(t)
	var posts, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			posts.Add(1)
			http.Error(w, "unexpected resubmission", http.StatusInternalServerError)
			return
		}
		polls.Add(1)
		if r.URL.Path != "/api/image-tasks" || r.URL.Query().Get("ids") != "task-123" {
			t.Errorf("task query = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("query Authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tasks":[{"id":"task-123","status":"completed","result":{"data":[{"url":"https://images.example/out.png"}],"requested_count":1,"delivered_count":1}}]}`)
	}))
	defer server.Close()

	endpoint := &dbmodel.ChannelEndpoint{
		ID:        "lupi-image",
		Protocol:  "image_generation",
		URL:       server.URL + "/proxy/v1",
		URLMode:   "base",
		Auth:      "bearer",
		Transport: dbmodel.EndpointTransportLupiImageTasks,
	}
	snapshots := []dbmodel.RelayTaskDiagnostics{}
	response, err := recoverImageTaskResponse(
		context.Background(),
		context.Background(),
		server.Client(),
		&dbmodel.Channel{},
		dbmodel.Group{},
		endpoint,
		"fixture-key",
		time.Time{},
		&http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(`{"task_id":"task-123"}`))},
		func(snapshot dbmodel.RelayTaskDiagnostics) { snapshots = append(snapshots, snapshot) },
	)
	if err != nil {
		t.Fatalf("recoverImageTaskResponse() error = %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !isOpenAIImageResult(body) {
		t.Fatalf("recovered body is not OpenAI-compatible: %s", body)
	}
	if posts.Load() != 0 || polls.Load() != 1 {
		t.Fatalf("POST count=%d GET count=%d", posts.Load(), polls.Load())
	}
	if len(snapshots) < 2 || snapshots[len(snapshots)-1].TaskID != "task-123" || !snapshots[len(snapshots)-1].Done {
		t.Fatalf("task observations = %+v", snapshots)
	}
}

func TestPipiTaskRecoveryRequiresExactStructuredTaskIDAndSameKey(t *testing.T) {
	allowPrivateTestTarget(t)
	var pollPath atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pollPath.Store(r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer pipi-key" {
			t.Errorf("query Authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task.42","status":"succeeded","result":{"data":[{"b64_json":"aGVsbG8="}]}}`)
	}))
	defer server.Close()

	endpoint := &dbmodel.ChannelEndpoint{
		ID:        "pipi-image",
		Protocol:  "image_generation",
		URL:       server.URL,
		URLMode:   "base",
		Auth:      "bearer",
		Transport: dbmodel.EndpointTransportPipiImageTasks,
	}
	response, err := recoverImageTaskResponse(
		context.Background(),
		context.Background(),
		server.Client(),
		&dbmodel.Channel{},
		dbmodel.Group{},
		endpoint,
		"pipi-key",
		time.Time{},
		&http.Response{StatusCode: http.StatusGatewayTimeout, Body: io.NopCloser(strings.NewReader(`{"detail":{"task_id":"task.42"}}`))},
		nil,
	)
	if err != nil {
		t.Fatalf("recover Pipi task: %v", err)
	}
	defer response.Body.Close()
	if got, _ := pollPath.Load().(string); got != "/api/v1/tasks/task.42" {
		t.Fatalf("poll path = %q", got)
	}
}

func TestImageTaskSubmissionWithoutTrustedIDStopsWithoutQuery(t *testing.T) {
	allowPrivateTestTarget(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	endpoint := &dbmodel.ChannelEndpoint{
		Protocol:  "image_generation",
		URL:       server.URL,
		URLMode:   "base",
		Auth:      "bearer",
		Transport: dbmodel.EndpointTransportLupiImageTasks,
	}
	response, err := recoverImageTaskResponse(
		context.Background(),
		context.Background(),
		server.Client(),
		&dbmodel.Channel{},
		dbmodel.Group{},
		endpoint,
		"fixture-key",
		time.Time{},
		&http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(`{"status":"queued"}`))},
		nil,
	)
	var noRetry *mediaTaskNoRetryError
	if !errors.As(err, &noRetry) || noRetry.Code != "image_task_submission_unknown" {
		t.Fatalf("error = %v, want non-retry submission uncertainty", err)
	}
	if response != nil || requests.Load() != 0 {
		t.Fatalf("response=%v query count=%d", response, requests.Load())
	}
}

func allowPrivateTestTarget(t *testing.T) {
	t.Helper()
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })
}

func TestImageTaskIDExtractionRejectsUnexpectedNestingAndUnsafeCharacters(t *testing.T) {
	for _, tc := range []struct {
		transport string
		body      string
		want      string
		wantErr   bool
	}{
		{dbmodel.EndpointTransportLupiImageTasks, `{"data":{"task_id":"lupi-1"}}`, "lupi-1", false},
		{dbmodel.EndpointTransportPipiImageTasks, `{"detail":{"task_id":"pipi-1"}}`, "pipi-1", false},
		{dbmodel.EndpointTransportLupiImageTasks, `{"task":{"id":"unknown"}}`, "", true},
		{dbmodel.EndpointTransportPipiImageTasks, `{"detail":{"task_id":"https://evil.example"}}`, "", true},
	} {
		got, err := imageTaskIDFromSubmission(tc.transport, []byte(tc.body))
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%s %s: got %q, err %v", tc.transport, tc.body, got, err)
		}
	}
}

func TestSub2APIImageTaskIDMatchesReturnedFieldsAndEscapesPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "matching fields", body: `{"id":"task-%2F Ω","task_id":"task-%2F Ω"}`, want: "task-%2F Ω"},
		{name: "task id only", body: `{"task_id":"task-1"}`, want: "task-1"},
		{name: "leading whitespace", body: `{"task_id":" task-1"}`, wantErr: true},
		{name: "trailing whitespace", body: `{"id":"task-1 "}`, wantErr: true},
		{name: "missing id", body: `{"status":"processing"}`, wantErr: true},
		{name: "number", body: `{"id":123,"task_id":123}`, wantErr: true},
		{name: "mismatch", body: `{"id":"task-1","task_id":"task-2"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := imageTaskIDFromSubmission(dbmodel.EndpointTransportSub2APIImageTasks, []byte(tc.body))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("ID=%q err=%v, want ID=%q err=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}

	endpoint := &dbmodel.ChannelEndpoint{
		Protocol: "image_generation", URL: "https://images.example/proxy%2Ftenant/v1",
		URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks,
	}
	got, err := imageTaskPollURL(endpoint, "task-%2F Ω")
	want := "https://images.example/proxy%2Ftenant/v1/images/tasks/task-%252F%20%CE%A9"
	if err != nil || got != want {
		t.Fatalf("poll URL=%q err=%v, want=%q", got, err, want)
	}
}

func TestSub2APITaskRequiresMatchingIDValidStatusAndImageResult(t *testing.T) {
	const taskID = "task-123"
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "processing", body: `{"id":"task-123","task_id":"task-123","status":"processing"}`},
		{name: "completed URL", body: `{"id":"task-123","task_id":"task-123","status":"completed","result":{"data":[{"url":"https://img.example/result.png"}]} }`},
		{name: "completed base64", body: `{"id":"task-123","task_id":"task-123","status":"completed","result":{"data":[{"b64_json":"aGVsbG8="}]}}`},
		{name: "failed", body: `{"id":"task-123","task_id":"task-123","status":"failed","http_status":422,"error":{"type":"invalid_request_error","message":"Rejected"}}`},
		{name: "failed string error", body: `{"id":"task-123","task_id":"task-123","status":"failed","http_status":422,"error":"Rejected"}`},
		{name: "wrong id", body: `{"id":"task-other","task_id":"task-other","status":"processing"}`, wantErr: true},
		{name: "id only", body: `{"id":"task-123","status":"processing"}`},
		{name: "invalid status", body: `{"id":"task-123","task_id":"task-123","status":"queued"}`, wantErr: true},
		{name: "invalid result", body: `{"id":"task-123","task_id":"task-123","status":"completed","result":{"data":[{"url":"javascript:alert(1)"}]}}`, wantErr: true},
		{name: "failed error missing", body: `{"id":"task-123","task_id":"task-123","status":"failed","http_status":500}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := parseImageTaskPollResult(dbmodel.EndpointTransportSub2APIImageTasks, taskID, []byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Fatalf("result=%+v err=%v wantErr=%t", result, err, tc.wantErr)
			}
		})
	}

}

func TestSub2APIInitialPollHonorsRetryAfterAndTimeoutIsBounded(t *testing.T) {
	allowPrivateTestTarget(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task-123","task_id":"task-123","status":"processing"}`)
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{
		Protocol: "image_generation", URL: server.URL + "/v1", URLMode: "base",
		Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks,
	}
	headers := http.Header{"Retry-After": []string{"2"}}
	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	operationCtx, cancelOperation := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelOperation()
	snapshots := make([]dbmodel.RelayTaskDiagnostics, 0, 2)
	_, err := recoverImageTaskResponse(
		operationCtx, clientCtx, server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint,
		"fixture-key", time.Now(), &http.Response{
			StatusCode: http.StatusAccepted, Header: headers,
			Body: io.NopCloser(strings.NewReader(`{"id":"task-123","task_id":"task-123","status":"processing"}`)),
		}, func(snapshot dbmodel.RelayTaskDiagnostics) { snapshots = append(snapshots, snapshot) },
	)
	var taskErr *mediaTaskNoRetryError
	if !errors.As(err, &taskErr) || taskErr.Code != "image_task_recovery_timeout" {
		t.Fatalf("error=%v, want bounded timeout", err)
	}
	if polls.Load() != 0 {
		t.Fatalf("first poll ignored Retry-After: polls=%d", polls.Load())
	}
	if len(snapshots) < 2 || snapshots[0].CancelState != "unsupported" || snapshots[0].RetryAfterMS != 2000 {
		t.Fatalf("task snapshots=%+v", snapshots)
	}
}

func TestSub2APIPollRetriesTruncatedTemporaryResponse(t *testing.T) {
	allowPrivateTestTarget(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) == 1 {
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"temporary":"truncated"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task-1","status":"completed","http_status":200,"result":{"data":[{"b64_json":"aGVsbG8="}]}}`)
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	result, err := fetchImageTask(context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", "task-1")
	if err != nil || polls.Load() != 2 || result.QueryRetryCount != 1 || result.Status != "completed" {
		t.Fatalf("result=%+v error=%v GET=%d", result, err, polls.Load())
	}
}

func TestSub2APIFailedTaskPreservesResponseAndKeepsDiagnosticsSafe(t *testing.T) {
	allowPrivateTestTarget(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task-123","task_id":"task-123","status":"failed","http_status":422,"error":{"type":"invalid_request_error","message":"private prompt details"}}`)
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{
		Protocol: "image_edit", URL: server.URL + "/proxy/v1", URLMode: "base",
		Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks,
	}
	var snapshots []dbmodel.RelayTaskDiagnostics
	_, err := recoverImageTaskResponse(
		context.Background(), context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{},
		endpoint, "fixture-key", time.Now(), &http.Response{
			StatusCode: http.StatusAccepted, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"id":"task-123","task_id":"task-123","status":"processing"}`)),
		}, func(snapshot dbmodel.RelayTaskDiagnostics) { snapshots = append(snapshots, snapshot) },
	)
	var taskErr *mediaTaskNoRetryError
	if !errors.As(err, &taskErr) || taskErr.StatusCode != 422 {
		t.Fatalf("error=%v, want HTTP 422", err)
	}
	if strings.Contains(taskErr.Error(), "private prompt details") {
		t.Fatalf("diagnostic error exposed upstream prompt details: %v", taskErr)
	}
	encoded, _ := json.Marshal(snapshots)
	if strings.Contains(string(encoded), "private prompt details") || strings.Contains(string(encoded), "fixture-key") {
		t.Fatal("task diagnostics contain response content or credentials")
	}
	if len(snapshots) == 0 || snapshots[len(snapshots)-1].Status != "failed" || snapshots[len(snapshots)-1].HTTPStatus != 422 {
		t.Fatalf("failed task diagnostics=%s", encoded)
	}
	var errorEnvelope struct {
		Status     string `json:"status"`
		HTTPStatus int    `json:"http_status"`
		Error      struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(taskErr.ResponseBody, &errorEnvelope); err != nil ||
		errorEnvelope.Status != "failed" || errorEnvelope.HTTPStatus != 422 ||
		errorEnvelope.Error.Type != "invalid_request_error" || errorEnvelope.Error.Message != "private prompt details" {
		t.Fatalf("failed task envelope=%s err=%v", taskErr.ResponseBody, err)
	}
}

func TestPipiTaskIDAcceptsDocumentedNumericIDsAndStringDetails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "numeric detail id", body: `{"detail":{"task_id":12345}}`, want: "12345"},
		{name: "numeric root id with textual detail", body: `{"task_id":987,"detail":"upstream timed out"}`, want: "987"},
		{name: "decimal id rejected", body: `{"detail":{"task_id":12.5}}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := imageTaskIDFromSubmission(dbmodel.EndpointTransportPipiImageTasks, []byte(tc.body))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("ID=%q err=%v, want ID=%q err=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestLupiTaskParserUsesTerminalItemsAndResultArray(t *testing.T) {
	const taskID = "task-abc"
	body := []byte(`{"data":{"items":[{"task_id":"` + taskID + `","status":"success","terminal":true,"results":[{"url":"https://images.example/result.png"},{"b64_json":"aGVsbG8="}]}]}}`)
	result, err := parseImageTaskPollResult(dbmodel.EndpointTransportLupiImageTasks, taskID, body)
	if err != nil {
		t.Fatalf("parse community task response: %v", err)
	}
	if result.Status != "success" || !isOpenAIImageResult(result.Result) {
		t.Fatalf("result = %+v", result)
	}
	normalized, err := normalizeOpenAIImageResult(result.Result)
	if err != nil || !isOpenAIImageResult(normalized) {
		t.Fatalf("normalized result = %s, err=%v", normalized, err)
	}

	nonTerminal, err := parseImageTaskPollResult(dbmodel.EndpointTransportLupiImageTasks, taskID,
		[]byte(`{"items":[{"id":"`+taskID+`","status":"success","terminal":false,"results":[{"url":"https://images.example/early.png"}]}]}`))
	if err != nil || nonTerminal.Status != "processing" || len(nonTerminal.Result) != 0 {
		t.Fatalf("non-terminal success was accepted: result=%+v err=%v", nonTerminal, err)
	}
}
