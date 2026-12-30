package consolev2

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"gorm.io/gorm"
)

type accountBridge struct {
	*Service
	issuer, hqKey, url, valueKey string
}
type valueRequest struct {
	Legacy []int64         `json:"legacy_agents,omitempty"`
	Owner  string          `json:"owner"`
	Source string          `json:"source,omitempty"`
	Action string          `json:"action"`
	Input  json.RawMessage `json:"input"`
}

func (s *Service) registerEigenAccounts(h *server.Hertz) {
	b := accountBridge{s, os.Getenv("EIGEN_HQ_ISSUER"), os.Getenv("EIGEN_HQ_SECRET"), os.Getenv("EIGEN_VALUE_URL"), os.Getenv("EIGEN_VALUE_SECRET")}
	if b.hqKey == "" && b.url == "" && b.valueKey == "" {
		return
	}
	u, err := url.Parse(b.url)
	if s.hq.issuer != "" && (s.hq.issuer != b.issuer || s.hq.secret == b.hqKey || s.hq.secret == b.valueKey) {
		panic("inconsistent Eigen Account issuer or reused key")
	}
	if err != nil || u.Hostname() == "" || u.Path != "/internal/eigen-value" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) || len(b.hqKey) < 32 || len(b.valueKey) < 32 || b.hqKey == b.valueKey || b.issuer == "" {
		panic("invalid Eigen Account service configuration")
	}
	s.accountIssuer, s.accountLookup = b.issuer, b.lookupWallet
	h.POST("/internal/accounts", b.account)
	h.POST("/api/v2/console/eigen-account/offer", s.consoleAuth(true), s.requireCompleted, b.offer)
	go b.recover()
}
func (b accountBridge) call(ctx context.Context, r valueRequest) ([]byte, int) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, 400
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(data))
	if err != nil {
		return nil, 503
	}
	req.Header.Set("Authorization", "Bearer "+b.valueKey)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, 503
	}
	defer res.Body.Close()
	if res.StatusCode == 402 || res.StatusCode == 400 || res.StatusCode == 403 || res.StatusCode == 409 {
		return nil, res.StatusCode
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if err != nil || res.StatusCode != 200 || !json.Valid(body) {
		return nil, 503
	}
	return body, 200
}

func (b accountBridge) offer(ctx context.Context, c *app.RequestContext) {
	var r struct {
		Target string `json:"target_id"`
	}
	agent, ok := agentID(c)
	if !ok || !requireRecentEmailAuth(c, time.Now().UnixMilli()) || hqConsoleOwner(c) != "" {
		fail(c, 403, "RECENT_EMAIL_AUTH_REQUIRED", "verify the original account", nil)
		return
	}
	if decodeBody(c, &r) != nil || !hqUUID(r.Target) {
		fail(c, 400, "INVALID_TARGET", "invalid target account", nil)
		return
	}
	session, _ := c.Get("console_session_id")
	sid, _ := session.(string)
	if sid == "" {
		fail(c, 403, "SESSION_REQUIRED", "verify the original account", nil)
		return
	}
	m, err := eigenaccount.Offer(b.db.WithContext(ctx), agent, r.Target, false, hashString(sid))
	if err != nil {
		fail(c, 409, "ACCOUNT_CONFLICT", "account claim unavailable", nil)
		return
	}
	reply(c, 200, m)
}
func (b accountBridge) finish(ctx context.Context, target, id string, agent int64) (eigenaccount.Merge, error) {
	return eigenaccount.Confirm(b.db.WithContext(ctx), target, id, agent, func(m eigenaccount.Merge) (bool, error) {
		input, _ := json.Marshal(map[string]any{"request_id": m.MergeID, "agent_id": strconv.FormatInt(m.AgentID, 10)})
		source := m.SourceID
		if source == target {
			source = ""
		}
		data, status := b.call(ctx, valueRequest{Owner: target, Source: source, Action: "merge", Input: input})
		if status == 409 {
			return true, nil
		}
		var ack struct {
			State string `json:"state"`
		}
		if status != 200 || json.Unmarshal(data, &ack) != nil || ack.State != "committed" {
			return false, errors.New("unknown merge result")
		}
		return false, nil
	})
}
func (b accountBridge) recover() {
	for range time.Tick(20 * time.Second) {
		var pending []eigenaccount.Merge
		now := time.Now().UnixMilli()
		if err := b.db.Raw(`UPDATE eigen_account_merges SET updated_at=? WHERE merge_id IN (
         SELECT merge_id FROM eigen_account_merges WHERE state='committing' AND updated_at<? ORDER BY updated_at LIMIT 32 FOR UPDATE SKIP LOCKED)
         RETURNING *`, now, now-20000).Scan(&pending).Error; err != nil {
			log.Print("account recovery query failed")
			continue
		}
		for _, m := range pending {
			if _, err := b.finish(context.Background(), m.TargetID, m.MergeID, m.AgentID); err != nil {
				log.Printf("account recovery pending merge_id=%s", m.MergeID)
			}
		}
	}
}

func (b accountBridge) account(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	if subtle.ConstantTimeCompare(c.GetHeader("Authorization"), []byte("Bearer "+b.hqKey)) != 1 {
		c.Status(403)
		return
	}
	var r struct {
		LoginEmail string          `json:"login_email,omitempty"`
		VerifiedAt int64           `json:"verified_at,omitempty"`
		Issuer     string          `json:"issuer"`
		Proof      string          `json:"proof_ref,omitempty"`
		Subject    string          `json:"subject"`
		Action     string          `json:"action"`
		Input      json.RawMessage `json:"input"`
	}
	var in struct {
		AgentID   int64  `json:"agent_id,string"`
		RequestID string `json:"request_id"`
	}
	if decodeBody(c, &r) != nil || r.Issuer != b.issuer || !hqUUID(r.Subject) || json.Unmarshal(r.Input, &in) != nil {
		c.Status(400)
		return
	}
	// Snapshot is a passive read by either HQ wallet view. It cannot
	// select a payer, present a login proof or start provisioning.
	if r.Action == "snapshot" {
		var fields map[string]json.RawMessage
		if r.Proof != "" || r.LoginEmail != "" || r.VerifiedAt != 0 || json.Unmarshal(r.Input, &fields) != nil || fields == nil || len(fields) > 0 {
			c.Status(400)
			return
		}
	}
	db := b.db.WithContext(ctx)
	readOnly := r.Action == "grant_status" || r.Action == "topup_status" || r.Action == "order_status" ||
		r.Action == "intent_status" || r.Action == "agents" || r.Action == "pending_orders"
	var a eigenaccount.Account
	err := db.Transaction(func(tx *gorm.DB) error {
		var e error
		if r.Action == "close" || r.Action == "snapshot" || readOnly {
			a, e = eigenaccount.FindHQ(tx, b.issuer, r.Subject)
		} else {
			a, e = b.loginAccount(ctx, tx, r.Subject, r.LoginEmail, r.VerifiedAt)
		}
		return e
	})
	if err != nil {
		c.Status(503)
		return
	}
	if r.Action == "close" && a.ID == "" {
		// Deletion holds the HQ user lock. Do not provision a wallet just
		// to close it, or orphan a group waiting for the cutover scan.
		var linked bool
		if err := db.Raw(`SELECT EXISTS(SELECT FROM eigen_legacy_owners WHERE issuer=? AND subject=?)
            OR EXISTS(SELECT FROM agent_ownerships WHERE issuer=? AND hq_user_id=?)`,
			b.issuer, r.Subject, b.issuer, r.Subject).Row().Scan(&linked); err != nil {
			c.Status(503)
		} else if linked {
			c.Status(409)
		} else {
			c.JSON(200, map[string]bool{"closed": true})
		}
		return
	}
	if r.Action == "snapshot" && a.ID == "" {
		c.JSON(200, map[string]any{"payment_wallet": nil})
		return
	}
	if readOnly && a.ID == "" {
		c.Status(409)
		return
	}
	if r.Action == "status" {
		c.JSON(200, a)
		return
	}
	if a.ClaimRequired && r.Action != "offer" && r.Action != "merge" {
		c.Status(http.StatusPreconditionRequired)
		return
	}
	switch r.Action {
	case "agents":
		agents, err := eigenaccount.ActiveAgents(db, a.ID)
		if err != nil {
			c.Status(503)
			return
		}
		c.JSON(200, map[string]any{"agents": agents})
		return
	case "offer":
		m, e := eigenaccount.Offer(db, in.AgentID, a.ID, true, r.Proof)
		if e != nil {
			c.Status(409)
			return
		}
		c.JSON(200, m)
		return
	case "merge":
		if !hqUUID(in.RequestID) || in.AgentID <= 0 {
			c.Status(400)
			return
		}
		m, e := b.finish(ctx, a.ID, in.RequestID, in.AgentID)
		if errors.Is(e, eigenaccount.ErrDenied) {
			c.Status(409)
			return
		}
		if e != nil {
			c.Status(503)
			return
		}
		c.JSON(200, m)
		return
	case "grant", "grant_status", "order_status", "confirm_order", "approval":
		resolve := eigenaccount.Resolve
		if readOnly {
			resolve = eigenaccount.Lookup
		}
		who, e := resolve(db, in.AgentID)
		if e != nil || who.ID != a.ID {
			c.Status(403)
			return
		}
	case "close":
		data, status := b.closeWallet(ctx, a.ID)
		if status != 200 {
			c.Status(status)
			return
		}
		c.Data(200, "application/json", data)
		return
	case "snapshot", "balance", "ensure", "statement", "pending_orders", "topup", "topup_qr", "topup_status", "intent_status", "pay":
	default:
		c.Status(400)
		return
	}
	legacy, err := eigenaccount.LegacyAgents(db, a.ID)
	if err != nil {
		c.Status(503)
		return
	}
	data, status := b.call(ctx, valueRequest{Owner: a.ID, Action: r.Action, Input: r.Input, Legacy: legacy})
	if status != 200 {
		c.Status(status)
		return
	}
	if r.Action == "snapshot" {
		var wallet struct {
			ID string `json:"wallet_id"`
		}
		var out struct {
			PaymentWallet json.RawMessage `json:"payment_wallet"`
		}
		if json.Unmarshal(data, &out) != nil || len(out.PaymentWallet) == 0 ||
			(string(out.PaymentWallet) != "null" && (json.Unmarshal(out.PaymentWallet, &wallet) != nil || wallet.ID != a.ID)) {
			c.Status(503)
			return
		}
	}
	if r.Action == "pending_orders" {
		// A ledger entry alone cannot authorize another Agent's order.
		data, err = filterPaymentOrders(db, a.ID, data)
		if err != nil {
			c.Status(503)
			return
		}
	}
	if r.Action == "topup" || r.Action == "topup_qr" {
		var v struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(data, &v) != nil || len(v.Data) == 0 {
			c.Status(503)
			return
		}
		data = v.Data
	}
	c.Data(200, "application/json", data)
}

// Both queued ensure and first use go through this decision before Commission
// can allocate anything. Only the authenticated HQ envelope supplies evidence.
func (b accountBridge) loginAccount(ctx context.Context, tx *gorm.DB, subject, raw string, verifiedAt int64) (eigenaccount.Account, error) {
	current, err := eigenaccount.FindHQ(tx, b.issuer, subject)
	if err != nil {
		return current, err
	}
	now := time.Now().UnixMilli()
	fresh := recentHQProof(verifiedAt, now)
	if current.ID != "" && !current.ClaimRequired && (!fresh || raw == "") {
		return current, nil
	}
	if raw == "" {
		return eigenaccount.EnsureHQ(tx, b.issuer, subject)
	}
	email, err := normalizeV2Email(raw)
	if err != nil {
		return eigenaccount.ReserveHQ(tx, b.issuer, subject, true)
	}
	if err = tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "hq:"+subject).Error; err != nil {
		return eigenaccount.Account{}, err
	}
	request := hqRequest{hqProof: hqProof{Issuer: b.issuer, User: subject, Key: "main"}, Email: email}
	target, err := b.hqTarget(tx, request, now)
	if errors.Is(err, errConflict) {
		return eigenaccount.ReserveHQ(tx, b.issuer, subject, true)
	}
	if err != nil && !errors.Is(err, errHQVerification) {
		return eigenaccount.Account{}, err
	}

	// hqTarget holds the same mailbox lock as all EF verification paths.
	// A second HQ subject cannot claim a pinned address even if there is
	// no EF Agent yet. A provider email change cannot redirect the subject.
	conflict, e := b.paymentMailboxConflict(tx, b.issuer, subject, email)
	if e != nil {
		return eigenaccount.Account{}, e
	}
	if conflict {
		return eigenaccount.ReserveHQ(tx, b.issuer, subject, true)
	}

	var account eigenaccount.Account
	switch {
	case current.ID != "" && !current.ClaimRequired:
		account = current
		err = nil
	case err == nil && (target.ID == 0 || target.Owned):
		// A managed group may hold its only ledger on a child.
		account, err = eigenaccount.EnsureHQ(tx, b.issuer, subject)
	case err == nil && fresh:
		account, err = eigenaccount.BindVerified(tx, b.issuer, subject, target.ID)
	case current.ClaimRequired:
		account = current
		err = nil
	default:
		// An unverified legacy binding or a stale HQ login can discover
		// a balance but cannot authorize sharing it.
		found, e := b.lookupWallet(ctx, target.ID)
		if e != nil {
			return eigenaccount.Account{}, e
		}
		account, err = eigenaccount.ReserveHQ(tx, b.issuer, subject, *found.HasWallet)
	}
	if err != nil || !fresh || account.ClaimRequired && !target.OldEmail {
		return account, err
	}
	// This includes a verified login made after an older HQ-only account
	// was opened, or after EF verified while the HQ worker was delayed.
	var candidate int64
	if !account.ClaimRequired && !target.OldEmail && (!target.Owned || current.ID != "") {
		candidate = target.ID
	}
	return account, b.pinPaymentMailbox(tx, b.issuer, subject, email, candidate)
}
