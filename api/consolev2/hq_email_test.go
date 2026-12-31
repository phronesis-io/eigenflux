package consolev2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const hqEmailRoute = "/internal/hq/email"

func hqEmailFixture() (*Service, *server.Hertz, map[string]string, ut.Header) {
	s := &Service{
		hq:        hqNetwork{secret: uuid.NewString(), issuer: "https://hq.example.test"},
		otpPepper: uuid.NewString(), testEmailPatterns: []string{"*@otp.invalid"}, testOTP: "246810",
	}
	h := server.New()
	s.Register(h)
	return s, h, map[string]string{
		"action": "challenge", "issuer": s.hq.issuer, "platform": "macos",
		"code_challenge": base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		"client_ip":      "2001:db8::1", "email": " " + uuid.NewString() + "@OTP.INVALID ",
	}, ut.Header{Key: "Authorization", Value: "Bearer " + s.hq.secret}
}

func TestHQEmailLoginGuards(t *testing.T) {
	_, h, start, auth := hqEmailFixture()
	res := ut.PerformRequest(h.Engine, http.MethodPost, hqEmailRoute, nil, ut.Header{Key: "Authorization", Value: "Bearer invalid"}).Result()
	if res.StatusCode() != 404 || !strings.Contains(string(res.Header.Peek("Cache-Control")), "no-store") {
		t.Fatal("unauthorized route must be hidden and uncacheable")
	}
	for field, bad := range map[string]string{
		"action": "bind", "issuer": "foreign", "platform": "unknown", "client_ip": "1.2.3.4:80",
		"code_challenge": strings.Repeat("!", 43), "email": "invalid", "otp": "123456",
		"challenge_id": "preselected", "agent_id": "300", "hq_user_id": uuid.NewString(),
	} {
		req := maps.Clone(start)
		req[field] = bad
		status, result, _ := performJSON(t, h, http.MethodPost, hqEmailRoute, req, auth)
		if status != 400 || result["error"] != "HQ_INVALID_REQUEST" {
			t.Fatalf("invalid %s returned %d", field, status)
		}
	}
	for _, platform := range []string{"macos", "ios", "android", "windows"} {
		start["platform"] = platform
		status, result, _ := performJSON(t, h, http.MethodPost, hqEmailRoute, start, auth)
		if status != 503 || result["error"] != "EMAIL_DELIVERY_UNAVAILABLE" {
			t.Fatalf("missing mail queue for %s must fail closed, even for a test address", platform)
		}
	}
}

func TestHQEmailLoginPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	check(tx.Exec("CREATE TEMP TABLE v2_email_challenges (LIKE public.v2_email_challenges INCLUDING ALL) ON COMMIT DROP").Error)
	s, h, start, auth := hqEmailFixture()
	s.db, s.emailQueue = tx, make(chan emailJob, 1)
	call := func(req map[string]string, want int, code string) map[string]any {
		t.Helper()
		status, result, cookies := performJSON(t, h, http.MethodPost, hqEmailRoute, req, auth)
		if status != want || len(bytes.Join(cookies, nil)) != 0 || (code != "" && result["error"] != code) {
			t.Fatalf("%s returned %d error=%v cookies=%d", req["action"], status, result["error"], len(cookies))
		}
		return result
	}
	email := strings.ToLower(strings.TrimSpace(start["email"]))
	challenge := func() (map[string]string, string) {
		t.Helper()
		reply := call(start, 200, "")
		id, _ := reply["challenge_id"].(string)
		expiry, _ := reply["expires_at"].(float64)
		if len(reply) != 3 || reply["accepted"] != true || int64(expiry) <= time.Now().UnixMilli() ||
			id == "" || len(id) > 256 || len(s.emailQueue) != 1 {
			t.Fatal("missing challenge or delivery")
		}
		job := <-s.emailQueue
		if job.purpose != "hq_login" || job.skipDelivery || job.to != email || len(job.otp) != 6 || job.otp == s.testOTP {
			t.Fatal("HQ requires a fresh random code and actual mail delivery")
		}
		verify := maps.Clone(start)
		delete(verify, "client_ip")
		verify["action"], verify["email"], verify["challenge_id"], verify["otp"] = "verify", email, id, job.otp
		return verify, job.challengeID
	}
	verify, rowID := challenge()
	for field, changed := range map[string]string{
		"email": "other@otp.invalid", "code_challenge": base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 32))),
		"platform": "android", "challenge_id": rowID, "otp": s.testOTP,
	} {
		req := maps.Clone(verify)
		req[field] = changed
		call(req, 400, "INVALID_GRANT")
	}
	reply := call(verify, 200, "")
	if len(reply) != 2 || reply["verified"] != true || reply["email"] != email {
		t.Fatal("verification must only attest the normalized mailbox")
	}
	call(verify, 400, "INVALID_GRANT")
	verify, rowID = challenge()
	wrong := maps.Clone(verify)
	wrong["otp"] = s.testOTP
	for range 5 {
		call(wrong, 400, "INVALID_GRANT")
	}
	call(verify, 400, "INVALID_GRANT")
	var revoked bool
	check(tx.Raw("SELECT status='revoked' AND attempt_count=5 FROM v2_email_challenges WHERE challenge_id=?", rowID).Scan(&revoked).Error)
	if !revoked {
		t.Fatal("incorrect guesses must commit and exhaust the challenge")
	}
	verify, rowID = challenge()
	check(tx.Exec("UPDATE v2_email_challenges SET expires_at=0 WHERE challenge_id=?", rowID).Error)
	call(verify, 400, "INVALID_GRANT")
	verify, rowID = challenge()
	check(tx.Exec("UPDATE v2_email_challenges SET purpose='add_device' WHERE challenge_id=?", rowID).Error)
	call(verify, 400, "INVALID_GRANT")
	s.emailQueue <- emailJob{}
	call(start, 503, "EMAIL_DELIVERY_UNAVAILABLE")
	var count int
	check(tx.Raw("SELECT count(*) FROM v2_email_challenges WHERE status='revoked'").Scan(&count).Error)
	if count != 2 {
		t.Fatal("undelivered challenge must be revoked")
	}
	call(start, 429, "EMAIL_RATE_LIMITED")
}

func TestHQEmailLoginExistingEFAccountPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	s, h, req, auth := hqEmailFixture()
	s.db, s.emailQueue = tx, make(chan emailJob, 1)
	s.idgen = &fixedIDGenerator{id: time.Now().UnixNano()}
	s.accountIssuer = s.hq.issuer
	bridge := accountBridge{Service: s, issuer: s.accountIssuer}
	email := uuid.NewString() + "@qq.com"
	agent, _, err := s.resolveSwitchEmail(tx, email, time.Now().UnixMilli())
	check(err)
	original, err := eigenaccount.Resolve(tx, agent)
	check(err)
	if original.ID == "" || original.Shared {
		t.Fatal("expected a standalone EF account")
	}

	// Capture the queued message in memory. No mail worker runs in this fixture.
	req["email"] = " " + strings.ToUpper(email) + " "
	status, challenge, _ := performJSON(t, h, http.MethodPost, hqEmailRoute, req, auth)
	if status != 200 || len(s.emailQueue) != 1 {
		t.Fatalf("challenge returned %d", status)
	}
	job := <-s.emailQueue
	delete(req, "client_ip")
	req["action"], req["challenge_id"], req["otp"] = "verify", challenge["challenge_id"].(string), job.otp
	status, reply, _ := performJSON(t, h, http.MethodPost, hqEmailRoute, req, auth)
	verifiedEmail, _ := reply["email"].(string)
	if status != 200 || reply["verified"] != true || verifiedEmail != email {
		t.Fatal("HQ verification did not attest the original mailbox")
	}
	var verifiedAt int64
	check(tx.Raw(`SELECT consumed_at FROM v2_email_challenges
		WHERE challenge_id=? AND purpose='hq_login' AND status='consumed'`, job.challengeID).Row().Scan(&verifiedAt))
	user := uuid.NewString()
	account, err := bridge.loginAccount(t.Context(), tx, user, verifiedEmail, verifiedAt)
	check(err)
	if account.ID != original.ID || !account.Shared || account.ClaimRequired {
		t.Fatal("HQ login did not retain the existing EF payment account")
	}

	resolve := hqRequest{Action: "resolve", Email: verifiedEmail, hqProof: hqProof{
		Issuer: s.hq.issuer, User: user, Session: uuid.NewString(), Key: "main",
		Verified: verifiedAt, OTPVerified: verifiedAt, Expires: verifiedAt + time.Hour.Milliseconds(),
	}}
	status, target, _ := performJSON(t, h, http.MethodPost, "/internal/hq/network", resolve, auth)
	if status != 200 || target["agent_id"] != strconv.FormatInt(agent, 10) || target["bootstrap_grant"] != nil {
		t.Fatal("HQ resolve must identify the existing EF Agent without issuing a grant")
	}
	var enrolled bool
	check(tx.Raw(`SELECT EXISTS(SELECT FROM agent_ownerships WHERE agent_id=?)
		OR EXISTS(SELECT FROM agent_principals WHERE agent_id=? AND hq_session_id IS NOT NULL)
		OR EXISTS(SELECT FROM agent_bootstrap_grants WHERE hq_context->>'hq_user_id'=?)`,
		agent, agent, user).Row().Scan(&enrolled))
	if enrolled {
		t.Fatal("login and discovery granted network access before device enrollment")
	}
}

func TestHQEmailLoginConcurrentPostgres(t *testing.T) {
	db, check := hqTestDB(t)
	s, h, req, auth := hqEmailFixture()
	s.db, s.emailQueue = db, make(chan emailJob, 1)
	cache := miniredis.RunT(t)
	s.redisClient = redis.NewClient(&redis.Options{Addr: cache.Addr()})
	defer s.redisClient.Close()
	status, data, _ := performJSON(t, h, http.MethodPost, hqEmailRoute, req, auth)
	if status != 200 || len(s.emailQueue) != 1 {
		t.Fatalf("challenge returned %d", status)
	}
	job := <-s.emailQueue
	t.Cleanup(func() {
		check(db.Exec("DELETE FROM v2_email_challenges WHERE challenge_id=? AND purpose='hq_login'", job.challengeID).Error)
	})
	if !cache.Exists("console:v2:otp:ip:" + keyedHash(s.otpPepper, req["client_ip"])) {
		t.Fatal("missing rate limit for the initiating client")
	}
	delete(req, "client_ip")
	req["action"], req["challenge_id"], req["otp"] = "verify", data["challenge_id"].(string), job.otp
	body, err := json.Marshal(req)
	check(err)
	begin := make(chan struct{})
	statuses := make(chan int, 2)
	for range 2 {
		go func() {
			<-begin
			input := &ut.Body{Body: bytes.NewReader(body), Len: len(body)}
			statuses <- ut.PerformRequest(h.Engine, http.MethodPost, hqEmailRoute, input, auth).Result().StatusCode()
		}()
	}
	close(begin)
	first, second := <-statuses, <-statuses
	if min(first, second) != 200 || max(first, second) != 400 {
		t.Fatalf("concurrent verification returned %d and %d", first, second)
	}
}
