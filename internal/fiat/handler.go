// The webhook endpoint for fiat providers. The provider named in the URL checks the request's signature and
// parses it; an unknown provider or a bad signature is refused before anything is written. The parent mounts
// Webhook at a public path, since providers sign their requests instead of sending our tokens.

package fiat

import (
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// Webhook returns the handler for POST .../fiat/:provider: it verifies, parses and applies one event.
// @Summary Fiat provider webhook
// @Description Signed by the provider named in the URL; an unknown provider or a bad signature is refused before anything is written. Replays of the same event change nothing.
// @Tags webhooks
// @Accept json
// @Param provider path string true "Fiat provider name"
// @Success 204
// @Failure 401 {object} httperror.Response "Signature or body rejected"
// @Failure 404 {object} httperror.Response "Unknown provider"
// @Router /webhooks/fiat/{provider} [post]
func (s *Service) Webhook(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		name := c.Param("provider")
		p, ok := s.provider[name]
		if !ok {
			httperror.Write(c, httperror.NotFound("unknown provider"))
			return
		}
		ev, err := p.ParseWebhook(c.Request)
		if err != nil {
			httperror.Handle(c, httperror.Unauthorized("webhook signature or body rejected").Wrap(err), log)
			return
		}
		if err := s.Apply(c.Request.Context(), name, ev); err != nil {
			httperror.Handle(c, err, log)
			return
		}
		c.Status(http.StatusNoContent)
	}
}
