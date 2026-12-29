package middleware

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

func StaticEmbed(urlPrefix string, embedFS fs.FS) gin.HandlerFunc {
	fs := http.FS(embedFS)
	return static(urlPrefix, fs)
}

func StaticLocal(urlPrefix string, localPath string) gin.HandlerFunc {
	fs := http.Dir(localPath)
	return static(urlPrefix, fs)
}

type staticETagCache struct {
	mu     sync.Mutex
	values map[string]string
}

func static(urlPrefix string, fileSystem http.FileSystem) gin.HandlerFunc {
	fileserver := http.FileServer(fileSystem)
	if urlPrefix != "" && urlPrefix != "/" {
		fileserver = http.StripPrefix(urlPrefix, fileserver)
	}
	cache := &staticETagCache{values: make(map[string]string)}
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.Next()
			return
		}
		if strings.HasPrefix(c.Request.URL.Path, "/api") || strings.HasPrefix(c.Request.URL.Path, "/v1") {
			c.Next()
			return
		}

		requestPath := c.Request.URL.Path
		if requestPath == "" {
			requestPath = "/"
		}
		if file, err := fileSystem.Open(requestPath); err == nil {
			info, statErr := file.Stat()
			_ = file.Close()
			if statErr == nil && !info.IsDir() {
				setStaticCacheControl(c, requestPath)
				if etag, ok := staticETag(fileSystem, requestPath, info, cache); ok {
					c.Header("ETag", etag)
					if matchesETag(c.GetHeader("If-None-Match"), etag) {
						c.Status(http.StatusNotModified)
						c.Abort()
						return
					}
				}
			}
			fileserver.ServeHTTP(c.Writer, c.Request)
			c.Abort()
			return
		}

		acceptsHTML := strings.Contains(c.GetHeader("Accept"), "text/html")
		hasExtension := path.Ext(requestPath) != ""
		if !acceptsHTML && hasExtension {
			c.Next()
			return
		}

		indexFile, err := fileSystem.Open("/index.html")
		if err != nil {
			indexFile, err = fileSystem.Open("index.html")
			if err != nil {
				c.Next()
				return
			}
		}
		info, statErr := indexFile.Stat()
		_ = indexFile.Close()
		if statErr == nil && !info.IsDir() {
			c.Header("Cache-Control", "no-cache")
			if etag, ok := staticETag(fileSystem, "/index.html", info, cache); ok {
				c.Header("ETag", etag)
				if matchesETag(c.GetHeader("If-None-Match"), etag) {
					c.Status(http.StatusNotModified)
					c.Abort()
					return
				}
			}
		}

		c.Request.URL.Path = "/"
		fileserver.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}
}

func setStaticCacheControl(c *gin.Context, requestPath string) {
	switch {
	case requestPath == "/sw.js":
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
	case requestPath == "/" || path.Ext(requestPath) == ".html":
		c.Header("Cache-Control", "no-cache")
	default:
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	}
}

func staticETag(fileSystem http.FileSystem, requestPath string, info fs.FileInfo, cache *staticETagCache) (string, bool) {
	cacheKey := requestPath + "\x00" + strconv.FormatInt(info.Size(), 10) + "\x00" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	cache.mu.Lock()
	if etag, ok := cache.values[cacheKey]; ok {
		cache.mu.Unlock()
		return etag, true
	}
	cache.mu.Unlock()

	var etag string
	if !info.ModTime().IsZero() {
		etag = fmt.Sprintf("W/\"%d-%x\"", info.Size(), info.ModTime().UnixNano())
	} else {
		file, err := fileSystem.Open(requestPath)
		if err != nil {
			return "", false
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		_ = file.Close()
		if copyErr != nil {
			return "", false
		}
		etag = "\"" + hex.EncodeToString(hash.Sum(nil)) + "\""
	}

	cache.mu.Lock()
	cache.values[cacheKey] = etag
	cache.mu.Unlock()
	return etag, true
}

func matchesETag(header string, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == etag || strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}
