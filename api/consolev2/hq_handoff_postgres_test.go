package consolev2

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func hqTestDB(t *testing.T) (*gorm.DB, func(error)) {
	t.Helper()
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || (cfg.Host != "127.0.0.1" && cfg.Host != "localhost" && cfg.Host != "::1") {
		t.Fatal("loopback test database required")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	check(err)
	sqlDB, err := db.DB()
	check(err)
	t.Cleanup(func() { sqlDB.Close() })
	return db, check
}

func hqTestTransaction(t *testing.T) (*gorm.DB, func(error)) {
	t.Helper()
	db, check := hqTestDB(t)
	tx := db.Begin()
	check(tx.Error)
	t.Cleanup(func() { tx.Rollback() })
	return tx, check
}

// Exercise the same HTTP routes, slot selection and proof checks as the browser.
func TestPostgresHQHandoff(t *testing.T) {
	tx, check := hqTestTransaction(t)
	exec := func(q string, args ...any) { t.Helper(); check(tx.Exec(q, args...).Error) }
	now := time.Now().UnixMilli()
	s := &Service{db: tx, idgen: &fixedIDGenerator{id: time.Now().UnixNano()}, otpPepper: "hq-test", publicURL: "https://console.example.test", hq: hqNetwork{secret: uuid.NewString(), issuer: "hq.test"}}
	h := server.New()
	s.Register(h)
	principal := func(agent int64) int64 {
		var id int64
		check(tx.Raw(`INSERT INTO agent_principals(agent_id,key_type,key_fingerprint,public_key,status,created_at,last_seen_at)
            VALUES (?, 'ed25519-v1', ?, decode(repeat('11',32),'hex'), 'limited', ?, ?) RETURNING principal_id`, agent, uuid.NewString(), now, now).Scan(&id).Error)
		return id
	}
	owner := hqRequest{hqProof: hqProof{Issuer: s.hq.issuer, User: uuid.NewString(), Session: uuid.NewString(), Key: "main", Expires: now + 3600000, Verified: now}, Email: uuid.NewString() + "@hq.test"}
	var inactive atomic.Bool
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"active": !inactive.Load(), "email": owner.Email})
	}))
	defer callback.Close()
	s.hq.sessionURL = callback.URL + "/internal/hq/session"
	main, _, err := s.resolveSwitchEmail(tx, owner.Email, now)
	check(err)
	exec(`INSERT INTO agent_context_revisions(agent_id,revision,compiled_context,schema_version,generated_at) VALUES (?,1,'{}',1,?)`, main, now)
	exec(`UPDATE agent_onboarding_v2 SET state='completed', current_step=5, active_context_revision=1,completed_at=? WHERE agent_id=?`, now, main)
	managed := principal(main)
	check(bindHQ(tx, owner, main, managed, now, false))
	child, err := s.idgen.NextID()
	check(err)
	check(insertProvisionedAgent(tx, child, uuid.NewString()+"@internal.invalid", "HQ child", now))
	exec(`INSERT INTO agent_profiles(agent_id,status,updated_at) VALUES (?,0,?)`, child, now)
	check(ensureLegacyConsoleV2State(tx, child, now))
	device := principal(child)
	target := fmt.Sprint(child)
	owner.Key, owner.Agent, owner.Action = uuid.NewString(), target, "attest"
	check(bindHQ(tx, owner, child, device, now, true))
	independent := principal(main)
	check(requireIndependentPrincipal(tx, main, independent, main))
	for _, checkIDs := range [][3]int64{{main, managed, 0}, {main, managed, child}, {child, principal(child), 0}, {main, independent, child}} {
		if !errors.Is(requireIndependentPrincipal(tx, checkIDs[0], checkIDs[1], checkIDs[2]), errConflict) {
			t.Fatal("unexpectedly allowed independent binding or device transfer")
		}
	}

	// Five unrelated accounts. The browser currently selects the first.
	var browser []string
	var replacement int64
	for i := 0; i < maxConsoleAccountSlots; i++ {
		a, _, err := s.resolveSwitchEmail(tx, uuid.NewString()+"@hq.test", now)
		check(err)
		sid := "efcs_" + uuid.NewString()
		exec(`INSERT INTO console_v2_sessions(session_id,session_secret_hash,agent_id,principal_id,csrf_secret_hash,status,scopes,
            issued_at,idle_expires_at,absolute_expires_at,last_seen_at,auth_method)
            VALUES (?,?,?,?,?,'active','{}',?,?,?,?,'handoff')`, sid, hashString(sid), a, principal(a), hashString("csrf"), now, now+3600000, now+7200000, now)
		browser = append(browser, consoleSessionCookieName(i)+"="+sid+"."+sid)
		replacement = a
	}
	request := func(want int, method, path string, body any, headers ...ut.Header) (map[string]any, [][]byte) {
		t.Helper()
		code, payload, cookies := performJSON(t, h, method, path, body, headers...)
		if code != want {
			t.Fatalf("%s %s got %d, want %d: %v", method, path, code, want, payload)
		}
		return payload, cookies
	}
	token := "efv2a_" + uuid.NewString()
	exec(`INSERT INTO agent_credential_sessions(principal_id,family_id,access_token_hash,refresh_token_hash,audience,scopes,
        issued_at,expires_at,absolute_expires_at,last_seen_at)
        VALUES (?,?,?,?,'agent_v2',ARRAY['console:handoff:create'],?,?,?,?)`, device, uuid.NewString(), hashString(token), uuid.NewString(), now, now+3600000, now+7200000, now)
	const handoffs = "/api/v2/console/handoffs"
	nonce := uuid.NewString()
	create := func(want int, capability string) map[string]any {
		t.Helper()
		p, _ := request(want, "POST", handoffs, createHandoffRequest{BrowserNonce: nonce, ClientCapabilities: []string{capability}}, ut.Header{Key: "Authorization", Value: "Bearer " + token})
		return p
	}
	create(400, "hq:owner:"+owner.Session)
	create(409, "account_switch_v1")
	handoff, err := url.Parse(responseData(t, create(201, "account_recovery_v1"))["handoff_url"].(string))
	check(err)
	exchange := exchangeRequest{Ticket: handoff.Query().Get("ticket"), BrowserNonce: nonce}
	redeem := func(want int) (map[string]any, [][]byte) {
		t.Helper()
		return request(want, "POST", handoffs+"/exchange", exchange, ut.Header{Key: "Cookie", Value: strings.Join(browser, "; ")})
	}
	redeem(401) // Possessing a device credential is insufficient without HQ endorsement.
	owner.TicketHash = hashString(exchange.Ticket)
	attest := func(want int, r hqRequest) {
		t.Helper()
		request(want, "POST", "/internal/hq/network", r, ut.Header{Key: "Authorization", Value: "Bearer " + s.hq.secret})
	}
	other := owner
	other.Session = uuid.NewString()
	attest(409, other)
	attest(200, owner)
	attest(409, owner)
	inactive.Store(true)
	redeem(401) // HQ logout has committed but its EF revoke is queued.
	inactive.Store(false)
	exec("SAVEPOINT before_disable")
	exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=?", main)
	redeem(401)
	exec("ROLLBACK TO SAVEPOINT before_disable")
	payload, _ := redeem(409)
	if responseErrorCode(t, payload) != "CONSOLE_ACCOUNT_LIMIT_REACHED" {
		t.Fatal(payload)
	}
	exchange.ReplaceAgentID = fmt.Sprint(replacement)
	payload, cookies := redeem(200)
	result := responseData(t, payload)
	if result["agent_id"] != target || result["account_switch"] != false || len(result["client_capabilities"].([]any)) != 0 {
		t.Fatal(result)
	}
	redeem(401)
	slot := maxConsoleAccountSlots - 1
	browser[slot] = cookiePair(cookies, consoleSessionCookieName(slot))
	chosen := strings.Join(browser, "; ") + "; " + cookiePair(cookies, activeConsoleSlotCookieName)
	csrf := result["csrf_token"].(string)
	session := func(want int, cookie string) map[string]any {
		t.Helper()
		p, _ := request(want, "GET", "/api/v2/console/session", nil, ut.Header{Key: "Cookie", Value: cookie})
		if want != 200 {
			return nil
		}
		return responseData(t, p)
	}
	data := session(200, chosen)
	if data["agent_id"] != target || data["email_bound"] != false || data["owner_verified"] != true || data["verification_level"] != "unverified" {
		t.Fatal(data)
	}
	if session(200, browser[0])["owner_verified"] != false {
		t.Fatal("HQ proof leaked across browser slots")
	}
	const draft = "/api/v2/agents/me/onboarding-draft"
	const save = "/api/v2/console/onboarding-draft"
	const confirm = draft + "/confirm"
	browserRequest := func(want int, method, path, pin string, body any) map[string]any {
		t.Helper()
		p, _ := request(want, method, path, body, ut.Header{Key: "Cookie", Value: chosen}, ut.Header{Key: "X-CSRF-Token", Value: csrf}, ut.Header{Key: "X-HQ-Agent-ID", Value: pin})
		return p
	}
	browserRequest(409, "GET", draft, "", nil)
	browserRequest(409, "GET", draft, fmt.Sprint(main), nil)
	browserRequest(200, "GET", draft, target, nil)
	browserRequest(409, "POST", "/api/v2/account-email-bindings/challenges", "", map[string]string{"email": owner.Email})
	sessionID := strings.Split(strings.SplitN(browser[slot], "=", 2)[1], ".")[0]
	job, _, err := s.insertEmailChallenge(tx, owner.Email, "bind", &child, &sessionID, "test", now, true)
	check(err)
	browserRequest(409, "POST", "/api/v2/account-email-bindings/verify", "", map[string]string{"email": owner.Email, "challenge_id": job.challengeID, "otp": job.otp})
	// Pending recovery and switch receipts issued before ownership enforcement
	// must still be rejected at commit, even with their original capabilities.
	recovery := "efar_" + uuid.NewString()
	exec("UPDATE console_v2_sessions SET client_capabilities=ARRAY['account_recovery_v1'] WHERE session_id=?", sessionID)
	exec(`INSERT INTO agent_account_recoveries (recovery_id_hash, source_agent_id, target_agent_id,
		principal_id, console_session_id, email_challenge_id, normalized_email_hash, source_disposition, expires_at, created_at)
		VALUES(?,?,?,?,?,?,?,'abandon',?,?)`, hashString(recovery), child, main, device, sessionID, job.challengeID,
		keyedHash(s.otpPepper, owner.Email), now+60000, now)
	browserRequest(409, "POST", "/api/v2/account-recoveries/"+recovery+"/confirm", "", map[string]any{})
	oldSwitch := cliAccountSwitchRecord{SwitchIDHash: uuid.NewString(), SourceAgentID: child, TargetAgentID: &main,
		PrincipalID: device, TargetConsoleSession: sessionID, OwnershipVerifiedAt: &now}
	if !errors.Is(finalizeCLIAccountSwitch(tx, oldSwitch, now), errConflict) {
		t.Fatal("old switch moved an HQ device")
	}
	body := map[string]any{"idempotency_key": "hq-save", "expected_revision": 1, "draft": json.RawMessage(consoleOnboardingTestDraft)}
	browserRequest(409, "PUT", save, fmt.Sprint(main), body)
	inactive.Store(true)
	browserRequest(401, "PUT", save, target, body)
	inactive.Store(false)
	browserRequest(200, "PUT", save, target, body)
	browserRequest(409, "POST", confirm, "", nil)
	browserRequest(409, "POST", confirm, target, confirmStepRequest{Step: 5, ExpectedOnboardingRevision: 2, IdempotencyKey: "skipped"})
	for step := int16(2); step <= 5; step++ {
		confirmBody := confirmStepRequest{Step: step, ExpectedOnboardingRevision: int64(step), IdempotencyKey: fmt.Sprintf("hq-%d", step)}
		browserRequest(200, "POST", confirm, target, confirmBody)
		browserRequest(200, "POST", confirm, target, confirmBody)
	}
	if session(200, chosen)["identity_state"] != "connected" {
		t.Fatal("onboarding did not complete")
	}
	for _, token := range []string{"", "invalid", csrf} {
		req := ut.CreateUtRequestContext(http.MethodGet, "/api/v2/console/session", nil,
			ut.Header{Key: "Cookie", Value: chosen}, ut.Header{Key: "Origin", Value: s.publicURL},
			ut.Header{Key: "X-CSRF-Token", Value: token}, ut.Header{Key: "X-HQ-Bot-Check", Value: "1"})
		req.Request.SetHost("console.example.test")
		h.Engine.ServeHTTP(t.Context(), req)
		status := req.Response.StatusCode()
		agent := string(req.Response.Header.Peek("X-HQ-Agent-ID"))
		digest := string(req.Response.Header.Peek("X-HQ-Bot-Session-SHA256"))
		if token != csrf {
			if status != http.StatusForbidden || agent != "" || digest != "" {
				t.Fatalf("invalid CSRF returned bot link proof or unexpected status %d", status)
			}
		} else if status != http.StatusNoContent || agent != target || digest != hashString(owner.Session) || len(req.Response.Body()) != 0 {
			t.Fatalf("unexpected bot link verification response, status %d", status)
		}
	}
	exec("UPDATE agent_principals SET hq_expires_at=? WHERE principal_id=?", now-1, device)
	session(401, browser[slot]+"; "+cookiePair(cookies, activeConsoleSlotCookieName))
	// An expired HQ session can trigger ordinary slot fallback but never a cross-account read/write.
	browserRequest(409, "GET", draft, target, nil)
	csrf = "csrf"
	browserRequest(409, "PUT", save, target, body)
}
