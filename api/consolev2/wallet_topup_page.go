package consolev2

import (
	"context"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
)

// RegisterWalletTopupPage returns the configured browser entry without creating a payment.
func (s *Service) RegisterWalletTopupPage(h *server.Hertz, access app.HandlerFunc) {
	h.GET("/api/v2/wallet/topup-page", s.agentAuth("context:read"), s.requireCompleted, access, s.walletTopupPage)
}

func (s *Service) walletTopupPage(_ context.Context, c *app.RequestContext) {
	reply(c, http.StatusOK, map[string]string{"topup_url": s.publicURL + "/dashboard/earnings/topup"})
}
