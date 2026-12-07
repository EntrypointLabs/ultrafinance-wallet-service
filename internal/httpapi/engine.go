// Builds the gin web server with the steps every request passes through: request id, crash recovery, request
// logging, compression of large replies and browser origin rules. Also defines the two per-request limits:
// Timeout puts a deadline on the request and answers with a JSON 504 if nothing was sent by then, and
// BodyLimit caps how many bytes of the request body may be read.

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// These are the probe URLs: health and ready ping the database, live answers while the process runs.
const (
	HealthPath = "/healthz"
	ReadyPath  = "/readyz"
	LivePath   = "/livez"
)

// DocsTitle is the heading shown on the API reference page.
const DocsTitle = "UltraFinance Wallet Service API"

// EngineConfig holds the trusted proxy list, compression size and browser origins for the web server.
type EngineConfig struct {
	TrustedProxies []string
	GzipThreshold  int
	CORS           middleware.CORSConfig
}

// NewEngine creates the web server with request IDs, crash recovery, request logging, compression and CORS.
func NewEngine(log *zap.Logger, cfg EngineConfig) (*gin.Engine, error) {
	e := gin.New()
	e.RedirectTrailingSlash = false
	e.HandleMethodNotAllowed = true
	if err := e.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, fmt.Errorf("httpapi: trusted proxies: %w", err)
	}
	e.Use(
		middleware.RequestID(),
		middleware.Recovery(log),
		middleware.RequestLoggerWithHealthPaths(log, HealthPath, ReadyPath, LivePath),
		middleware.Gzip(cfg.GzipThreshold),
		middleware.CORS(cfg.CORS),
	)
	return e, nil
}

// Timeout stops a request after the given time and replies with a timeout error if nothing was sent yet.
func Timeout(d time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && !c.Writer.Written() {
			httperror.Write(c, httperror.New(http.StatusGatewayTimeout, "timeout", "request timed out"))
		}
	}
}

// BodyLimit rejects request bodies larger than the given number of bytes.
func BodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		c.Next()
	}
}
