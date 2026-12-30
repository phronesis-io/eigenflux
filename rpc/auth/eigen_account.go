package main

import (
	"context"
	"errors"

	"eigenflux_server/kitex_gen/eigenflux/auth"
	"eigenflux_server/kitex_gen/eigenflux/base"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/eigenaccount"
)

func (s *AuthServiceImpl) ResolveEigenAccount(ctx context.Context, r *auth.ResolveEigenAccountReq) (*auth.ResolveEigenAccountResp, error) {
	out := &auth.ResolveEigenAccountResp{BaseResp: &base.BaseResp{}}
	if r == nil || r.AgentId <= 0 {
		out.BaseResp.Code = 400
		return out, nil
	}
	a, err := eigenaccount.Resolve(db.DB.WithContext(ctx), r.AgentId)
	if err != nil || a.ClaimRequired {
		out.BaseResp.Code = 503
		if a.ClaimRequired || errors.Is(err, eigenaccount.ErrDenied) {
			out.BaseResp.Code = 403
		}
		out.BaseResp.Msg = "payment identity unavailable"
		return out, nil
	}
	if a.Shared {
		out.LegacyAgents, err = eigenaccount.LegacyAgents(db.DB.WithContext(ctx), a.ID)
		if err != nil {
			out.BaseResp.Code = 503
			return out, nil
		}
	}
	out.EigenAccountId = &a.ID
	out.AccountVersion = &a.Version
	out.Shared = &a.Shared
	return out, nil
}

// The optional fields are hints for existing clients. Money writes must check
// the authoritative status separately. Account outages cannot block income.
func paymentIdentity(ctx context.Context, agent int64) (*string, *int64) {
	a, err := eigenaccount.Lookup(db.DB.WithContext(ctx), agent)
	if err != nil || a.ID == "" || a.ClaimRequired {
		return nil, nil
	}
	return &a.ID, &a.Version
}
