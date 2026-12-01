package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

const (
	imageTaskMaxWait          = 40 * time.Minute
	imageTaskPollInterval     = 2 * time.Second
	imageTaskRequestTimeout   = 10 * time.Second
	imageTaskMaxResponseBytes = 64 << 20
	imageTaskIDMaxBytes       = 256
)

var (
	imageTaskIDPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)
	imageTaskNumberPattern = regexp.MustCompile(`^[0-9]{1,256}$`)
)

type mediaTaskNoRetryError struct {
	Code       string
	StatusCode int
	Detail     string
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

// recoverImageTaskResponse is intentionally limited to the two configured image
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
	submission *http.Response,
	onSnapshot func(dbmodel.RelayTaskDiagnostics),
) (*http.Response, error) {
	if endpoint == nil || submission == nil {
		return submission, nil
	}

	transport := endpoint.EffectiveTransport()
	switch transport {
	case dbmodel.EndpointTransportLupiImageTasks:
		if submission.StatusCode != http.StatusAccepted {
			return submission, nil
		}
	case dbmodel.EndpointTransportPipiImageTasks:
		if submission.StatusCode != http.StatusBadGateway && submission.StatusCode != http.StatusGatewayTimeout {
			return submission, nil
		}
	default:
		return submission, nil
	}

	bodyLimit := int64(maxErrorBodyBytes)
	if transport == dbmodel.EndpointTransportLupiImageTasks {
		bodyLimit = 1 << 20
	}
	body, readErr := readImageTaskBody(submission.Body, bodyLimit)
	_ = submission.Body.Close()
	if readErr != nil {
		return nil, &mediaTaskNoRetryError{
			Code:       "image_task_submission_unknown",
			StatusCode: http.StatusBadGateway,
			Detail:     fmt.Sprintf("image task submission response could not be read; refusing to submit again: %v", readErr),
		}
	}

	taskID, parseErr := imageTaskIDFromSubmission(transport, body)
	if parseErr != nil {
		code := "image_task_submission_unknown"
		detail := "upstream may have accepted the image task but returned no usable task ID; refusing to submit again"
		if transport == dbmodel.EndpointTransportPipiImageTasks {
			detail = "upstream returned an image task recovery status without a usable task ID; refusing to submit again"
		}
		return nil, &mediaTaskNoRetryError{Code: code, StatusCode: http.StatusBadGateway, Detail: detail}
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
	taskCtx, cancelDeadline := context.WithTimeout(taskBaseCtx, imageTaskMaxWait)
	defer cancelDeadline()

	startedAt := time.Now()
	deadlineAt := startedAt.Add(imageTaskMaxWait)
	if deadline, ok := taskCtx.Deadline(); ok {
		deadlineAt = deadline
	}
	snapshot := dbmodel.RelayTaskDiagnostics{
		Transport:       transport,
		TaskID:          taskID,
		SubmissionState: "accepted",
		Status:          "queued",
		StartedAt:       startedAt.UnixMilli(),
		DeadlineAt:      deadlineAt.UnixMilli(),
	}
	notifyImageTaskSnapshot(onSnapshot, snapshot)

	pollClient := *httpClient
	pollClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	for {
		if err := taskCtx.Err(); err != nil {
			if clientCtx.Err() != nil {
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

		snapshot.PollCount++
		response, pollErr := fetchImageTask(taskCtx, &pollClient, channel, group, endpoint, key, taskID)
		if pollErr != nil {
			if clientCtx.Err() != nil {
				return nil, errClientDisconnected
			}
			if taskCtx.Err() != nil {
				continue
			}
			snapshot.Status = "query_failed"
			snapshot.LastObservedAt = time.Now().UnixMilli()
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			return nil, &mediaTaskNoRetryError{
				Code:       "image_task_recovery_failed",
				StatusCode: http.StatusBadGateway,
				Detail:     fmt.Sprintf("image task query failed; the original request was not resubmitted: %v", pollErr),
			}
		}

		status := strings.ToLower(strings.TrimSpace(response.Status))
		snapshot.Status = status
		snapshot.LastObservedAt = time.Now().UnixMilli()
		notifyImageTaskSnapshot(onSnapshot, snapshot)

		switch status {
		case "not_start", "submitted", "queued", "pending", "processing", "running", "in_progress", "generating":
			if err := waitForImageTask(taskCtx, imageTaskPollInterval); err != nil {
				continue
			}
		case "completed", "complete", "succeeded", "success", "done":
			result, err := normalizeOpenAIImageResult(response.Result)
			if err != nil {
				snapshot.Status = "invalid_result"
				snapshot.LastObservedAt = time.Now().UnixMilli()
				notifyImageTaskSnapshot(onSnapshot, snapshot)
				return nil, &mediaTaskNoRetryError{
					Code:       "image_task_invalid_result",
					StatusCode: http.StatusBadGateway,
					Detail:     fmt.Sprintf("image task completed but returned an unsupported result: %v", err),
				}
			}
			snapshot.Done = true
			snapshot.TerminalReported = true
			snapshot.LastObservedAt = time.Now().UnixMilli()
			notifyImageTaskSnapshot(onSnapshot, snapshot)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        http.StatusText(http.StatusOK),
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
			return nil, &mediaTaskNoRetryError{
				Code:       "image_task_failed",
				StatusCode: http.StatusBadGateway,
				Detail:     "image task failed: " + detail,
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

type imageTaskPollResult struct {
	Status string
	Result json.RawMessage
	Error  string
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
	}
	if !imageTaskIDPattern.MatchString(id) || len(id) > imageTaskIDMaxBytes {
		return "", errors.New("missing or invalid task ID")
	}
	return id, nil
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
	for attempt := 0; attempt < 3; attempt++ {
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
		safeCtx, safeErr := xurl.AssertSafeRequestWithPin(request)
		if safeErr != nil {
			cancel()
			return imageTaskPollResult{}, fmt.Errorf("task query URL is not allowed: %w", safeErr)
		}
		request = request.WithContext(safeCtx)
		response, requestErr := client.Do(request)
		if requestErr != nil {
			cancel()
			lastErr = fmt.Errorf("GET task result: %w", requestErr)
			if errors.Is(taskCtx.Err(), context.Canceled) || errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
				return imageTaskPollResult{}, taskCtx.Err()
			}
			if attempt < 2 {
				if err := waitForImageTask(taskCtx, time.Duration(attempt+1)*time.Second); err != nil {
					return imageTaskPollResult{}, err
				}
				continue
			}
			break
		}

		payload, bodyErr := readImageTaskBody(response.Body, imageTaskMaxResponseBytes)
		_ = response.Body.Close()
		cancel()
		if bodyErr != nil {
			return imageTaskPollResult{}, fmt.Errorf("read task result: %w", bodyErr)
		}
		if response.StatusCode != http.StatusOK {
			detail := truncateImageTaskDetail(string(payload), 2048)
			lastErr = fmt.Errorf("GET task result returned HTTP %d: %s", response.StatusCode, detail)
			if (response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooEarly ||
				response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500) && attempt < 2 {
				if err := waitForImageTask(taskCtx, time.Duration(attempt+1)*time.Second); err != nil {
					return imageTaskPollResult{}, err
				}
				continue
			}
			return imageTaskPollResult{}, lastErr
		}
		return parseImageTaskPollResult(endpoint.EffectiveTransport(), taskID, payload)
	}
	return imageTaskPollResult{}, lastErr
}

func imageTaskPollURL(endpoint *dbmodel.ChannelEndpoint, taskID string) (string, error) {
	if endpoint == nil || !imageTaskIDPattern.MatchString(taskID) {
		return "", errors.New("invalid image task endpoint or ID")
	}
	base, err := url.Parse(endpoint.URL)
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
	default:
		return "", errors.New("unsupported image task transport")
	}
	return u.String(), nil
}

func parseImageTaskPollResult(transport, taskID string, body []byte) (imageTaskPollResult, error) {
	if isOpenAIImageResult(body) {
		return imageTaskPollResult{Status: "completed", Result: body}, nil
	}
	var direct imageTaskRecord
	if err := json.Unmarshal(body, &direct); err != nil {
		return imageTaskPollResult{}, fmt.Errorf("invalid task result JSON: %w", err)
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
	if len(result) == 0 || string(result) == "null" {
		result = record.Output
	}
	if len(result) == 0 || string(result) == "null" {
		result = record.Data
	}
	if status == "" && isOpenAIImageResult(result) {
		status = "completed"
	}
	detail := firstNonEmpty(record.FailReason, imageTaskErrorText(record.Error), imageTaskErrorText(record.Detail))
	if len(detail) > 2048 {
		detail = detail[:2048]
	}
	return imageTaskPollResult{Status: status, Result: result, Error: strings.Trim(detail, `"`)}, nil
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
