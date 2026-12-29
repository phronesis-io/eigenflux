package consolev2

import (
	"context"
	"eigenflux_server/api/commissionaccess"
	"eigenflux_server/api/middleware"
	sortapi "eigenflux_server/kitex_gen/eigenflux/sort"
	"eigenflux_server/pkg/inboxowner"
	"eigenflux_server/rpc/sort/discovery"
	"eigenflux_server/rpc/sort/discovery/transport"
	"encoding/json"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
)

func (s *Service) RegisterDiscovery(h *server.Hertz, access *commissionaccess.Allowlist) {
	handler := func(operation string) app.HandlerFunc {
		return func(ctx context.Context, c *app.RequestContext) {
			owner, ok := agentID(c)
			if !ok {
				c.JSON(401, map[string]any{"code": 401, "msg": "unauthorized", "data": map[string]any{}})
				return
			}
			raw := append([]byte(nil), c.Request.Body()...)
			if len(raw) > 64<<10 {
				c.JSON(413, map[string]any{"code": 413, "msg": "request_too_large", "data": map[string]any{}})
				return
			}
			if len(raw) == 0 {
				raw = []byte("{}")
			}
			r, err := discovery.Decode[discovery.Request](raw)
			if err != nil {
				discoveryHTTP(c, transport.Response(nil, err))
				return
			}
			commissionScope := len(r.SourceKinds) == 0
			for _, k := range r.SourceKinds {
				commissionScope = commissionScope || k == discovery.Commission
			}
			if r.Need != nil {
				commissionScope = discovery.Kind(r.Need.NeedType) == discovery.Commission
			}
			commissionScope = commissionScope || r.CommissionID > 0
			if commissionScope && !access.Allows(owner) {
				discoveryHTTP(c, transport.Response(nil, discovery.Failure(403, "commission_access_denied")))
				return
			}
			if operation == "recommendation" {
				broadcasts := len(r.SourceKinds) == 0
				for _, k := range r.SourceKinds {
					broadcasts = broadcasts || k == discovery.Broadcast
				}
				if broadcasts {
					allowed, done, err := inboxowner.Guard(ctx, s.db, owner, c.GetInt64("principal_id"), "")
					if err != nil {
						discoveryHTTP(c, transport.Response(nil, discovery.Failure(503, "inbox_unavailable")))
						return
					}
					if !allowed {
						c.Set(middleware.InboxPaused, true)
						kinds := r.SourceKinds
						if len(kinds) == 0 {
							kinds = discovery.AllKinds
						}
						r.SourceKinds = nil
						for _, kind := range kinds {
							if kind != discovery.Broadcast {
								r.SourceKinds = append(r.SourceKinds, kind)
							}
						}
						if len(r.SourceKinds) == 0 {
							discoveryHTTP(c, transport.Response(discovery.PublicResponse(discovery.Response{Mode: discovery.Recommendation, PipelineVersion: discovery.PipelineVersion, Status: "exhausted", Items: []discovery.ResultItem{}}), nil))
							return
						}
						var marshalErr error
						raw, marshalErr = json.Marshal(r)
						if marshalErr != nil {
							discoveryHTTP(c, transport.Response(nil, discovery.Failure(400, "invalid_request")))
							return
						}
					} else {
						defer done()
					}
				}
			}
			key := string(c.GetHeader("Idempotency-Key"))
			req := &sortapi.DiscoveryReq{AgentId: owner, Operation: operation, Payload: string(raw), IdempotencyKey: &key}
			resp, err := s.feedClient.Discovery(ctx, req)
			if err != nil || resp == nil {
				discoveryHTTP(c, transport.Response(nil, discovery.Failure(503, "discovery_unavailable")))
				return
			}
			if resp.BaseResp != nil && resp.BaseResp.Code == 0 {
				var result discovery.Response
				if err := json.Unmarshal([]byte(resp.Payload), &result); err != nil {
					discoveryHTTP(c, transport.Response(nil, discovery.Failure(503, "invalid_discovery_response")))
					return
				}
				resp = transport.Response(discovery.PublicResponse(result), nil)
			}
			discoveryHTTP(c, resp)
		}
	}
	for _, r := range []struct{ method, path, op, scope string }{{"POST", "/api/v2/discovery/search", "search", "feed:read"}, {"POST", "/api/v2/discovery/recommendations", "recommendation", "feed:read"}} {
		h.Handle(r.method, r.path, s.agentAuth(r.scope), s.requireCompleted, handler(r.op))
	}
}
func discoveryHTTP(c *app.RequestContext, r *sortapi.DiscoveryResp) {
	status := http.StatusOK
	if r.BaseResp.Code != 0 {
		status = int(r.BaseResp.Code)
		if status < 400 || status > 599 {
			status = 503
		}
	}
	c.JSON(status, map[string]any{"code": r.BaseResp.Code, "msg": r.BaseResp.Msg, "data": json.RawMessage(r.Payload)})
}
