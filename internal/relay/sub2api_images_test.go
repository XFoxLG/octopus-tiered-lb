package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/client"
	"github.com/lingyuins/octopus/internal/db"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/stats"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestSub2APIForwardImagesGenerationAndEdit(t *testing.T) {
	allowPrivateTestTarget(t)
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"generation", "edit_json", "edit_multipart"} {
		t.Run(mode, func(t *testing.T) {
			var posts, polls atomic.Int32
			operation := "generations"
			protocol := "image_generation"
			endpointType := MediaEndpointImageGeneration
			if strings.HasPrefix(mode, "edit") {
				operation, protocol, endpointType = "edits", "image_edit", MediaEndpointImageEdit
			}
			result := `{"created":123,"data":[{"b64_json":"aGVsbG8=","revised_prompt":"fixture"}],"usage":{"total_tokens":7},"requested_count":1}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer selected-key" || r.Header.Get("Accept") != "application/json" {
					t.Error("selected credentials or response format changed")
				}
				if r.URL.Query().Get("tenant") != "fixture" {
					t.Error("endpoint query was lost")
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodPost:
					posts.Add(1)
					if r.URL.EscapedPath() != "/proxy%2Ftenant/v1/images/"+operation+"/async" {
						t.Errorf("submission path=%s", r.URL.EscapedPath())
					}
					if mode == "edit_multipart" {
						if err := r.ParseMultipartForm(1 << 20); err != nil {
							t.Error(err)
							return
						}
						defer r.MultipartForm.RemoveAll()
						image, _, err := r.FormFile("image")
						if err != nil {
							t.Error(err)
							return
						}
						defer image.Close()
						data, _ := io.ReadAll(image)
						if r.FormValue("model") != "resolved-image" || string(data) != "safe fixture" || r.FormValue("prompt") != "fixture prompt" {
							t.Error("multipart model or input changed")
						}
					} else {
						var body map[string]json.RawMessage
						if json.NewDecoder(r.Body).Decode(&body) != nil || string(body["model"]) != `"resolved-image"` || string(body["prompt"]) != `"fixture prompt"` {
							t.Error("JSON model or input changed")
						}
					}
					w.Header().Set("Location", "https://untrusted.example/tasks/another")
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"id":"task/%2F Ω","task_id":"task/%2F Ω","status":"processing","poll_url":"https://untrusted.example/tasks/another"}`)
				case http.MethodGet:
					polls.Add(1)
					if r.URL.EscapedPath() != "/proxy%2Ftenant/v1/images/tasks/task%2F%252F%20%CE%A9" {
						t.Errorf("poll path=%s", r.URL.EscapedPath())
					}
					_, _ = io.WriteString(w, `{"id":"task/%2F Ω","task_id":"task/%2F Ω","status":"completed","http_status":200,"result":`+result+`}`)
				default:
					t.Errorf("unexpected method=%s", r.Method)
				}
			}))
			defer server.Close()
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := []byte(`{"model":"client-image","prompt":"fixture prompt","image":"data:image/png;base64,aGVsbG8="}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/"+operation, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			if mode == "edit_multipart" {
				var form bytes.Buffer
				writer := multipart.NewWriter(&form)
				_ = writer.WriteField("model", "client-image")
				_ = writer.WriteField("prompt", "fixture prompt")
				file, err := writer.CreateFormFile("image", "fixture.png")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(file, "safe fixture")
				_ = writer.Close()
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(form.Bytes()))
				c.Request.Header.Set("Content-Type", writer.FormDataContentType())
				if err := c.Request.ParseMultipartForm(1 << 20); err != nil {
					t.Fatal(err)
				}
				defer c.Request.MultipartForm.RemoveAll()
				body = nil
			}
			endpoint := &dbmodel.ChannelEndpoint{ID: "images", Protocol: protocol, URL: server.URL + "/proxy%2Ftenant/v1?tenant=fixture", URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
			channel := &dbmodel.Channel{CustomHeader: []dbmodel.CustomHeader{{HeaderKey: "Authorization", HeaderValue: "Bearer inherited-key"}}}
			status, err := forwardMediaRequest(c, getMediaEndpointConfig(endpointType), dbmodel.Group{}, channel, "selected-key", body, "client-image", "resolved-image", false, context.Background(), nil, 1, endpoint)
			if err != nil || status != http.StatusOK || posts.Load() != 1 || polls.Load() != 1 {
				t.Fatalf("status=%d error=%v POST=%d GET=%d", status, err, posts.Load(), polls.Load())
			}
			var actual, expected any
			if json.Unmarshal(recorder.Body.Bytes(), &actual) != nil || json.Unmarshal([]byte(result), &expected) != nil {
				t.Fatal("invalid result JSON")
			}
			actualJSON, _ := json.Marshal(actual)
			expectedJSON, _ := json.Marshal(expected)
			if string(actualJSON) != string(expectedJSON) {
				t.Fatalf("result fields lost: %s", recorder.Body.String())
			}
		})
	}
}

func TestSub2APISubmissionUncertaintyNeverPostsAgain(t *testing.T) {
	allowPrivateTestTarget(t)
	for _, mode := range []string{"lost", "truncated", "invalid", "wrong_status", "redirect", "rejected", "server_error"} {
		t.Run(mode, func(t *testing.T) {
			var posts, polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					polls.Add(1)
					return
				}
				posts.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				switch mode {
				case "lost":
					connection, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = connection.Close()
				case "invalid":
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"status":"processing"}`)
				case "wrong_status":
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"id":"task-1","status":"completed"}`)
				case "redirect":
					w.Header().Set("Location", "/v1/images/generations/async")
					w.WriteHeader(http.StatusTemporaryRedirect)
				case "rejected":
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = io.WriteString(w, `{"error":{"message":"fixture rejection","code":"invalid_image"}}`)
				case "server_error":
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, `{"error":{"message":"fixture failure","code":"internal_error"}}`)
				case "truncated":
					w.Header().Set("Content-Length", "500")
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"id":"task-1"`)
				}
			}))
			defer server.Close()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
			_, err := forwardMediaRequestJSON(c, getMediaEndpointConfig(MediaEndpointImageGeneration), dbmodel.Group{}, &dbmodel.Channel{}, "fixture-key", []byte(`{"model":"fixture","prompt":"fixture"}`), "fixture", "fixture", false, context.Background(), nil, 0, endpoint)
			var taskErr *mediaTaskNoRetryError
			if !errors.As(err, &taskErr) || posts.Load() != 1 || polls.Load() != 0 {
				t.Fatalf("error=%v POST=%d GET=%d", err, posts.Load(), polls.Load())
			}
			if mode == "rejected" && (taskErr.StatusCode != 422 || !strings.Contains(string(taskErr.ResponseBody), "invalid_image")) {
				t.Fatalf("rejection fields lost: %+v", taskErr)
			}
			if mode == "server_error" && (!strings.Contains(taskErr.Code, "submission_unknown") || taskErr.StatusCode != http.StatusBadGateway) {
				t.Fatalf("ambiguous server error was not retained as unknown: %+v", taskErr)
			}
		})
	}
}

func TestSub2APIStringErrorEnvelopeIsPreserved(t *testing.T) {
	endpoint := &dbmodel.ChannelEndpoint{
		Protocol: "image_generation", Transport: dbmodel.EndpointTransportSub2APIImageTasks,
	}
	_, err := recoverImageTaskResponse(
		context.Background(), context.Background(), nil, nil, dbmodel.Group{}, endpoint,
		"fixture-key", time.Now(), &http.Response{
			StatusCode: http.StatusUnprocessableEntity,
			Body:       io.NopCloser(strings.NewReader(`{"error":"fixture rejection"}`)),
		}, nil,
	)
	var taskErr *mediaTaskNoRetryError
	if !errors.As(err, &taskErr) || taskErr.StatusCode != http.StatusUnprocessableEntity ||
		string(taskErr.ResponseBody) != `{"error":"fixture rejection"}` {
		t.Fatalf("string error envelope was not preserved: error=%+v", taskErr)
	}
}

func TestSub2APITaskDeadlineIncludesPreparationAndClientDeadline(t *testing.T) {
	for _, mode := range []string{"maximum", "operation", "client"} {
		t.Run(mode, func(t *testing.T) {
			start := time.Now().Add(-31 * time.Minute)
			operation, client := context.Background(), context.Background()
			if mode == "operation" {
				start = time.Now()
				var cancel context.CancelFunc
				operation, cancel = context.WithDeadline(operation, start.Add(-time.Second))
				defer cancel()
			}
			if mode == "client" {
				start = time.Now()
				var cancel context.CancelFunc
				client, cancel = context.WithDeadline(client, start.Add(-time.Second))
				defer cancel()
			}
			ctx, cancel := sub2APIImageTaskContext(operation, client, start)
			defer cancel()
			if ctx.Err() == nil {
				t.Fatal("expired deadline was extended")
			}
			deadline, ok := ctx.Deadline()
			if !ok || deadline.After(start.Add(sub2APIImageTaskMaxWait)) {
				t.Fatal("30-minute task maximum was extended")
			}
		})
	}
}

func TestSub2APIPollRetriesAreBoundedAndHonorRetryAfter(t *testing.T) {
	allowPrivateTestTarget(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "private upstream content")
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result, err := fetchImageTask(ctx, server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", "task-1")
	if !errors.Is(err, context.DeadlineExceeded) || polls.Load() != 1 || result.QueryRetryCount != 0 {
		t.Fatalf("error=%v GET=%d retries=%d", err, polls.Load(), result.QueryRetryCount)
	}
	if strings.Contains(err.Error(), "private upstream content") {
		t.Fatal("poll error exposed response content")
	}
}

func TestSub2APIPollStopsAfterThreeTransientFailures(t *testing.T) {
	allowPrivateTestTarget(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	result, err := fetchImageTask(context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", "task-1")
	if err == nil || polls.Load() != 3 || result.QueryRetryCount != 2 {
		t.Fatalf("error=%v GET=%d retries=%d", err, polls.Load(), result.QueryRetryCount)
	}
}

func TestSub2APICancelStopsWaitingWithoutUpstreamCancelRequest(t *testing.T) {
	allowPrivateTestTarget(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	clientCtx, cancel := context.WithCancel(context.Background())
	cancel()
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	var latest dbmodel.RelayTaskDiagnostics
	_, err := recoverImageTaskResponse(context.Background(), clientCtx, server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", time.Now(), &http.Response{
		StatusCode: http.StatusAccepted, Header: http.Header{"Retry-After": []string{"3"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"task-1","status":"processing"}`)),
	}, func(snapshot dbmodel.RelayTaskDiagnostics) { latest = snapshot })
	if !errors.Is(err, errClientDisconnected) || requests.Load() != 0 || latest.CancelState != "unsupported" || latest.CancelledAt == 0 {
		t.Fatalf("error=%v requests=%d snapshot=%+v", err, requests.Load(), latest)
	}
}

func TestSub2APICancelDuringSubmissionBodyReadPreservesUnknownTask(t *testing.T) {
	for _, status := range []int{http.StatusAccepted, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			clientCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			bodyDone := make(chan struct{})
			go func() {
				defer close(bodyDone)
				_, _ = io.WriteString(writer, `{"id":`)
				cancel()
				_ = writer.CloseWithError(context.Canceled)
			}()
			endpoint := &dbmodel.ChannelEndpoint{
				Protocol: "image_generation", Transport: dbmodel.EndpointTransportSub2APIImageTasks,
			}
			var latest dbmodel.RelayTaskDiagnostics
			response, err := recoverImageTaskResponse(
				context.Background(), clientCtx, nil, nil, dbmodel.Group{}, endpoint,
				"fixture-key", time.Now(), &http.Response{
					StatusCode: status, Header: make(http.Header), Body: reader,
				}, func(snapshot dbmodel.RelayTaskDiagnostics) { latest = snapshot },
			)
			<-bodyDone
			if response != nil || !errors.Is(err, errClientDisconnected) || responseStatusForTaskError(err) != 0 {
				t.Fatalf("response=%v error=%v", response, err)
			}
			if latest.SubmissionState != "unknown" || latest.Status != "submission_unknown" ||
				latest.HTTPStatus != status || latest.CancelledAt == 0 || latest.CancelState != "unsupported" ||
				latest.Done || latest.TerminalReported || latest.PollCount != 0 || latest.TaskID != "" {
				t.Fatalf("canceled submission diagnostics=%+v", latest)
			}
		})
	}
}

func TestSub2APICompletedInvalidResultPreservesTerminalDiagnostics(t *testing.T) {
	allowPrivateTestTarget(t)
	for _, result := range []string{
		`{"data":[]}`,
		`{"data":[{"url":"javascript:alert(1)"}]}`,
		`{"data":[{"b64_json":"invalid-base64"}]}`,
	} {
		t.Run(result, func(t *testing.T) {
			var polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/images/tasks/task-1" {
					t.Errorf("unexpected task request: %s %s", r.Method, r.URL.Path)
				}
				polls.Add(1)
				_, _ = io.WriteString(w, `{"id":"task-1","status":"completed","http_status":200,"result":`+result+`}`)
			}))
			defer server.Close()
			endpoint := &dbmodel.ChannelEndpoint{
				Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer",
				Transport: dbmodel.EndpointTransportSub2APIImageTasks,
			}
			var latest dbmodel.RelayTaskDiagnostics
			response, err := recoverImageTaskResponse(
				context.Background(), context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{},
				endpoint, "fixture-key", time.Now(), &http.Response{
					StatusCode: http.StatusAccepted, Header: http.Header{"Retry-After": []string{"0"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"task-1","status":"processing"}`)),
				}, func(snapshot dbmodel.RelayTaskDiagnostics) { latest = snapshot },
			)
			var taskErr *mediaTaskNoRetryError
			if response != nil || !errors.As(err, &taskErr) || taskErr.Code != "image_task_invalid_result" ||
				taskErr.StatusCode != http.StatusBadGateway || polls.Load() != 1 {
				t.Fatalf("response=%v error=%v GET=%d", response, err, polls.Load())
			}
			if latest.Status != "invalid_result" || !latest.Done || !latest.TerminalReported ||
				latest.TaskID != "task-1" || latest.HTTPStatus != http.StatusOK || latest.PollCount != 1 ||
				latest.QueryRetryCount != 0 || latest.CancelState != "unsupported" {
				t.Fatalf("invalid result diagnostics=%+v", latest)
			}
		})
	}
}

func TestSub2APIRecoveryThirtyMinuteMaximumStartsBeforeSubmission(t *testing.T) {
	allowPrivateTestTarget(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	start := time.Now().Add(-31 * time.Minute)
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	var latest dbmodel.RelayTaskDiagnostics
	_, err := recoverImageTaskResponse(context.Background(), context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", start, &http.Response{
		StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"task-1","status":"processing"}`)),
	}, func(snapshot dbmodel.RelayTaskDiagnostics) { latest = snapshot })
	var taskErr *mediaTaskNoRetryError
	if !errors.As(err, &taskErr) || taskErr.StatusCode != http.StatusGatewayTimeout || requests.Load() != 0 || latest.DeadlineAt != start.Add(sub2APIImageTaskMaxWait).UnixMilli() {
		t.Fatalf("error=%v requests=%d snapshot=%+v", err, requests.Load(), latest)
	}
}

func TestSub2APIProcessingTaskReachesCompletedOnSameEndpointAndKey(t *testing.T) {
	allowPrivateTestTarget(t)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/proxy/v1/images/tasks/task-1" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("task polling changed the request identity")
		}
		w.Header().Set("Content-Type", "application/json")
		if polls.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"task_id":"task-1","status":"processing"}`)
			return
		}
		_, _ = io.WriteString(w, `{"task_id":"task-1","status":"completed","http_status":200,"result":{"created":123,"data":[{"b64_json":"aGVsbG8="}]}}`)
	}))
	defer server.Close()
	endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL + "/proxy/v1", URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
	var latest dbmodel.RelayTaskDiagnostics
	response, err := recoverImageTaskResponse(context.Background(), context.Background(), server.Client(), &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", time.Now(), &http.Response{
		StatusCode: http.StatusAccepted, Header: http.Header{"Retry-After": []string{"0"}}, Body: io.NopCloser(strings.NewReader(`{"task_id":"task-1","status":"processing"}`)),
	}, func(snapshot dbmodel.RelayTaskDiagnostics) { latest = snapshot })
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if polls.Load() != 2 || !latest.Done || latest.Status != "completed" || latest.CancelState != "unsupported" {
		t.Fatalf("GET=%d snapshot=%+v", polls.Load(), latest)
	}
}

func TestSub2APIQueryRejectsUnexpectedHTTPStatusAndInvalidBody(t *testing.T) {
	allowPrivateTestTarget(t)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"accepted poll", http.StatusAccepted, `{"id":"task-1","status":"processing"}`},
		{"redirect", http.StatusTemporaryRedirect, `{"id":"task-1","status":"processing"}`},
		{"not found", http.StatusNotFound, `{"error":{"message":"unknown task"}}`},
		{"wrong id", http.StatusOK, `{"id":"task-2","status":"processing"}`},
		{"mismatched aliases", http.StatusOK, `{"id":"task-1","task_id":"task-2","status":"processing"}`},
		{"missing status", http.StatusOK, `{"id":"task-1","result":{"data":[{"b64_json":"aGVsbG8="}]}}`},
		{"sync result", http.StatusOK, `{"data":[{"b64_json":"aGVsbG8="}]}`},
		{"invalid JSON", http.StatusOK, `{"id":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Location", "/other-task")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			endpoint := &dbmodel.ChannelEndpoint{Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}
			client := *server.Client()
			client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
			_, err := fetchImageTask(context.Background(), &client, &dbmodel.Channel{}, dbmodel.Group{}, endpoint, "fixture-key", "task-1")
			if err == nil || requests.Load() != 1 {
				t.Fatalf("error=%v requests=%d", err, requests.Load())
			}
		})
	}
}

func TestSub2APIMediaHandlerNeverRetriesUncertainOrFailedTask(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	if err := db.InitDB("sqlite", t.TempDir()+"/sub2api.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	allowPrivateTestTarget(t)
	for _, mode := range []string{"lost", "failed", "completed_created", "invalid_result"} {
		t.Run(mode, func(t *testing.T) {
			var posts, polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					polls.Add(1)
					if mode == "invalid_result" {
						_, _ = io.WriteString(w, `{"id":"task-1","status":"completed","http_status":200,"result":{"data":[]}}`)
						return
					}
					if mode == "completed_created" {
						_, _ = io.WriteString(w, `{"id":"task-1","status":"completed","http_status":201,"result":{"data":[{"b64_json":"aGVsbG8="}]}}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":"task-1","status":"failed","http_status":422,"error":{"message":"fixture rejection","code":"invalid_image","extra":{"preserved":true}}}`)
					return
				}
				posts.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if mode == "lost" {
					connection, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = connection.Close()
					return
				}
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"id":"task-1","status":"processing"}`)
			}))
			defer server.Close()
			model := "sub2api-" + mode
			connection := &dbmodel.ConnectionConfig{
				Version: dbmodel.ConnectionConfigVersionMedia, Selection: "configured", Catalog: dbmodel.ModelCatalog{Format: "manual"},
				Endpoints: []dbmodel.ChannelEndpoint{{ID: "images", Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer", Transport: dbmodel.EndpointTransportSub2APIImageTasks}},
			}
			retries := 3
			testChannel := dbmodel.Channel{
				Name: model, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: model, ConnectionConfig: connection,
				RelayRetryCountOverride: retries,
				Keys:                    []dbmodel.ChannelKey{{Enabled: true, ChannelKey: "fixture-1"}, {Enabled: true, ChannelKey: "fixture-2"}},
			}
			if err := channel.Create(&testChannel, context.Background()); err != nil {
				t.Fatal(err)
			}
			testGroup := dbmodel.Group{Name: model, EndpointType: dbmodel.EndpointTypeImageGeneration, Mode: dbmodel.GroupModeFailover,
				Items: []dbmodel.GroupItem{{ChannelID: testChannel.ID, ModelName: model}},
			}
			if err := group.GroupCreate(&testGroup, context.Background()); err != nil {
				t.Fatal(err)
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(fmt.Sprintf(`{"model":%q,"prompt":"fixture"}`, model)))
			c.Request.Header.Set("Content-Type", "application/json")
			MediaHandler(MediaEndpointImageGeneration, c)
			if posts.Load() != 1 {
				t.Fatalf("uncertain submission was retried: POST=%d", posts.Load())
			}
			if mode == "failed" {
				var response struct {
					Status     string `json:"status"`
					HTTPStatus int    `json:"http_status"`
					Error      struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if recorder.Code != 422 || polls.Load() != 1 || json.Unmarshal(recorder.Body.Bytes(), &response) != nil || response.Status != "failed" || response.HTTPStatus != 422 || response.Error.Code != "invalid_image" || !strings.Contains(recorder.Body.String(), `"preserved":true`) {
					t.Fatalf("failed task response=%d %s polls=%d", recorder.Code, recorder.Body.String(), polls.Load())
				}
			} else if mode == "completed_created" {
				var response struct {
					Data []json.RawMessage `json:"data"`
				}
				if recorder.Code != http.StatusCreated || polls.Load() != 1 || json.Unmarshal(recorder.Body.Bytes(), &response) != nil || len(response.Data) != 1 {
					t.Fatalf("completed task response=%d %s polls=%d", recorder.Code, recorder.Body.String(), polls.Load())
				}
			} else if mode == "invalid_result" {
				if recorder.Code != http.StatusBadGateway || polls.Load() != 1 || !strings.Contains(recorder.Body.String(), "image_task_invalid_result") {
					t.Fatalf("invalid result response=%d %s polls=%d", recorder.Code, recorder.Body.String(), polls.Load())
				}
			} else if recorder.Code != 502 || polls.Load() != 0 || !strings.Contains(recorder.Body.String(), "image_task_submission_unknown") {
				t.Fatalf("unknown task response=%d %s polls=%d", recorder.Code, recorder.Body.String(), polls.Load())
			}
		})
	}
}

func TestSub2APIMediaHandlerCancellationDuringSubmissionBodyRead(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	if err := db.InitDB("sqlite", t.TempDir()+"/sub2api-cancel.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	originalTransport := fixtureClient.Transport
	t.Cleanup(func() { fixtureClient.Transport = originalTransport })
	for _, mode := range []string{"json", "multipart"} {
		t.Run(mode, func(t *testing.T) {
			model := "sub2api-cancel-" + mode
			protocol, endpointType, path := "image_generation", MediaEndpointImageGeneration, "/v1/images/generations"
			if mode == "multipart" {
				protocol, endpointType, path = "image_edit", MediaEndpointImageEdit, "/v1/images/edits"
			}
			testChannel := dbmodel.Channel{
				Name: model, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: model,
				RelayRetryCountOverride: 3,
				Keys:                    []dbmodel.ChannelKey{{Enabled: true, ChannelKey: "fixture-1"}, {Enabled: true, ChannelKey: "fixture-2"}},
				ConnectionConfig: &dbmodel.ConnectionConfig{
					Version: dbmodel.ConnectionConfigVersionMedia, Selection: "configured", Catalog: dbmodel.ModelCatalog{Format: "manual"},
					Endpoints: []dbmodel.ChannelEndpoint{{
						ID: "images", Protocol: protocol, URL: "http://192.0.2.1", URLMode: "base", Auth: "bearer",
						Transport: dbmodel.EndpointTransportSub2APIImageTasks,
					}},
				},
			}
			if err := channel.Create(&testChannel, context.Background()); err != nil {
				t.Fatal(err)
			}
			testGroup := dbmodel.Group{
				Name: model, EndpointType: dbmodel.EndpointTypeImageGeneration, Mode: dbmodel.GroupModeFailover,
				Items: []dbmodel.GroupItem{{ChannelID: testChannel.ID, ModelName: model}},
			}
			if err := group.GroupCreate(&testGroup, context.Background()); err != nil {
				t.Fatal(err)
			}
			clientCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			bodyDone := make(chan struct{})
			var requests atomic.Int32
			fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
				if requests.Add(1) != 1 || request.Method != http.MethodPost || request.URL.Path != path+"/async" {
					return nil, errors.New("unexpected image task request")
				}
				go func() {
					defer close(bodyDone)
					_, _ = io.WriteString(writer, `{"id":`)
					cancel()
					_ = writer.CloseWithError(context.Canceled)
				}()
				return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: reader, Request: request}, nil
			})
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := bytes.NewBufferString(fmt.Sprintf(`{"model":%q,"prompt":"fixture"}`, model))
			contentType := "application/json"
			if mode == "multipart" {
				body.Reset()
				form := multipart.NewWriter(body)
				_ = form.WriteField("model", model)
				_ = form.WriteField("prompt", "fixture")
				image, err := form.CreateFormFile("image", "fixture.png")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(image, "safe fixture")
				_ = form.Close()
				contentType = form.FormDataContentType()
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, body).WithContext(clientCtx)
			c.Request.Header.Set("Content-Type", contentType)
			MediaHandler(endpointType, c)
			if requests.Load() != 1 || c.Writer.Written() || recorder.Body.Len() != 0 {
				t.Fatalf("canceled request wrote a response or retried: requests=%d written=%t body=%s", requests.Load(), c.Writer.Written(), recorder.Body.String())
			}
			<-bodyDone
			if got := stats.ChannelGet(testChannel.ID); got.RequestFailed != 0 || got.RequestSuccess != 0 {
				t.Fatalf("canceled request changed channel statistics: %+v", got)
			}
		})
	}
}

func TestSub2APIAsyncImagesStreamingReturnsClientErrorOrFallsBack(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	if err := db.InitDB("sqlite", t.TempDir()+"/sub2api-stream.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	allowPrivateTestTarget(t)
	gin.SetMode(gin.TestMode)

	type endpointFixture struct {
		name      string
		transport string
		handler   http.Handler
	}
	run := func(t *testing.T, model string, endpoints []endpointFixture, wantStatus int, wantBody string) int32 {
		t.Helper()
		items := make([]dbmodel.GroupItem, 0, len(endpoints))
		var asyncRequests atomic.Int32
		for index, fixture := range endpoints {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fixture.transport == dbmodel.EndpointTransportSub2APIImageTasks {
					asyncRequests.Add(1)
				}
				fixture.handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			endpoint := dbmodel.ChannelEndpoint{
				ID: "images", Protocol: "image_generation", URL: server.URL, URLMode: "base", Auth: "bearer",
				Transport: fixture.transport,
			}
			connection := &dbmodel.ConnectionConfig{
				Version: dbmodel.ConnectionConfigVersionMedia, Selection: "configured", Catalog: dbmodel.ModelCatalog{Format: "manual"},
				Endpoints: []dbmodel.ChannelEndpoint{endpoint},
			}
			testChannel := dbmodel.Channel{
				Name: fixture.name, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: model,
				ConnectionConfig: connection, RelayRetryCountOverride: 0,
				Keys: []dbmodel.ChannelKey{{Enabled: true, ChannelKey: "fixture-key"}},
			}
			if err := channel.Create(&testChannel, context.Background()); err != nil {
				t.Fatal(err)
			}
			items = append(items, dbmodel.GroupItem{ChannelID: testChannel.ID, ModelName: model, Priority: index + 1})
		}
		testGroup := dbmodel.Group{Name: model, EndpointType: dbmodel.EndpointTypeImageGeneration, Mode: dbmodel.GroupModeFailover, Items: items}
		if err := group.GroupCreate(&testGroup, context.Background()); err != nil {
			t.Fatal(err)
		}

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(fmt.Sprintf(
			`{"model":%q,"prompt":"fixture","stream":true}`, model,
		)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("api_key_id", 0)
		MediaHandler(MediaEndpointImageGeneration, c)
		if recorder.Code != wantStatus || !strings.Contains(recorder.Body.String(), wantBody) {
			t.Fatalf("response=%d %s, want status %d containing %q", recorder.Code, recorder.Body.String(), wantStatus, wantBody)
		}
		if asyncRequests.Load() != 0 {
			t.Fatalf("streaming async request was sent upstream %d times", asyncRequests.Load())
		}
		return asyncRequests.Load()
	}

	t.Run("only async task channel returns explicit 400", func(t *testing.T) {
		run(t, "sub2api-stream-only", []endpointFixture{{
			name: "sub2api-stream-only-channel", transport: dbmodel.EndpointTransportSub2APIImageTasks,
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }),
		}}, http.StatusBadRequest, "image_task_stream_unsupported")
	})

	t.Run("available synchronous channel receives streaming request", func(t *testing.T) {
		var directRequests atomic.Int32
		asyncRequests := run(t, "sub2api-stream-fallback", []endpointFixture{
			{
				name: "sub2api-stream-fallback-async", transport: dbmodel.EndpointTransportSub2APIImageTasks,
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }),
			},
			{
				name: "sub2api-stream-fallback-direct", transport: dbmodel.EndpointTransportDirect,
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					directRequests.Add(1)
					if r.URL.Path != "/v1/images/generations" || r.Header.Get("Accept") != "text/event-stream" {
						t.Errorf("direct fallback request path/accept changed: %s %q", r.URL.Path, r.Header.Get("Accept"))
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"type\":\"image_generation.completed\"}\n\n")
				}),
			},
		}, http.StatusOK, "image_generation.completed")
		if asyncRequests != 0 || directRequests.Load() != 1 {
			t.Fatalf("async requests=%d direct requests=%d; want skipped async and one direct fallback", asyncRequests, directRequests.Load())
		}
	})
}
