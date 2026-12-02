package tradebff

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

func approvalPath(c *app.RequestContext) string {
	id := c.Param("approval_id")
	if id != strings.TrimSpace(id) || !positiveDecimal(id) {
		replyError(c, http.StatusBadRequest, "INVALID_APPROVAL_ID", "批准单编号无效")
		return ""
	}
	return "/api/v1/wallet/api-approvals/" + id
}

func (s *Service) APIApproval(ctx context.Context, c *app.RequestContext) {
	if path := approvalPath(c); path != "" {
		s.proxy(ctx, c, "wallet:read", "wallet.api_approval.read", http.MethodGet, path, nil, nil, false)
	}
}

func (s *Service) ConfirmAPIApproval(ctx context.Context, c *app.RequestContext) {
	s.updateAPIApproval(ctx, c, "confirm")
}

func (s *Service) CancelAPIApproval(ctx context.Context, c *app.RequestContext) {
	s.updateAPIApproval(ctx, c, "cancel")
}

func (s *Service) updateAPIApproval(ctx context.Context, c *app.RequestContext, action string) {
	path := approvalPath(c)
	if path == "" {
		return
	}
	var request struct {
		ApprovalID string `json:"approval_id"`
	}
	if !decodeMutationBody(c, &request, "") || request.ApprovalID != c.Param("approval_id") {
		replyError(c, http.StatusBadRequest, "INVALID_APPROVAL_ID", "批准单编号必须与当前页面一致")
		return
	}
	// The delegated operation binds the action; the signed body binds its target.
	body, _ := json.Marshal(request)
	s.proxy(ctx, c, "wallet:manage", "wallet.api_approval."+action, http.MethodPost, path+"/"+action, nil, body, true)
}
