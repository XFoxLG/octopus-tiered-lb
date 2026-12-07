package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

type mediaSSEChunkWriter struct {
	gin.ResponseWriter
	maxWrite int
	flushes  int
	onFlush  func()
}

func TestForwardMediaImageSSEPreservesLargeFramesAcrossInputModes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })
	payload := "event: image_generation.completed\ndata: " + `{"type":"image_generation.completed","b64_json":"` + strings.Repeat("A", 40*4096) + `"}` + "\n\n"
	for _, mode := range []string{"generation_json", "edit_json", "edit_multipart", "raw"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int64
			path := "/v1/images/generations"
			if strings.HasPrefix(mode, "edit") {
				path = "/v1/images/edits"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer fixture-key" || r.Header.Get("Accept") != "text/event-stream" {
					t.Errorf("image request target or headers changed")
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, payload)
			}))
			defer upstream.Close()
			c, recorder, _ := newMediaSSETestContext()
			body := []byte(`{"model":"fixture-image","prompt":"A blue circle","stream":true}`)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			cfg := mediaEndpointConfig{UpstreamPath: path, MultipartInput: strings.HasPrefix(mode, "edit")}
			if mode == "edit_multipart" {
				var form bytes.Buffer
				writer := multipart.NewWriter(&form)
				_ = writer.WriteField("model", "fixture-image")
				_ = writer.WriteField("prompt", "A blue circle")
				_ = writer.WriteField("stream", "true")
				image, err := writer.CreateFormFile("image", "fixture.png")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = image.Write([]byte("safe fixture"))
				_ = writer.Close()
				c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(form.Bytes()))
				c.Request.Header.Set("Content-Type", writer.FormDataContentType())
				if err := c.Request.ParseMultipartForm(1 << 20); err != nil {
					t.Fatal(err)
				}
				defer c.Request.MultipartForm.RemoveAll()
				body = nil
			}
			group := dbmodel.Group{}
			if mode == "raw" {
				group.EndpointProvider = "raw"
			}
			status, err := forwardMediaRequest(c, cfg, group, &dbmodel.Channel{BaseUrls: []dbmodel.BaseUrl{{URL: upstream.URL}}},
				"fixture-key", body, "fixture-image", "fixture-image", true, context.Background(), nil, 0, nil)
			if err != nil || status != http.StatusOK || recorder.Body.String() != payload || hits.Load() != 1 {
				t.Fatalf("image SSE failed or resubmitted: status=%d error=%v bytes=%d hits=%d", status, err, recorder.Body.Len(), hits.Load())
			}
		})
	}
}

func (w *mediaSSEChunkWriter) Write(p []byte) (int, error) {
	w.maxWrite = max(w.maxWrite, len(p))
	return w.ResponseWriter.Write(p)
}

func (w *mediaSSEChunkWriter) Flush() {
	w.flushes++
	w.ResponseWriter.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
}

func newMediaSSETestContext() (*gin.Context, *httptest.ResponseRecorder, *mediaSSEChunkWriter) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	writer := &mediaSSEChunkWriter{ResponseWriter: c.Writer}
	c.Writer = writer
	return c, recorder, writer
}

func TestHandleSSEResponsePreservesLargeImageFrames(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("safe image fixture"), 4096))
	for _, ending := range []string{"\n", "\r\n"} {
		t.Run(strings.ReplaceAll(ending, "\r", "CR"), func(t *testing.T) {
			payload := strings.Join([]string{
				": upstream ping", "",
				"event: image_generation.partial_image",
				`data: {"type":"image_generation.partial_image","partial_image_index":0,"b64_json":"` + b64 + `"}`, "",
				"event: image_generation.completed",
				`data: {"type":"image_generation.completed","b64_json":"` + b64 + `","usage":{"total_tokens":288}}`, "", "",
			}, ending)
			c, recorder, writer := newMediaSSETestContext()
			c.Writer.Header().Set("ETag", "upstream-etag")
			response := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}
			status, err := handleSSEResponse(c, response)
			if err != nil || status != http.StatusOK {
				t.Fatalf("large image transfer: status=%d error=%v", status, err)
			}
			if got := recorder.Body.String(); got != payload {
				t.Fatalf("SSE bytes changed: got=%d want=%d", len(got), len(payload))
			}
			if writer.maxWrite > 4096 || writer.flushes == 0 {
				t.Fatalf("unbounded or unflushed transfer: max write=%d flushes=%d", writer.maxWrite, writer.flushes)
			}
			if recorder.Header().Get("Content-Type") != "text/event-stream" || recorder.Header().Get("ETag") != "" {
				t.Fatalf("unexpected streaming headers: %v", recorder.Header())
			}
		})
	}
}

func TestHandleSSEResponseLargeLineFlushesBeforeLineEnds(t *testing.T) {
	c, recorder, writer := newMediaSSETestContext()
	flushed := make(chan struct{}, 1)
	writer.onFlush = func() {
		select {
		case flushed <- struct{}{}:
		default:
		}
	}
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	response := &http.Response{StatusCode: http.StatusOK, Body: pr}
	done := make(chan error, 1)
	go func() {
		_, err := handleSSEResponse(c, response)
		done <- err
	}()
	prefix := "data: " + strings.Repeat("A", 4096-len("data: "))
	if _, err := pw.Write([]byte(prefix)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("stream ended before the line completed: %v", err)
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("large SSE line was buffered instead of progressively forwarded")
	}
	const tail = "AAAA\n\n"
	if _, err := pw.Write([]byte(tail)); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not finish after EOF")
	}
	if recorder.Body.String() != prefix+tail {
		t.Fatal("progressive transfer changed SSE bytes")
	}
}

type mediaSSEReadFailure struct{ err error }

func (r mediaSSEReadFailure) Read([]byte) (int, error) { return 0, r.err }

func TestHandleSSEResponseLargeUnterminatedLineKeepsReadOutcome(t *testing.T) {
	payload := "data: " + strings.Repeat("A", 20*4096+17)
	for _, readErr := range []error{io.EOF, io.ErrUnexpectedEOF} {
		t.Run(readErr.Error(), func(t *testing.T) {
			c, recorder, _ := newMediaSSETestContext()
			body := io.MultiReader(strings.NewReader(payload), mediaSSEReadFailure{err: readErr})
			response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}
			status, err := handleSSEResponse(c, response)
			if errors.Is(readErr, io.EOF) {
				if err != nil || status != http.StatusOK {
					t.Fatalf("transport EOF: status=%d error=%v", status, err)
				}
			} else if status != 0 || !errors.Is(err, readErr) {
				t.Fatalf("read error lost: status=%d error=%v", status, err)
			}
			if recorder.Body.String() != payload {
				t.Fatal("read outcome lost received bytes or added a terminal frame")
			}
		})
	}
}

type mediaSSEFailAfterChunkWriter struct {
	gin.ResponseWriter
	writes int
	err    error
	cancel context.CancelFunc
}

func (w *mediaSSEFailAfterChunkWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		if w.cancel != nil {
			w.cancel()
		}
		return 0, w.err
	}
	return w.ResponseWriter.Write(p)
}

func TestHandleSSEResponseLargeLineStopsOnWriteFailure(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(map[bool]string{false: "connected", true: "disconnected"}[disconnect], func(t *testing.T) {
			c, recorder, _ := newMediaSSETestContext()
			clientCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.Request = c.Request.WithContext(clientCtx)
			writeErr := errors.New("fixture writer failed")
			writer := &mediaSSEFailAfterChunkWriter{ResponseWriter: c.Writer, err: writeErr}
			if disconnect {
				writer.cancel = cancel
			}
			c.Writer = writer
			payload := "data: " + strings.Repeat("A", 40*4096) + "\n\n"
			response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(payload))}
			status, err := handleSSEResponse(c, response)
			if status != 0 || writer.writes != 2 || recorder.Body.Len() != 4096 {
				t.Fatalf("write failure did not stop transfer: status=%d writes=%d bytes=%d error=%v", status, writer.writes, recorder.Body.Len(), err)
			}
			if disconnect {
				if !errors.Is(err, errClientDisconnected) {
					t.Fatalf("client disconnect misclassified: %v", err)
				}
			} else if !errors.Is(err, writeErr) || errors.Is(err, errClientDisconnected) {
				t.Fatalf("writer error misclassified: %v", err)
			}
		})
	}
}
