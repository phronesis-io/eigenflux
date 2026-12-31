package consolev2

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/inboxowner"
	"eigenflux_server/pkg/logger"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const hqChannel = "hq_network"

var errHQVerification = errors.New("HQ proof required")
var errHQUnavailable = errors.New("HQ session unavailable")

type hqNetwork struct {
	secret, issuer, sessionURL string
	create                     bool
	childLimit                 int
}

func (h hqNetwork) valid() bool {
	u, err := url.Parse(h.sessionURL)
	return len(h.secret) >= 32 && h.issuer != "" && err == nil && u.Hostname() != "" && u.User == nil &&
		u.Path == "/internal/hq/session" && u.RawQuery == "" && u.Fragment == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()))
}

type hqProof struct {
	Issuer            string `json:"issuer"`
	User              string `json:"hq_user_id"`
	Session           string `json:"session_id"`
	Key               string `json:"identity_key"`
	Expires           int64  `json:"expires_at"`
	Verified          int64  `json:"verified_at"`
	OTPVerified       int64  `json:"otp_verified_at"`
	GoogleSubjectOnly bool   `json:"google_subject_only,omitempty"`
	NonceHash         string `json:"nonce_hash,omitempty"`
}

// Only the authenticated HQ service can attest a Google subject. A zero
// timestamp alone is not a proof, and a subject cannot verify a mailbox.
func (p hqProof) validForEnrollment(now int64) bool {
	if p.Expires <= now {
		return false
	}
	if p.GoogleSubjectOnly {
		return p.Verified == 0 && p.OTPVerified == 0
	}
	return p.Verified > 0 && p.Verified <= now+30000
}

type hqRequest struct {
	hqProof
	Action          string   `json:"action"`
	ProcessedIDs    []string `json:"processed_ids,omitempty"`
	ConsumerVersion *int64   `json:"consumer_version,omitempty"`
	AgentIDs        []string `json:"agent_ids,omitempty"`
	Email           string   `json:"email"`
	Agent           string   `json:"agent_id"`
	PublicKey       string   `json:"public_key"`
	RequestID       string   `json:"request_id"`
	TicketHash      string   `json:"ticket_hash"`
	Create          bool     `json:"create"`
	Challenge       string   `json:"challenge_id"`
	OTP             string   `json:"otp"`
}

func hqUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil && s == u.String()
}

// The callback is pinned to deployment configuration, never to an issuer supplied by a request.
func (h hqNetwork) check(ctx context.Context, p hqProof) (string, error) {
	if h.secret == "" || p.Issuer != h.issuer {
		return "", errUnauthorized
	}
	data, _ := json.Marshal(map[string]string{"issuer": p.Issuer, "hq_user_id": p.User, "session_id": p.Session})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.sessionURL, bytes.NewReader(data))
	if err != nil {
		return "", errHQUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.secret)
	// An older gateway cannot safely redeem grants without an email proof.
	req.Header.Set("X-HQ-Google-Subject-Only", "1")
	client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", errHQUnavailable
	}
	defer resp.Body.Close()
	var result struct {
		Active            bool
		Email             string
		GoogleSubjectOnly bool `json:"google_subject_only"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result) != nil {
		return "", errHQUnavailable
	}
	email, err := normalizeV2Email(result.Email)
	if !result.Active || err != nil || (result.GoogleSubjectOnly && p.Verified > 0) {
		return "", errUnauthorized
	}
	return email, nil
}

func (h hqNetwork) authenticate(c *app.RequestContext) bool {
	c.Header("Cache-Control", "private, no-store")
	if h.secret == "" || subtle.ConstantTimeCompare(c.GetHeader("Authorization"), []byte("Bearer "+h.secret)) != 1 {
		c.Status(http.StatusNotFound)
		return false
	}
	return true
}

func (s *Service) hqNetwork(ctx context.Context, c *app.RequestContext) {
	if !s.hq.authenticate(c) {
		return
	}
	var r hqRequest
	if decodeBody(c, &r) != nil || r.Issuer != s.hq.issuer || !hqUUID(r.User) || !hqUUID(r.Session) {
		c.JSON(400, map[string]string{"error": "HQ_INVALID_REQUEST"})
		return
	}
	// Neither batch read can issue credentials. Identity UUIDs are private
	// to the owner and require a live HQ session.
	if r.Action == "harnesses" || r.Action == "bot_identities" {
		ids, ok := hqBatchIDs(r.AgentIDs)
		if !ok {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "HQ_INVALID_REQUEST"})
			return
		}
		if r.Action == "bot_identities" {
			s.hqBotIdentities(ctx, c, r.hqProof, ids)
		} else {
			s.hqHarnesses(ctx, c, ids)
		}
		return
	}
	if r.AgentIDs != nil {
		c.JSON(400, map[string]string{"error": "HQ_INVALID_REQUEST"})
		return
	}
	out := map[string]any{"state": "ok"}
	now := time.Now().UnixMilli()
	err := s.authenticationDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "hq:"+r.User).Error; err != nil {
			return err
		}
		switch r.Action {
		case "revoke":
			return revokeHQ(tx, r, "", now)
		case "delete_check":
			var used bool
			if err := tx.Raw(`SELECT EXISTS(SELECT FROM agent_ownerships WHERE issuer=? AND hq_user_id=?)
                OR EXISTS(SELECT FROM agent_bootstrap_grants WHERE hq_context IS NOT NULL AND hq_context->>'hq_user_id'=? AND status='issued' AND expires_at>?)`, r.Issuer, r.User, r.User, now).Scan(&used).Error; err != nil {
				return err
			}
			if used {
				return errConflict
			}
			return nil
		}
		if r.Expires <= now {
			return errHQVerification
		}
		email, err := normalizeV2Email(r.Email)
		if err != nil {
			return errHQVerification
		}
		r.Email = email
		if r.Action == "challenge" || r.Action == "verify" {
			return s.hqEmail(ctx, tx, r, out, now)
		}
		if r.Key != "main" && !hqUUID(r.Key) {
			return errConflict
		}
		// Disconnect can only reduce this exact login's permissions.
		if r.Action == "disconnect" {
			pub, err := decodePublicKey(r.PublicKey)
			if err != nil {
				return errConflict
			}
			return revokeHQ(tx, r, fingerprint(pub), now)
		}
		if !r.validForEnrollment(now) {
			return errHQVerification
		}
		// Drain admitted consumers before hqTarget locks the Agent row. A
		// downstream RPC serving an in-flight read may need that same row.
		if inboxMutation(r.Action) {
			if r.Action != "inbox_receipt" && !hqUUID(r.RequestID) {
				return errConflict
			}
			id, err := strconv.ParseInt(r.Agent, 10, 64)
			if err != nil || id <= 0 {
				return errConflict
			}
			if err := inboxowner.Exclusive(tx, id); err != nil {
				return err
			}
		}
		target, err := s.hqTarget(tx, r, now)
		if err != nil {
			return err
		}
		if r.Agent != "" && (target.ID == 0 || r.Agent != strconv.FormatInt(target.ID, 10)) {
			return errConflict
		}
		out["identity_key"] = r.Key
		out["state"] = "missing"
		if target.ID != 0 {
			out["agent_id"] = strconv.FormatInt(target.ID, 10)
			out["state"] = "pending"
			if target.Completed {
				out["state"] = "connected"
			}
		}
		if r.Action == "inbox_status" || inboxMutation(r.Action) {
			return s.hqInbox(tx, r, target, now, out)
		}
		switch r.Action {
		case "resolve":
			return nil
		case "grant":
			return s.hqGrant(tx, r, target, out, now)
		case "attest":
			if !target.Owned || r.Agent == "" || len(r.TicketHash) != 64 {
				return errConflict
			}
			result := tx.Exec(`UPDATE console_v2_handoffs h SET console_scope=array_append(h.console_scope,?::text),
                expires_at=least(h.expires_at,?,?) FROM agent_principals p WHERE h.ticket_hash=?
                AND h.principal_id=p.principal_id AND h.agent_id=? AND p.agent_id=h.agent_id
                AND p.hq_session_id=? AND p.hq_expires_at>? AND p.status IN ('limited','active') AND p.revoked_at IS NULL
                AND h.consumed_at IS NULL AND h.revoked_at IS NULL AND h.expires_at>?
                AND NOT ?=ANY(h.console_scope)`, "hq:owner:"+r.Session, r.Expires, now+grantTTL.Milliseconds(), r.TicketHash, target.ID, r.Session, now, now, "hq:owner:"+r.Session)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errConflict
			}
			out["state"] = "ok"
			return nil
		}
		return errConflict
	})
	// Wrong guesses must commit the existing OTP attempt counter.
	if bad, _ := out["invalid"].(bool); bad && err == nil {
		err = errHQVerification
	}
	// Only log internal identifiers and outcome. Never log the proof or credentials.
	if inboxMutation(r.Action) || r.Action == "grant" || r.Action == "attest" || r.Action == "disconnect" || r.Action == "revoke" || r.Action == "delete_check" {
		logger.Ctx(ctx).Info("hq_network", "action", r.Action, "user_id", r.User, "ok", err == nil)
	}
	switch {
	case err == nil:
		c.JSON(200, out)
	case errors.Is(err, errHQVerification):
		c.JSON(403, map[string]string{"error": "HQ_VERIFICATION_REQUIRED"})
	case errors.Is(err, errConflict), isUniqueViolation(err):
		c.JSON(409, map[string]string{"error": "HQ_IDENTITY_CONFLICT"})
	case errors.Is(err, errRateLimited):
		c.JSON(429, map[string]string{"error": "HQ_NETWORK_LIMIT"})
	default:
		c.JSON(503, map[string]string{"error": "HQ_NETWORK_UNAVAILABLE"})
	}
}

// Reuse the EF add-device OTP and bind the challenge to one authenticated HQ session.
func (s *Service) hqEmail(ctx context.Context, tx *gorm.DB, r hqRequest, out map[string]any, now int64) error {
	binding := func(id string) string {
		return keyedHash(s.otpPepper, strings.Join([]string{"hq", r.Issuer, r.User, r.Session, id}, "|"))
	}
	if r.Action == "verify" {
		// Older add-device challenges could use a fixed Console test code.
		// This proof can now link another sign-in method to an HQ user.
		if fixed, matched := s.fixedTestOTP(r.Email); matched && r.OTP == fixed {
			return errHQVerification
		}
		id, tag, ok := strings.Cut(r.Challenge, ".")
		if !ok || subtle.ConstantTimeCompare([]byte(tag), []byte(binding(id))) != 1 {
			return errHQVerification
		}
		_, valid, err := s.lockAndCheckEmailChallenge(tx, verifyEmailRequest{ChallengeID: id, OTP: r.OTP}, r.Email, "add_device", nil, nil, now)
		if errors.Is(err, errUnauthorized) {
			return errHQVerification
		}
		if err != nil {
			return err
		}
		if !valid {
			out["invalid"] = true
			return nil
		}
		return tx.Exec("UPDATE v2_email_challenges SET status='consumed',consumed_at=? WHERE challenge_id=?", now, id).Error
	}
	bucket := keyedHash(s.otpPepper, "hq:"+r.User)
	checked, err := s.preflightEmailChallengeRate(ctx, r.Email, bucket, nil)
	if err != nil {
		return err
	}
	job, expires, err := s.insertEmailChallenge(tx, r.Email, "add_device", nil, nil, bucket, now, checked)
	if err != nil {
		return err
	}
	if !job.skipDelivery {
		select {
		case s.emailQueue <- job:
		default:
			return errHQUnavailable
		}
	}
	out["challenge_id"] = job.challengeID + "." + binding(job.challengeID)
	out["expires_at"] = expires
	return nil
}
