package consolev2

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

const hqLoginPurpose = "hq_login"

type hqEmailRequest struct {
	Action        string `json:"action"`
	Issuer        string `json:"issuer"`
	Email         string `json:"email"`
	Platform      string `json:"platform"`
	CodeChallenge string `json:"code_challenge"`
	ClientIP      string `json:"client_ip,omitempty"`
	ChallengeID   string `json:"challenge_id,omitempty"`
	OTP           string `json:"otp,omitempty"`
}

func (r hqEmailRequest) valid() bool {
	switch r.Platform {
	case "macos", "ios", "android", "windows":
	default:
		return false
	}
	if len(r.CodeChallenge) != 43 {
		return false
	}
	if raw, err := base64.RawURLEncoding.Strict().DecodeString(r.CodeChallenge); err != nil || len(raw) != 32 {
		return false
	}
	switch r.Action {
	case "challenge":
		ip, err := netip.ParseAddr(r.ClientIP)
		return err == nil && ip.Zone() == "" && ip.String() == r.ClientIP && r.ChallengeID == "" && r.OTP == ""
	case "verify":
		return r.ClientIP == "" && len(r.ChallengeID) > 0 && len(r.ChallengeID) <= 256 &&
			len(r.OTP) == 6 && strings.Trim(r.OTP, "0123456789") == ""
	}
	return false
}

func (r hqEmailRequest) tag(pepper, id string) string {
	return keyedHash(pepper, strings.Join([]string{hqLoginPurpose, r.Issuer, r.Platform, r.CodeChallenge, id}, "\x00"))
}

// This endpoint attests only mailbox control. HQ owns the PKCE verifier,
// identity mapping and session issuance. There is no Agent or Console session.
func (s *Service) hqEmailLogin(ctx context.Context, c *app.RequestContext) {
	if !s.hq.authenticate(c) {
		return
	}
	var r hqEmailRequest
	if decodeBody(c, &r) != nil || !json.Valid(c.Request.Body()) || r.Issuer != s.hq.issuer || !r.valid() {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "HQ_INVALID_REQUEST"})
		return
	}
	email, err := normalizeV2Email(r.Email)
	if err != nil {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "HQ_INVALID_REQUEST"})
		return
	}
	r.Email = email
	if r.Action == "verify" {
		err = s.verifyHQEmail(ctx, r)
		if err == nil {
			c.JSON(http.StatusOK, map[string]any{"verified": true, "email": email})
			return
		}
	} else {
		var job emailJob
		var expiry int64
		job, expiry, err = s.startHQEmail(ctx, r)
		if err == nil {
			c.JSON(http.StatusOK, map[string]any{
				"accepted": true, "expires_at": expiry,
				"challenge_id": job.challengeID + "." + r.tag(s.otpPepper, job.challengeID),
			})
			return
		}
	}
	switch {
	case errors.Is(err, errUnauthorized):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "INVALID_GRANT"})
	case errors.Is(err, errRateLimited):
		c.JSON(http.StatusTooManyRequests, map[string]string{"error": "EMAIL_RATE_LIMITED"})
	default:
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "EMAIL_DELIVERY_UNAVAILABLE"})
	}
}

func (s *Service) startHQEmail(ctx context.Context, r hqEmailRequest) (emailJob, int64, error) {
	if s.emailQueue == nil {
		return emailJob{}, 0, errHQUnavailable
	}
	bucket := keyedHash(s.otpPepper, r.ClientIP)
	checked, err := s.preflightEmailChallengeRate(ctx, r.Email, bucket, nil)
	if err != nil {
		return emailJob{}, 0, err
	}
	var job emailJob
	var expiry int64
	err = s.authenticationDB(ctx).Transaction(func(tx *gorm.DB) error {
		var insertErr error
		job, expiry, insertErr = s.insertEmailChallenge(tx, r.Email, hqLoginPurpose, nil, nil, bucket, time.Now().UnixMilli(), checked)
		return insertErr
	})
	// The delivery worker may need to revoke the committed row immediately.
	if err == nil && !s.enqueueEmail(ctx, job) {
		return emailJob{}, 0, errHQUnavailable
	}
	return job, expiry, err
}

func (s *Service) verifyHQEmail(ctx context.Context, r hqEmailRequest) error {
	id, tag, ok := strings.Cut(r.ChallengeID, ".")
	if !ok || subtle.ConstantTimeCompare([]byte(tag), []byte(r.tag(s.otpPepper, id))) != 1 {
		return errUnauthorized
	}
	var consumed bool
	err := s.authenticationDB(ctx).Transaction(func(tx *gorm.DB) error {
		req := verifyEmailRequest{ChallengeID: id, OTP: r.OTP}
		_, valid, err := s.lockAndCheckEmailChallenge(tx, req, r.Email, hqLoginPurpose, nil, nil, time.Now().UnixMilli())
		if err != nil || !valid {
			// Wrong guesses must commit their attempt counter before rejection.
			return err
		}
		now := time.Now().UnixMilli()
		update := tx.Exec(`UPDATE v2_email_challenges SET status='consumed', consumed_at=?
			WHERE challenge_id=? AND status='pending' AND expires_at>?`, now, id, now)
		consumed = update.RowsAffected == 1
		return update.Error
	})
	if err == nil && !consumed {
		return errUnauthorized
	}
	return err
}
