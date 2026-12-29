package middleware

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
)

func newStaticTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(StaticEmbed("/", fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>shell</html>")},
		"app.js":     &fstest.MapFile{Data: []byte("console.log('app')")},
	}))
	router.GET("/api/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return router
}

func TestStaticEmbedSetsETagAndReturnsNotModified(t *testing.T) {
	router := newStaticTestRouter()

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want %d", first.Code, http.StatusOK)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("first response did not include ETag")
	}
	if got := first.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}

	second := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	request.Header.Set("If-None-Match", etag)
	router.ServeHTTP(second, request)
	if second.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want %d", second.Code, http.StatusNotModified)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("conditional body length = %d, want 0", second.Body.Len())
	}
	if got := second.Header().Get("ETag"); got != etag {
		t.Fatalf("conditional ETag = %q, want %q", got, etag)
	}
}

func TestStaticEmbedHTMLFallbackUsesETag(t *testing.T) {
	router := newStaticTestRouter()

	first := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	request.Header.Set("Accept", "text/html")
	router.ServeHTTP(first, request)
	if first.Code != http.StatusOK {
		t.Fatalf("fallback status = %d, want %d", first.Code, http.StatusOK)
	}
	if got := first.Body.String(); got != "<html>shell</html>" {
		t.Fatalf("fallback body = %q", got)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("fallback response did not include ETag")
	}
	if got := first.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("fallback Cache-Control = %q", got)
	}

	second := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("If-None-Match", etag)
	router.ServeHTTP(second, request)
	if second.Code != http.StatusNotModified {
		t.Fatalf("conditional fallback status = %d, want %d", second.Code, http.StatusNotModified)
	}
}

func TestStaticMiddlewareLeavesAPIRequestsToRouter(t *testing.T) {
	router := newStaticTestRouter()

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("API status = %d, want %d", response.Code, http.StatusOK)
	}
	if response.Header().Get("ETag") != "" {
		t.Fatal("API response unexpectedly received static ETag")
	}
}

var _ fs.FS = fstest.MapFS{}
