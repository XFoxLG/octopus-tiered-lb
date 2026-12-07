package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestFetchImageModelsFromDraftHandler(t *testing.T) {
	t.Setenv("OCTOPUS_DEV_MOCK_SUCCESS", "false")
	xurl.SetSSRFAllowPrivateForTest(true)
	defer xurl.SetSSRFAllowPrivateForTest(false)
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"openai catalog", `{"data":[{"id":"gpt-image-2"},{"id":"gpt-image-2.5"}]}`, http.StatusOK},
		{"html error", `<html>upstream unavailable</html>`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
					t.Errorf("catalog requested %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer fixture-image-key" {
					t.Error("catalog authentication missing")
				}
				fmt.Fprint(w, tc.body)
			}))
			defer upstream.Close()
			payload := fmt.Sprintf(`{"connection_config":{"version":3,"selection":"configured","endpoints":[{"id":"images","protocol":"image_generation","url":%q,"url_mode":"base","auth":"default"}],"catalog":{"format":"openai","endpoint_id":"images"}},"keys":[{"enabled":true,"channel_key":"fixture-image-key"}],"proxy_mode":"direct"}`, upstream.URL)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/fetch-model", strings.NewReader(payload))
			ctx.Request.Header.Set("Content-Type", "application/json")
			fetchModel(ctx)
			if recorder.Code != tc.status || calls != 1 {
				t.Fatalf("status=%d calls=%d response=%s", recorder.Code, calls, recorder.Body.String())
			}
			if tc.status == http.StatusOK {
				var response struct {
					Data []string `json:"data"`
				}
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(response.Data, []string{"gpt-image-2", "gpt-image-2.5"}) {
					t.Fatalf("model catalog=%v", response.Data)
				}
			} else if strings.Contains(recorder.Body.String(), `"data":[]`) {
				t.Fatal("catalog error reported as an empty successful list")
			}
		})
	}
}
