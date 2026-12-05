package api

import (
	"context"
	"crypto/subtle"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/domain"
)

// STRMRelay resolves the fixed URLs written into exported .strm files.
type STRMRelay interface {
	StreamURL(ctx context.Context, fileID, userAgent string) (string, error)
	Probe(ctx context.Context, fileID, address string, headers http.Header) (*http.Response, error)
	MPVTargets(ctx context.Context, fileID, provider string, local bool, base, token, userAgent string) (videoURL, relayURL string)
}

// strmStreamHandler redirects media servers to a valid 115 stream URL.
// HEAD requests are answered from the CDN so clients can probe the stream
// without following the redirect.
func strmStreamHandler(relay STRMRelay, token string, gate AccessGate) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[struct {
			FileID string `uri:"fileID" binding:"required,max=128"`
		}](c)
		if !ok {
			return
		}
		if !strmAuthorized(c, token, gate) {
			c.Error(domain.E(domain.KindUnauthorized, "无效的播放令牌", nil))
			return
		}
		streamURL, err := relay.StreamURL(c.Request.Context(), uri.FileID, c.Request.UserAgent())
		if err != nil {
			c.Error(err)
			return
		}
		if c.Request.Method == http.MethodHead {
			response, err := relay.Probe(c.Request.Context(), uri.FileID, streamURL, c.Request.Header)
			if err == nil && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone) {
				// Probe evicted the stale cached direct URL; resolve and re-probe once.
				freshURL, refreshErr := relay.StreamURL(c.Request.Context(), uri.FileID, c.Request.UserAgent())
				if refreshErr != nil {
					response.Body.Close()
					c.Error(refreshErr)
					return
				}
				if freshURL != "" && freshURL != streamURL {
					response.Body.Close()
					streamURL = freshURL
					response, err = relay.Probe(c.Request.Context(), uri.FileID, streamURL, c.Request.Header)
				}
			}
			if err == nil && response != nil {
				defer response.Body.Close()
				for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
					if value := response.Header.Get(name); value != "" {
						c.Header(name, value)
					}
				}
				if c.Writer.Header().Get("Content-Type") == "" || c.Writer.Header().Get("Content-Type") == "application/octet-stream" {
					c.Header("Content-Type", "video/mp4")
				}
				c.Status(response.StatusCode)
				return
			}
		}
		c.Redirect(http.StatusFound, streamURL)
	}
}

// Media servers cannot sign in, so the configured STRM token authorizes a
// request on its own. A signed-in session is accepted as well; without a
// token or access password the relay is open.
func strmAuthorized(c *gin.Context, token string, gate AccessGate) bool {
	if token != "" && subtle.ConstantTimeCompare([]byte(c.Query("token")), []byte(token)) == 1 {
		return true
	}
	if gate.Enabled() {
		session := extractToken(c)
		if session == "" {
			return false
		}
		err := gate.VerifyToken(session)
		return err == nil
	}
	return token == ""
}
