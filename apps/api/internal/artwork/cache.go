package artwork

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	responseCacheTTL    = 24 * time.Hour
	notFoundCacheTTL    = time.Hour
	responseCacheLimit  = 512
	maxCachedBodyLength = 1 << 20
)

type cachedResponse struct {
	status    int
	header    http.Header
	body      []byte
	expiresAt time.Time
	createdAt time.Time
}

var publicResponses = struct {
	sync.Mutex
	entries map[string]cachedResponse
}{entries: make(map[string]cachedResponse)}

type responseCapture struct {
	gin.ResponseWriter
	body []byte
}

func (w *responseCapture) Write(body []byte) (int, error) {
	n, err := w.ResponseWriter.Write(body)
	w.body = append(w.body, body[:n]...)
	return n, err
}

func (w *responseCapture) WriteString(body string) (int, error) {
	return w.Write([]byte(body))
}

// cachePublicGETs keeps public API reads in the Heroku process for a short
// period so repeated requests do not reconnect to or query Neon.
func cachePublicGETs() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet {
			c.Next()
			return
		}

		key := publicResponseKey(c)
		now := time.Now()
		if entry, ok := getPublicResponse(key, now); ok {
			copyHeader(c.Writer.Header(), entry.header)
			c.Writer.WriteHeader(entry.status)
			_, _ = c.Writer.Write(entry.body)
			c.Abort()
			return
		}

		c.Writer.Header().Set("Cache-Control", "public, max-age=3600, s-maxage=86400")
		capture := &responseCapture{ResponseWriter: c.Writer}
		c.Writer = capture
		c.Next()

		status := capture.Status()
		if (status != http.StatusOK && status != http.StatusNotFound) || len(capture.body) > maxCachedBodyLength {
			return
		}

		ttl := responseCacheTTL
		if status == http.StatusNotFound {
			ttl = notFoundCacheTTL
		}

		storePublicResponse(key, cachedResponse{
			status:    status,
			header:    capture.Header().Clone(),
			body:      append([]byte(nil), capture.body...),
			expiresAt: now.Add(ttl),
			createdAt: now,
		})
	}
}

func publicResponseKey(c *gin.Context) string {
	var key strings.Builder
	key.WriteString(c.Request.Method)
	key.WriteByte(':')
	key.WriteString(c.FullPath())
	for _, param := range c.Params {
		key.WriteByte(':')
		key.WriteString(param.Key)
		key.WriteByte('=')
		key.WriteString(param.Value)
	}

	if c.FullPath() == "/v0/api/artworks" {
		query := c.Request.URL.Query()
		canonical := make(url.Values)
		for _, name := range []string{"page", "pageSize", "sort", "from", "to", "objectType", "medium", "culture", "q"} {
			if values, ok := query[name]; ok && len(values) > 0 {
				canonical.Set(name, values[0])
			}
		}
		if encoded := canonical.Encode(); encoded != "" {
			key.WriteByte('?')
			key.WriteString(encoded)
		}
	}

	return key.String()
}

func getPublicResponse(key string, now time.Time) (cachedResponse, bool) {
	publicResponses.Lock()
	defer publicResponses.Unlock()

	entry, ok := publicResponses.entries[key]
	if !ok {
		return cachedResponse{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(publicResponses.entries, key)
		return cachedResponse{}, false
	}
	return entry, true
}

func storePublicResponse(key string, entry cachedResponse) {
	publicResponses.Lock()
	defer publicResponses.Unlock()

	if len(publicResponses.entries) >= responseCacheLimit {
		oldestKey := ""
		var oldest time.Time
		for candidateKey, candidate := range publicResponses.entries {
			if oldestKey == "" || candidate.createdAt.Before(oldest) {
				oldestKey = candidateKey
				oldest = candidate.createdAt
			}
		}
		delete(publicResponses.entries, oldestKey)
	}
	publicResponses.entries[key] = entry
}

func copyHeader(destination, source http.Header) {
	for name, values := range source {
		destination.Del(name)
		for _, value := range values {
			destination.Add(name, value)
		}
	}
}
