package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

const (
	imageTaskMaxWait          = 40 * time.Minute
	imageTaskPollInterval     = 2 * time.Second
	sub2APIImageTaskMaxWait   = 30 * time.Minute
	sub2APIImageTaskPollEvery = 3 * time.Second
	imageTaskRequestTimeout   = 10 * time.Second
	imageTaskMaxResponseBytes = 64 << 20
	imageTaskIDMaxBytes       = 256
)

func sub2APIImageTaskContext(operationCtx, clientCtx context.Context, startedAt time.Time) (context.Context, context.CancelFunc) {
	deadline := startedAt.Add(sub2APIImageTaskMaxWait)
	if clientDeadline, ok := clientCtx.Deadline(); ok && clientDeadline.Before(deadline) {
		deadline = clientDeadline
	}
	ctx, cancel := context.WithDeadline(operationCtx, deadline)
	stop := context.AfterFunc(clientCtx, cancel)
	if clientCtx.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

var (
	imageTaskIDPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)
	imageTaskNumberPattern = regexp.MustCompile(`^[0-9]{1,256}$`)
)

type mediaTaskNoRetryError struct {
	Code         string
	StatusCode   int
	Detail       string
	ResponseBody json.RawMessage
}

func (err *mediaTaskNoRetryError) Error() string {
	if err == nil {
		return "image task failed"
	}
	return err.Detail
}

func responseStatusForTaskError(err error) int {
	var taskErr *mediaTaskNoRetryError
	if errors.As(err, &taskErr) {
		return taskErr.StatusCode
	}
	if errors.Is(err, errClientDisconnected) {
		return 0
	}
	return http.StatusBadGateway
}

// recoverImageTaskResponse is intentionally limited to configured image
// task transports. It never resubmits an image request and never follows an
// upstream-provided task URL.
func recoverImageTaskResponse(
	operationCtx context.Context,
	clientCtx context.Context,
	httpClient *http.Client,
	channel *dbmodel.Channel,
	group dbmodel.Group,
	endpoint *dbmodel.ChannelEndpoint,
	key string,
	submissionStartedAt time.Time,
	submission *http.Response,
	onSnapshot func(dbmodel.RelayTaskDiagnostics),
) (*http.Response, error) {
	if endpoint == nil || submission == nil {
		return submission, nil
	}

	transport := endpoint.EffectiveTransport()
	fixedGroup := group
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		fixedEndpoint := *endpoint
		fixedEndpoint.Headers = append([]dbmodel.CustomHeader(nil), endpoint.Headers...)
		endpoint = &fixedEndpoint
		fixedGroup.CustomHeader = append([]dbmodel.CustomHeader(nil), group.CustomHeader...)
		group = fixedGroup
		if channel != nil {
			fixedChannel := *channel
			fixedChannel.CustomHeader = append([]dbmodel.CustomHeader(nil), channel.CustomHeader...)
			channel = &fixedChannel
		}
	}
	switch transport {
	case dbmodel.EndpointTransportLupiImageTasks:
		if submission.StatusCode != http.StatusAccepted {
			return submission, nil
		}
	case dbmodel.EndpointTransportPipiImageTasks:
		if submission.StatusCode != http.StatusBadGateway && submission.StatusCode != http.StatusGatewayTimeout {
			return submission, nil
		}
	case dbmodel.EndpointTransportSub2APIImageTasks:
		if submission.StatusCode != http.StatusAccepted {
			body, readErr := readImageTaskBody(submission.Body, maxErrorBodyBytes)
			_ = submission.Body.Close()
			if readErr != nil {
				notifyUnknownImageTask(onSnapshot, clientCtx, transport, submissionStartedAt, submission, submission.StatusCode)
				if clientCtx.Err() != nil {
					return nil, errClientDisconnected
				}
				return nil, &mediaTaskNoRetryError{
					Code: "image_task_submission_unknown", StatusCode: http.StatusBadGateway,
					Detail: "Sub2API submission response could not be confirmed; refusing to submit again",
				}
			}
			if submission.StatusCode < http.StatusBadRequest || submission.StatusCode >= http.StatusInternalServerError {
				notifyUnknownImageTask(onSnapshot, clientCtx, transport, submissionStartedAt, submission, submission.StatusCode)
				return nil, &mediaTaskNoRetryError{
					Code: "image_task_submission_unknown", StatusCode: http.StatusBadGateway,
					Detail: "Sub2API submission response did not confirm rejection or task identity; refusing to submit again",
				}
			}
			snapshot := dbmodel.RelayTaskDiagnostics{
				Transport: transport, SubmissionState: "rejected", Status: "submission_rejected",
				CancelState: "unsupported", StartedAt: submissionStartedAt.UnixMilli(),
				SubmissionHeadersAt: time.Now().UnixMilli(), HTTPStatus: submission.StatusCode,
			}
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			var responseBody json.RawMessage
			if validJSONErrorEnvelope(body) {
				responseBody = append(json.RawMessage(nil), body...)
			}
			return nil, &mediaTaskNoRetryError{
				Code: "image_task_submission_rejected", StatusCode: submission.StatusCode,
				Detail: "Sub2API rejected image task submission", ResponseBody: responseBody,
			}
		}
	default:
		return submission, nil
	}

	bodyLimit := int64(maxErrorBodyBytes)
	if transport == dbmodel.EndpointTransportLupiImageTasks || transport == dbmodel.EndpointTransportSub2APIImageTasks {
		bodyLimit = 1 << 20
	}
	body, readErr := readImageTaskBody(submission.Body, bodyLimit)
	_ = submission.Body.Close()
	if readErr != nil {
		if transport == dbmodel.EndpointTransportSub2APIImageTasks {
			notifyUnknownImageTask(onSnapshot, clientCtx, transport, submissionStartedAt, submission, 0)
			if clientCtx.Err() != nil {
				return nil, errClientDisconnected
			}
		}
		return nil, &mediaTaskNoRetryError{
			Code:       "image_task_submission_unknown",
			StatusCode: http.StatusBadGateway,
			Detail:     "image task submission response could not be read; refusing to submit again",
		}
	}

	taskID, parseErr := imageTaskIDFromSubmission(transport, body)
	if parseErr != nil {
		if transport == dbmodel.EndpointTransportSub2APIImageTasks {
			notifyUnknownImageTask(onSnapshot, clientCtx, transport, submissionStartedAt, submission, 0)
		}
		code := "image_task_submission_unknown"
		detail := "upstream may have accepted the image task but returned no usable task ID; refusing to submit again"
		if transport == dbmodel.EndpointTransportPipiImageTasks {
			detail = "upstream returned an image task recovery status without a usable task ID; refusing to submit again"
		}
		return nil, &mediaTaskNoRetryError{Code: code, StatusCode: http.StatusBadGateway, Detail: detail}
	}
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		var accepted struct {
			ID     json.RawMessage `json:"id"`
			TaskID json.RawMessage `json:"task_id"`
			Status string          `json:"status"`
		}
		if err := json.Unmarshal(body, &accepted); err != nil ||
			accepted.Status != "processing" ||
			imageTaskTaskIDMismatch(accepted.ID, accepted.TaskID, taskID) {
			notifyUnknownImageTask(onSnapshot, clientCtx, transport, submissionStartedAt, submission, 0)
			return nil, &mediaTaskNoRetryError{
				Code: "image_task_submission_unknown", StatusCode: http.StatusBadGateway,
				Detail: "Sub2API accepted an image task with an invalid status; refusing to submit again",
			}
		}
	}

	if httpClient == nil || channel == nil {
		return nil, &mediaTaskNoRetryError{Code: "image_task_recovery_failed", StatusCode: http.StatusBadGateway, Detail: "image task cannot be recovered without an upstream HTTP client"}
	}

	taskBaseCtx, cancelTask := context.WithCancel(operationCtx)
	stopClientCancel := context.AfterFunc(clientCtx, cancelTask)
	defer func() {
		stopClientCancel()
		cancelTask()
	}()
	maxWait := imageTaskMaxWait
	pollInterval := imageTaskPollInterval
	startedAt := time.Now()
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		maxWait = sub2APIImageTaskMaxWait
		pollInterval = sub2APIImageTaskPollEvery
		if submissionStartedAt.IsZero() {
			return nil, &mediaTaskNoRetryError{Code: "image_task_recovery_failed", StatusCode: http.StatusBadGateway, Detail: "Sub2API image task submission preparation time is missing"}
		}
		startedAt = submissionStartedAt
	}
	deadline := startedAt.Add(maxWait)
	if operationDeadline, ok := operationCtx.Deadline(); ok && operationDeadline.Before(deadline) {
		deadline = operationDeadline
	}
	if clientDeadline, ok := clientCtx.Deadline(); ok && clientDeadline.Before(deadline) {
		deadline = clientDeadline
	}
	taskCtx, cancelDeadline := context.WithDeadline(taskBaseCtx, deadline)
	defer cancelDeadline()

	deadlineAt := deadline
	if operationDeadline, ok := taskCtx.Deadline(); ok {
		deadlineAt = operationDeadline
	}
	cancelState := "not_requested"
	status := "queued"
	firstPollDelay := time.Duration(0)
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		// The published Sub2API contract has no single-task cancellation endpoint.
		cancelState = "unsupported"
		status = "processing"
		firstPollDelay = imageTaskRetryAfter(submission.Header, pollInterval)
	}
	snapshot := dbmodel.RelayTaskDiagnostics{
		Transport:           transport,
		TaskID:              taskID,
		SubmissionState:     "accepted",
		Status:              status,
		CancelState:         cancelState,
		SubmissionHeadersAt: time.Now().UnixMilli(),
		HTTPStatus:          submission.StatusCode,
		RetryAfterMS:        firstPollDelay.Milliseconds(),
		StartedAt:           startedAt.UnixMilli(),
		DeadlineAt:          deadlineAt.UnixMilli(),
	}
	notifyImageTaskSnapshot(onSnapshot, snapshot)

	pollClient := *httpClient
	pollClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	firstPoll := true
	for {
		if err := taskCtx.Err(); err != nil {
			if clientCtx.Err() != nil {
				snapshot.CancelledAt = time.Now().UnixMilli()
				snapshot.LastObservedAt = snapshot.CancelledAt
				snapshot.TimedOut = errors.Is(clientCtx.Err(), context.DeadlineExceeded)
				notifyImageTaskSnapshot(onSnapshot, snapshot)
				return nil, errClientDisconnected
			}
			snapshot.Status = "timed_out"
			snapshot.TimedOut = errors.Is(err, context.DeadlineExceeded)
			snapshot.LastObservedAt = time.Now().UnixMilli()
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			return nil, &mediaTaskNoRetryError{
				Code:       "image_task_recovery_timeout",
				StatusCode: http.StatusGatewayTimeout,
				Detail:     fmt.Sprintf("image task %s did not produce a completed result before the request deadline", transport),
			}
		}

		if firstPoll && transport == dbmodel.EndpointTransportSub2APIImageTasks {
			if err := waitForImageTask(taskCtx, firstPollDelay); err != nil {
				continue
			}
		}
		firstPoll = false
		snapshot.PollCount++
		response, pollErr := fetchImageTask(taskCtx, &pollClient, channel, group, endpoint, key, taskID)
		snapshot.QueryRetryCount += response.QueryRetryCount
		if response.QueryHTTPStatus != 0 {
			snapshot.HTTPStatus = response.QueryHTTPStatus
		}
		if pollErr != nil {
			if clientCtx.Err() != nil {
				snapshot.CancelledAt = time.Now().UnixMilli()
				snapshot.LastObservedAt = snapshot.CancelledAt
				snapshot.TimedOut = errors.Is(clientCtx.Err(), context.DeadlineExceeded)
				notifyImageTaskSnapshot(onSnapshot, snapshot)
				return nil, errClientDisconnected
			}
			if taskCtx.Err() != nil {
				continue
			}
			if transport == dbmodel.EndpointTransportSub2APIImageTasks && response.Status == "completed" {
				snapshot.Status = "invalid_result"
				snapshot.Done = true
				snapshot.TerminalReported = true
				snapshot.RetryAfterMS = response.RetryAfter.Milliseconds()
				if response.HTTPStatus != 0 {
					snapshot.HTTPStatus = response.HTTPStatus
				}
				snapshot.LastObservedAt = time.Now().UnixMilli()
				notifyImageTaskSnapshot(onSnapshot, snapshot)
				return nil, &mediaTaskNoRetryError{
					Code: "image_task_invalid_result", StatusCode: http.StatusBadGateway,
					Detail: "image task completed but returned an invalid result",
				}
			}
			snapshot.Status = "query_failed"
			snapshot.LastObservedAt = time.Now().UnixMilli()
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			detail := fmt.Sprintf("image task query failed; the original request was not resubmitted: %v", pollErr)
			if transport == dbmodel.EndpointTransportSub2APIImageTasks {
				detail = "Sub2API image task query failed; refusing to submit again"
			}
			return nil, &mediaTaskNoRetryError{
				Code:       "image_task_recovery_failed",
				StatusCode: http.StatusBadGateway,
				Detail:     detail,
			}
		}

		status := strings.ToLower(strings.TrimSpace(response.Status))
		snapshot.Status = status
		if response.HTTPStatus != 0 {
			snapshot.HTTPStatus = response.HTTPStatus
		}
		snapshot.RetryAfterMS = response.RetryAfter.Milliseconds()
		snapshot.LastObservedAt = time.Now().UnixMilli()
		notifyImageTaskSnapshot(onSnapshot, snapshot)

		switch status {
		case "not_start", "submitted", "queued", "pending", "processing", "running", "in_progress", "generating":
			delay := pollInterval
			if transport == dbmodel.EndpointTransportSub2APIImageTasks {
				delay = response.RetryAfter
				if delay <= 0 {
					delay = pollInterval
				}
			}
			if err := waitForImageTask(taskCtx, delay); err != nil {
				continue
			}
		case "completed", "complete", "succeeded", "success", "done":
			var result []byte
			var err error
			if transport == dbmodel.EndpointTransportSub2APIImageTasks {
				result, err = sub2APICompletedImageResult(response.Result)
			} else {
				result, err = normalizeOpenAIImageResult(response.Result)
			}
			if err != nil {
				snapshot.Status = "invalid_result"
				snapshot.LastObservedAt = time.Now().UnixMilli()
				notifyImageTaskSnapshot(onSnapshot, snapshot)
				return nil, &mediaTaskNoRetryError{
					Code:       "image_task_invalid_result",
					StatusCode: http.StatusBadGateway,
					Detail:     "image task completed but returned an invalid result",
				}
			}
			snapshot.Done = true
			snapshot.TerminalReported = true
			snapshot.LastObservedAt = time.Now().UnixMilli()
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			statusCode := http.StatusOK
			if transport == dbmodel.EndpointTransportSub2APIImageTasks && response.HTTPStatus >= 200 && response.HTTPStatus < 300 {
				statusCode = response.HTTPStatus
			}
			return &http.Response{
				StatusCode:    statusCode,
				Status:        http.StatusText(statusCode),
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				Body:          io.NopCloser(bytes.NewReader(result)),
				ContentLength: int64(len(result)),
				Request:       submission.Request,
			}, nil
		case "failed", "failure", "error", "cancelled", "canceled", "expired", "rejected":
			snapshot.Done = true
			snapshot.TerminalReported = true
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			detail := response.Error
			if detail == "" {
				detail = "upstream marked the task as " + status
			}
			errorBody := json.RawMessage(nil)
			statusCode := http.StatusBadGateway
			errorDetail := "image task failed: " + detail
			if transport == dbmodel.EndpointTransportSub2APIImageTasks {
				errorBody, _ = json.Marshal(struct {
					Status     string          `json:"status"`
					HTTPStatus int             `json:"http_status"`
					Error      json.RawMessage `json:"error"`
				}{Status: status, HTTPStatus: response.HTTPStatus, Error: response.ErrorPayload})
				statusCode = response.HTTPStatus
				if statusCode < http.StatusBadRequest || statusCode > 599 {
					statusCode = http.StatusBadGateway
				}
				errorDetail = "Sub2API image task failed"
			}
			return nil, &mediaTaskNoRetryError{
				Code:         "image_task_failed",
				StatusCode:   statusCode,
				Detail:       errorDetail,
				ResponseBody: errorBody,
			}
		default:
			return nil, &mediaTaskNoRetryError{
				Code:       "image_task_unknown_status",
				StatusCode: http.StatusBadGateway,
				Detail:     fmt.Sprintf("image task returned an unsupported status %q; refusing to submit again", status),
			}
		}
	}
}

func notifyUnknownImageTask(
	callback func(dbmodel.RelayTaskDiagnostics),
	clientCtx context.Context,
	transport string,
	startedAt time.Time,
	submission *http.Response,
	status int,
) {
	snapshot := dbmodel.RelayTaskDiagnostics{
		Transport: transport, SubmissionState: "unknown", Status: "submission_unknown",
		CancelState:    "unsupported",
		LastObservedAt: time.Now().UnixMilli(), HTTPStatus: status,
	}
	if !startedAt.IsZero() {
		snapshot.StartedAt = startedAt.UnixMilli()
	}
	if submission != nil {
		snapshot.SubmissionHeadersAt = time.Now().UnixMilli()
		if status == 0 {
			snapshot.HTTPStatus = submission.StatusCode
		}
	}
	if clientErr := clientCtx.Err(); clientErr != nil {
		snapshot.CancelledAt = snapshot.LastObservedAt
		snapshot.TimedOut = errors.Is(clientErr, context.DeadlineExceeded)
	}
	notifyImageTaskSnapshot(callback, snapshot)
}

type imageTaskPollResult struct {
	Status          string
	Result          json.RawMessage
	Error           string
	ErrorPayload    json.RawMessage
	HTTPStatus      int
	QueryHTTPStatus int
	QueryRetryCount int
	RetryAfter      time.Duration
}

type imageTaskRecord struct {
	ID         json.RawMessage   `json:"id"`
	TaskID     json.RawMessage   `json:"task_id"`
	Status     string            `json:"status"`
	State      string            `json:"state"`
	Terminal   bool              `json:"terminal"`
	Result     json.RawMessage   `json:"result"`
	Output     json.RawMessage   `json:"output"`
	Data       json.RawMessage   `json:"data"`
	Results    []json.RawMessage `json:"results"`
	Error      json.RawMessage   `json:"error"`
	Detail     json.RawMessage   `json:"detail"`
	FailReason string            `json:"fail_reason"`
	HTTPStatus int               `json:"http_status"`
}

func imageTaskIDFromSubmission(transport string, body []byte) (string, error) {
	var raw struct {
		ID     json.RawMessage `json:"id"`
		TaskID json.RawMessage `json:"task_id"`
		Data   json.RawMessage `json:"data"`
		Detail json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", fmt.Errorf("invalid task submission JSON: %w", err)
	}
	var data struct {
		ID     json.RawMessage `json:"id"`
		TaskID json.RawMessage `json:"task_id"`
	}
	var detail struct {
		TaskID json.RawMessage `json:"task_id"`
	}
	_ = json.Unmarshal(raw.Data, &data)
	_ = json.Unmarshal(raw.Detail, &detail)
	var id string
	switch transport {
	case dbmodel.EndpointTransportLupiImageTasks:
		id = firstNonEmpty(imageTaskIDValue(raw.TaskID), imageTaskIDValue(raw.ID), imageTaskIDValue(data.TaskID), imageTaskIDValue(data.ID))
	case dbmodel.EndpointTransportPipiImageTasks:
		id = firstNonEmpty(imageTaskIDValue(detail.TaskID), imageTaskIDValue(raw.TaskID), imageTaskIDValue(data.TaskID))
	case dbmodel.EndpointTransportSub2APIImageTasks:
		return sub2APIImageTaskID(raw.ID, raw.TaskID)
	}
	if !imageTaskIDPattern.MatchString(id) || len(id) > imageTaskIDMaxBytes {
		return "", errors.New("missing or invalid task ID")
	}
	return id, nil
}

func sub2APIImageTaskID(rawID, rawTaskID json.RawMessage) (string, error) {
	id, idOK := sub2APIStringID(rawID)
	taskID, taskIDOK := sub2APIStringID(rawTaskID)
	if (len(rawID) > 0 && string(rawID) != "null" && !idOK) ||
		(len(rawTaskID) > 0 && string(rawTaskID) != "null" && !taskIDOK) {
		return "", errors.New("invalid task ID field")
	}
	if !idOK && !taskIDOK {
		return "", errors.New("missing string task ID")
	}
	if idOK && taskIDOK && id != taskID {
		return "", errors.New("task ID fields do not match")
	}
	if !idOK {
		id = taskID
	}
	if !validSub2APIImageTaskID(id) {
		return "", errors.New("invalid task ID")
	}
	return id, nil
}

func sub2APIStringID(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil || id == "" {
		return "", false
	}
	return id, true
}

func validSub2APIImageTaskID(id string) bool {
	if strings.TrimSpace(id) != id || id == "" || id == "." || id == ".." || len(id) > imageTaskIDMaxBytes || !utf8.ValidString(id) {
		return false
	}
	for _, char := range id {
		if unicode.IsControl(char) {
			return false
		}
	}
	return true
}

func imageTaskTaskIDMismatch(rawID, rawTaskID json.RawMessage, expected string) bool {
	id, err := sub2APIImageTaskID(rawID, rawTaskID)
	return err != nil || id != expected
}

func imageTaskIDValue(raw json.RawMessage) string {
	value := strings.TrimSpace(string(raw))
	if value == "" || value == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	// Pipi documents task_id as a JSON number in both success and timeout
	// examples. Keep its decimal spelling and reject exponent/fraction forms.
	if imageTaskNumberPattern.MatchString(value) {
		return value
	}
	return ""
}

func fetchImageTask(
	taskCtx context.Context,
	client *http.Client,
	channel *dbmodel.Channel,
	group dbmodel.Group,
	endpoint *dbmodel.ChannelEndpoint,
	key string,
	taskID string,
) (imageTaskPollResult, error) {
	taskURL, err := imageTaskPollURL(endpoint, taskID)
	if err != nil {
		return imageTaskPollResult{}, err
	}
	var lastErr error
	var queryRetries int
	var queryHTTPStatus int
	var retryAfter time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		queryRetries = attempt
		requestCtx, cancel := context.WithTimeout(taskCtx, imageTaskRequestTimeout)
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, taskURL, nil)
		if err != nil {
			cancel()
			return imageTaskPollResult{}, err
		}
		request.Header.Set("Accept", "application/json")
		for _, header := range group.CustomHeader {
			if strings.TrimSpace(header.HeaderKey) != "" {
				request.Header.Set(header.HeaderKey, header.HeaderValue)
			}
		}
		channel.ApplyConnectionHeaders(request, dbmodel.ConnectionPlan{Endpoint: endpoint, AdapterType: -1}, key)
		if endpoint.EffectiveTransport() == dbmodel.EndpointTransportSub2APIImageTasks {
			request.Header.Set("Authorization", "Bearer "+key)
			request.Header.Set("Accept", "application/json")
		}
		safeCtx, safeErr := xurl.AssertSafeRequestWithPin(request)
		if safeErr != nil {
			cancel()
			return imageTaskPollResult{}, fmt.Errorf("task query URL is not allowed: %w", safeErr)
		}
		request = request.WithContext(safeCtx)
		response, requestErr := client.Do(request)
		if requestErr != nil {
			cancel()
			if endpoint.EffectiveTransport() == dbmodel.EndpointTransportSub2APIImageTasks {
				lastErr = errors.New("Sub2API task query request failed")
			} else {
				lastErr = fmt.Errorf("GET task result: %w", requestErr)
			}
			if errors.Is(taskCtx.Err(), context.Canceled) || errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
				return imageTaskPollResult{
					QueryHTTPStatus: queryHTTPStatus,
					QueryRetryCount: queryRetries,
					RetryAfter:      retryAfter,
				}, taskCtx.Err()
			}
			if attempt < 2 {
				delay := time.Duration(attempt+1) * time.Second
				if retryAfter > delay {
					delay = retryAfter
				}
				if err := waitForImageTask(taskCtx, delay); err != nil {
					return imageTaskPollResult{
						QueryHTTPStatus: queryHTTPStatus,
						QueryRetryCount: queryRetries,
						RetryAfter:      retryAfter,
					}, err
				}
				continue
			}
			break
		}

		payload, bodyErr := readImageTaskBody(response.Body, imageTaskMaxResponseBytes)
		queryHTTPStatus = response.StatusCode
		retryAfter = parseRetryAfterHeader(response.Header.Get("Retry-After"), time.Now())
		_ = response.Body.Close()
		cancel()
		if bodyErr != nil {
			lastErr = errors.New("read task result failed")
			if err := taskCtx.Err(); err != nil {
				return imageTaskPollResult{
					QueryHTTPStatus: queryHTTPStatus,
					QueryRetryCount: queryRetries,
					RetryAfter:      retryAfter,
				}, err
			}
			retryableResponse := response.StatusCode == http.StatusOK ||
				response.StatusCode == http.StatusRequestTimeout ||
				response.StatusCode == http.StatusTooEarly ||
				response.StatusCode == http.StatusTooManyRequests ||
				response.StatusCode >= http.StatusInternalServerError
			if retryableResponse && attempt < 2 {
				delay := time.Duration(attempt+1) * time.Second
				if retryAfter > delay {
					delay = retryAfter
				}
				if err := waitForImageTask(taskCtx, delay); err != nil {
					return imageTaskPollResult{
						QueryHTTPStatus: queryHTTPStatus,
						QueryRetryCount: queryRetries,
						RetryAfter:      retryAfter,
					}, err
				}
				continue
			}
			return imageTaskPollResult{
				QueryHTTPStatus: queryHTTPStatus,
				QueryRetryCount: queryRetries,
				RetryAfter:      retryAfter,
			}, lastErr
		}
		if response.StatusCode != http.StatusOK {
			if endpoint.EffectiveTransport() == dbmodel.EndpointTransportSub2APIImageTasks {
				lastErr = fmt.Errorf("Sub2API task query returned HTTP %d", response.StatusCode)
			} else {
				detail := truncateImageTaskDetail(string(payload), 2048)
				lastErr = fmt.Errorf("GET task result returned HTTP %d: %s", response.StatusCode, detail)
			}
			if (response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooEarly ||
				response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500) && attempt < 2 {
				delay := time.Duration(attempt+1) * time.Second
				if retryAfter > delay {
					delay = retryAfter
				}
				if err := waitForImageTask(taskCtx, delay); err != nil {
					return imageTaskPollResult{
						QueryHTTPStatus: queryHTTPStatus,
						QueryRetryCount: queryRetries,
						RetryAfter:      retryAfter,
					}, err
				}
				continue
			}
			return imageTaskPollResult{
				QueryHTTPStatus: queryHTTPStatus,
				QueryRetryCount: queryRetries,
				RetryAfter:      retryAfter,
			}, lastErr
		}
		result, parseErr := parseImageTaskPollResult(endpoint.EffectiveTransport(), taskID, payload)
		result.QueryHTTPStatus = queryHTTPStatus
		result.QueryRetryCount = queryRetries
		result.RetryAfter = retryAfter
		return result, parseErr
	}
	return imageTaskPollResult{
		QueryHTTPStatus: queryHTTPStatus,
		QueryRetryCount: queryRetries,
		RetryAfter:      retryAfter,
	}, lastErr
}

func imageTaskPollURL(endpoint *dbmodel.ChannelEndpoint, taskID string) (string, error) {
	if endpoint == nil {
		return "", errors.New("invalid image task endpoint or ID")
	}
	if endpoint.EffectiveTransport() == dbmodel.EndpointTransportSub2APIImageTasks {
		if !validSub2APIImageTaskID(taskID) {
			return "", errors.New("invalid image task endpoint or ID")
		}
	} else if !imageTaskIDPattern.MatchString(taskID) {
		return "", errors.New("invalid image task endpoint or ID")
	}
	submissionURL := endpoint.URL
	if endpoint.EffectiveTransport() == dbmodel.EndpointTransportSub2APIImageTasks {
		var err error
		submissionURL, err = endpoint.BuildURL("sub2api-image-task", false)
		if err != nil {
			return "", errors.New("invalid image task endpoint URL")
		}
	}
	base, err := url.Parse(submissionURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", errors.New("invalid image task endpoint URL")
	}
	u := &url.URL{Scheme: base.Scheme, Host: base.Host}
	switch endpoint.EffectiveTransport() {
	case dbmodel.EndpointTransportLupiImageTasks:
		u.Path = "/api/image-tasks"
		query := url.Values{}
		query.Set("ids", taskID)
		u.RawQuery = query.Encode()
	case dbmodel.EndpointTransportPipiImageTasks:
		u.Path = "/api/v1/tasks/" + taskID
	case dbmodel.EndpointTransportSub2APIImageTasks:
		u.RawQuery = base.RawQuery
		// BuildURL defines the configured OpenAI-compatible API root, including
		// any reverse-proxy prefix. Replace only the image operation suffix.
		root := strings.TrimSuffix(base.EscapedPath(), "/")
		switch endpoint.Protocol {
		case "image_generation":
			if !strings.HasSuffix(root, "/images/generations/async") {
				return "", errors.New("Sub2API generation endpoint path is not canonical")
			}
			root = strings.TrimSuffix(root, "/images/generations/async")
		case "image_edit":
			if !strings.HasSuffix(root, "/images/edits/async") {
				return "", errors.New("Sub2API edit endpoint path is not canonical")
			}
			root = strings.TrimSuffix(root, "/images/edits/async")
		default:
			return "", errors.New("Sub2API transport requires an image protocol")
		}
		escapedID := url.PathEscape(taskID)
		u.RawPath = root + "/images/tasks/" + escapedID
		u.Path, _ = url.PathUnescape(u.RawPath)
		return u.String(), nil
	default:
		return "", errors.New("unsupported image task transport")
	}
	return u.String(), nil
}

func parseImageTaskPollResult(transport, taskID string, body []byte) (imageTaskPollResult, error) {
	if transport != dbmodel.EndpointTransportSub2APIImageTasks && isOpenAIImageResult(body) {
		return imageTaskPollResult{Status: "completed", Result: body}, nil
	}
	var direct imageTaskRecord
	if err := json.Unmarshal(body, &direct); err != nil {
		return imageTaskPollResult{}, fmt.Errorf("invalid task result JSON: %w", err)
	}
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		if imageTaskTaskIDMismatch(direct.ID, direct.TaskID, taskID) {
			return imageTaskPollResult{}, errors.New("Sub2API task query did not return the requested task ID")
		}
		switch direct.Status {
		case "processing", "completed", "failed":
		default:
			return imageTaskPollResult{}, errors.New("Sub2API task query returned an invalid status")
		}
		result, err := imageTaskRecordResult(transport, direct, taskID)
		if err != nil {
			return imageTaskPollResult{}, err
		}
		if direct.Status == "completed" {
			if _, err := sub2APICompletedImageResult(result.Result); err != nil {
				return result, errors.New("Sub2API completed task returned an invalid image result")
			}
		}
		return result, nil
	}
	if direct.taskID() != "" {
		return imageTaskRecordResult(transport, direct, taskID)
	}

	if transport == dbmodel.EndpointTransportPipiImageTasks {
		// The published Pipi schema also permits the task object under data.
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return imageTaskPollResult{}, fmt.Errorf("invalid Pipi task envelope: %w", err)
		}
		var nested imageTaskRecord
		if len(envelope.Data) > 0 && json.Unmarshal(envelope.Data, &nested) == nil && nested.taskID() != "" {
			return imageTaskRecordResult(transport, nested, taskID)
		}
		return imageTaskPollResult{}, errors.New("Pipi task query did not return the requested task ID")
	}

	if transport != dbmodel.EndpointTransportLupiImageTasks {
		return imageTaskPollResult{}, fmt.Errorf("unsupported image task transport %q", transport)
	}

	var wrapper struct {
		Tasks []json.RawMessage `json:"tasks"`
		Items []json.RawMessage `json:"items"`
		Data  json.RawMessage   `json:"data"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return imageTaskPollResult{}, fmt.Errorf("invalid Lupi task envelope: %w", err)
	}
	records := firstImageTaskRecords(wrapper.Items, wrapper.Tasks)
	if len(records) == 0 && len(wrapper.Data) > 0 {
		if err := json.Unmarshal(wrapper.Data, &records); err != nil {
			var nested struct {
				Items []json.RawMessage `json:"items"`
				Tasks []json.RawMessage `json:"tasks"`
			}
			if nestedErr := json.Unmarshal(wrapper.Data, &nested); nestedErr != nil {
				return imageTaskPollResult{}, fmt.Errorf("invalid Lupi task data: %w", err)
			}
			records = firstImageTaskRecords(nested.Items, nested.Tasks)
		}
	}
	if len(records) == 0 && strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
		if err := json.Unmarshal(body, &records); err != nil {
			return imageTaskPollResult{}, fmt.Errorf("invalid Lupi task list: %w", err)
		}
	}
	for _, rawRecord := range records {
		var record imageTaskRecord
		if err := json.Unmarshal(rawRecord, &record); err != nil {
			return imageTaskPollResult{}, fmt.Errorf("invalid Lupi task record: %w", err)
		}
		if record.taskID() == taskID {
			return imageTaskRecordResult(transport, record, taskID)
		}
	}
	return imageTaskPollResult{}, errors.New("Lupi task query did not return the requested task ID")
}

func firstImageTaskRecords(sets ...[]json.RawMessage) []json.RawMessage {
	for _, records := range sets {
		if len(records) > 0 {
			return records
		}
	}
	return nil
}

func (record imageTaskRecord) taskID() string {
	return firstNonEmpty(imageTaskIDValue(record.TaskID), imageTaskIDValue(record.ID))
}

func imageTaskRecordResult(transport string, record imageTaskRecord, expectedID string) (imageTaskPollResult, error) {
	id := record.taskID()
	if id != expectedID {
		return imageTaskPollResult{}, errors.New("task query returned a different task ID")
	}
	status := firstNonEmpty(record.Status, record.State)
	result := record.Result
	if transport == dbmodel.EndpointTransportLupiImageTasks && strings.EqualFold(status, "success") {
		if !record.Terminal {
			status = "processing"
			result = nil
		} else if len(record.Results) > 0 {
			result, _ = json.Marshal(map[string]any{"data": record.Results})
		}
	}
	if transport != dbmodel.EndpointTransportSub2APIImageTasks {
		if len(result) == 0 || string(result) == "null" {
			result = record.Output
		}
		if len(result) == 0 || string(result) == "null" {
			result = record.Data
		}
	}
	if status == "" && isOpenAIImageResult(result) {
		status = "completed"
	}
	detail := firstNonEmpty(record.FailReason, imageTaskErrorText(record.Error), imageTaskErrorText(record.Detail))
	if len(detail) > 2048 {
		detail = detail[:2048]
	}
	errorPayload := json.RawMessage(nil)
	httpStatus := 0
	if transport == dbmodel.EndpointTransportSub2APIImageTasks {
		if record.Status == "failed" && !validSub2APIError(record.Error) {
			return imageTaskPollResult{}, errors.New("Sub2API failed task omitted its error object")
		}
		if record.Status == "completed" && record.HTTPStatus != 0 && (record.HTTPStatus < 200 || record.HTTPStatus >= 300) {
			return imageTaskPollResult{}, errors.New("Sub2API completed task returned an invalid http_status")
		}
		if len(record.Error) > 0 && string(record.Error) != "null" && json.Valid(record.Error) {
			errorPayload = append(json.RawMessage(nil), record.Error...)
		}
		httpStatus = record.HTTPStatus
	}
	return imageTaskPollResult{Status: status, Result: result, Error: strings.Trim(detail, `"`), ErrorPayload: errorPayload, HTTPStatus: httpStatus}, nil
}

func imageTaskErrorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var message string
	if json.Unmarshal(raw, &message) == nil {
		return strings.TrimSpace(message)
	}
	var object struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return firstNonEmpty(object.Message, object.Detail)
	}
	return strings.TrimSpace(string(raw))
}

func normalizeOpenAIImageResult(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("completed task has no result")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err == nil {
		data := object["data"]
		if !validImageDataArray(data) {
			return nil, errors.New("result does not contain image URLs or base64 data")
		}
		return append([]byte(nil), raw...), nil
	}
	var images []json.RawMessage
	if err := json.Unmarshal(raw, &images); err == nil && validImageDataArray(raw) {
		return json.Marshal(map[string]any{"data": images})
	}
	return nil, errors.New("result is not an OpenAI-compatible image object")
}

func sub2APICompletedImageResult(raw json.RawMessage) ([]byte, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid result JSON")
	}
	var object struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &object); err != nil || !validSub2APIImageData(object.Data) {
		return nil, errors.New("result does not contain usable OpenAI Images data")
	}
	return append([]byte(nil), raw...), nil
}

func isOpenAIImageResult(raw []byte) bool {
	var result struct {
		Data json.RawMessage `json:"data"`
	}
	return json.Unmarshal(raw, &result) == nil && validImageDataArray(result.Data)
}

func validImageDataArray(raw json.RawMessage) bool {
	var images []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &images) != nil || len(images) == 0 {
		return false
	}
	for _, image := range images {
		var fields struct {
			URL    string `json:"url"`
			Base64 string `json:"b64_json"`
		}
		if json.Unmarshal(image, &fields) != nil || (strings.TrimSpace(fields.URL) == "" && strings.TrimSpace(fields.Base64) == "") {
			return false
		}
	}
	return true
}

func validSub2APIImageData(raw json.RawMessage) bool {
	if !validImageDataArray(raw) {
		return false
	}
	var images []struct {
		URL    string `json:"url"`
		Base64 string `json:"b64_json"`
	}
	if json.Unmarshal(raw, &images) != nil {
		return false
	}
	for _, image := range images {
		if encoded := strings.TrimSpace(image.Base64); encoded != "" {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err == nil && len(decoded) > 0 {
				continue
			}
		}
		parsed, err := url.Parse(strings.TrimSpace(image.URL))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
			return false
		}
	}
	return true
}

func validJSONErrorEnvelope(body []byte) bool {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	return json.Unmarshal(body, &envelope) == nil && validSub2APIError(envelope.Error)
}

func validSub2APIError(raw json.RawMessage) bool {
	return len(raw) > 0 && json.Valid(raw)
}

func imageTaskRetryAfter(header http.Header, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "0" {
		return 0
	}
	if delay := parseRetryAfterHeader(value, time.Now()); delay > 0 {
		return delay
	}
	if _, err := http.ParseTime(value); err == nil {
		return 0
	}
	return fallback
}

func waitForImageTask(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readImageTaskBody(body io.Reader, maxBytes int64) ([]byte, error) {
	if body == nil {
		return nil, errors.New("upstream response body is nil")
	}
	payload, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxBytes)
	}
	return payload, nil
}

func truncateImageTaskDetail(detail string, maxBytes int) string {
	detail = strings.TrimSpace(detail)
	if len(detail) > maxBytes {
		return detail[:maxBytes]
	}
	return detail
}

func notifyImageTaskSnapshot(callback func(dbmodel.RelayTaskDiagnostics), snapshot dbmodel.RelayTaskDiagnostics) {
	if callback != nil {
		callback(snapshot)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}
