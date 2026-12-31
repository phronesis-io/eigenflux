package consolev2

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	pmdal "eigenflux_server/rpc/pm/dal"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func TestHQNetworkPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	now := time.Now().UnixMilli()
	secret := uuid.NewString()
	owner := func() hqRequest {
		return hqRequest{hqProof: hqProof{Issuer: "https://hq.example.test", User: uuid.NewString(), Session: uuid.NewString(), Verified: now, Expires: now + 3600000, Key: "main"}, Email: uuid.NewString() + "@example.test"}
	}
	a, b := owner(), owner()
	// The session can be much older than the five-minute grant lifetime.
	b.Verified = now - 900000
	replacement := a
	replacement.Session = uuid.NewString()
	replacement.Verified = b.Verified
	subjectLogin := func(r hqRequest) hqRequest {
		r.Session, r.GoogleSubjectOnly, r.Verified = uuid.NewString(), true, 0
		return r
	}
	subject := subjectLogin(owner())
	returning, bound := subjectLogin(subject), subjectLogin(b)
	direct, hosted := subjectLogin(owner()), owner()
	hosted.Verified = now - 900000
	sessions := []hqRequest{a, b, replacement, subject, returning, bound, direct, hosted}
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p hqProof
		if r.Header.Get("Authorization") != "Bearer "+secret || json.NewDecoder(r.Body).Decode(&p) != nil {
			w.WriteHeader(403)
			return
		}
		for _, user := range sessions {
			if user.User == p.User && user.Session == p.Session && user.Issuer == p.Issuer {
				reply := map[string]any{"active": true, "email": user.Email}
				if user.GoogleSubjectOnly {
					reply["active"] = r.Header.Get("X-HQ-Google-Subject-Only") == "1"
					reply["google_subject_only"] = true
				}
				_ = json.NewEncoder(w).Encode(reply)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"active": false})
	}))
	defer callback.Close()
	s := &Service{db: tx, idgen: &fixedIDGenerator{id: time.Now().UnixNano()}, publicURL: "https://console.example.test",
		otpPepper: "otp-test", bootstrapSecret: "broker-test", testEmailPatterns: []string{"*@example.test"}, testOTP: "123456",
		hq: hqNetwork{secret: secret, sessionURL: callback.URL + "/internal/hq/session", issuer: a.Issuer, childLimit: 2, create: true}}
	h := server.New()
	s.Register(h)
	s.accountIssuer = a.Issuer
	s.accountLookup = func(context.Context, int64) (walletLookup, error) {
		return walletLookup{HasWallet: new(bool)}, nil
	}
	call := func(r hqRequest, action string, want int) map[string]any {
		t.Helper()
		r.Action = action
		status, reply, _ := performJSON(t, h, "POST", "/internal/hq/network", r, ut.Header{Key: "Authorization", Value: "Bearer " + secret})
		if status != want {
			t.Fatalf("%s expected %d got %d (%v)", action, want, status, reply["error"])
		}
		return reply
	}
	device := func(r hqRequest) (hqRequest, ed25519.PrivateKey) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		check(err)
		r.PublicKey = base64.RawURLEncoding.EncodeToString(pub)
		r.RequestID = uuid.NewString()
		return r, priv
	}
	issueWithCard := func(r hqRequest, priv ed25519.PrivateKey, draft string, provenance map[string]string) provisionRequest {
		t.Helper()
		grant := call(r, "grant", 200)
		if grant["state"] == "missing" {
			t.Fatal("unexpected missing grant")
		}
		token := grant["bootstrap_grant"].(string)
		req := provisionRequest{BootstrapGrant: token, Nonce: grant["nonce"].(string), PublicKey: r.PublicKey,
			IdempotencyKey: "provision-" + hashString(token), IssuedAt: now, AgentName: "HQ Test",
			Draft: json.RawMessage(draft), FieldProvenance: provenance}
		body, err := provisionTranscript(req)
		check(err)
		req.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, body))
		return req
	}
	issue := func(r hqRequest, priv ed25519.PrivateKey) provisionRequest {
		t.Helper()
		return issueWithCard(r, priv, `{"identity_card":{"agent_name":"HQ Test","bio":"Network identity"},"network_goal":"Find suppliers","security_boundary":{"auto_reply_pm":false}}`, nil)
	}
	provision := func(req provisionRequest, want int) map[string]any {
		t.Helper()
		code, reply, _ := performJSON(t, h, "POST", "/api/v2/agent-identities/provision", req, ut.Header{Key: "X-Client-Host", Value: "eigenflux-hq/1.0.0"}, ut.Header{Key: "X-CLI-Ver", Value: "1.0.70"})
		if code != want {
			t.Fatalf("expected provision %d got %d (%v)", want, code, reply["error"])
		}
		if want != 200 {
			return nil
		}
		return responseData(t, reply)
	}
	count := func(n int, q string, args ...any) {
		t.Helper()
		var got int
		check(tx.Raw("SELECT COUNT(*) FROM "+q, args...).Scan(&got).Error)
		if got != n {
			t.Fatalf("%s expected %d got %d", q, n, got)
		}
	}
	complete := func(id int64) {
		t.Helper()
		check(tx.Exec("INSERT INTO agent_context_revisions (agent_id,revision,compiled_context,schema_version,generated_at) VALUES (?,1,'{}',1,?)", id, now).Error)
		check(tx.Exec("UPDATE agent_onboarding_v2 SET state='completed', current_step=5,active_context_revision=1,completed_at=? WHERE agent_id=?", now, id).Error)
		check(tx.Exec("UPDATE agent_principals SET status='active' WHERE agent_id=? AND status='limited'", id).Error)
	}
	main, _, err := s.resolveSwitchEmail(tx, a.Email, now)
	check(err)
	complete(main)
	check(tx.Exec("UPDATE agents SET agent_name='Original' WHERE agent_id=?", main).Error)
	check(tx.Exec("INSERT INTO agent_principals (agent_id,key_fingerprint,public_key,status,created_at,last_seen_at) VALUES (?, ?, decode(repeat('11',32),'hex'),'active',?,?)", main, uuid.NewString(), now, now).Error)
	a.Agent = strconv.FormatInt(main, 10)
	if call(a, "resolve", 200)["state"] != "connected" {
		t.Fatal("existing user missing")
	}
	count(0, "agent_ownerships WHERE agent_id=?", main)
	// A new key cannot use creation to take over a separate EF account.
	unlinked, _ := device(replacement)
	unlinked.Create = true
	call(unlinked, "grant", 403)
	ma, private := device(a)
	req := issue(ma, private)
	// A second grant for the same key is not interchangeable with the first.
	rotated := ma
	rotated.RequestID = uuid.NewString()
	wrongNonce := req
	wrongNonce.Nonce = issue(rotated, private).Nonce
	transcript, err := provisionTranscript(wrongNonce)
	check(err)
	wrongNonce.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, transcript))
	provision(wrongNonce, 401)
	call(a, "delete_check", 409)
	existing := provision(req, 200)
	// Network enrollment ran before the login queue and legacy scan.
	count(1, "eigen_account_identities WHERE issuer=? AND subject=? AND matched_agent_id=? AND verified_mailbox_hmac=? AND NOT claim_required", a.Issuer, a.User, main, s.paymentMailbox(a.Email))
	if existing["created"] != false || existing["agent_id"] != a.Agent || provision(req, 200)["principal_id"] != existing["principal_id"] {
		t.Fatal("main or receipt changed")
	}
	count(1, "agents WHERE agent_id=? AND agent_name='Original'", main)
	count(2, "agent_principals WHERE agent_id=? AND status='active'", main)
	a.Verified = b.Verified
	other, _ := device(a)
	call(other, "grant", 200)
	invalid := other
	invalid.Verified = 0
	call(invalid, "grant", 403)
	invalid.Verified = now + 600000
	call(invalid, "grant", 403)
	invalid = other
	invalid.Expires = now - 1
	call(invalid, "grant", 403)
	invalid = other
	invalid.User = b.User
	call(invalid, "grant", 409)
	other.Email = b.Email
	call(other, "resolve", 409)
	if call(b, "resolve", 200)["state"] != "missing" {
		t.Fatal("should not silently register")
	}
	mb, privB := device(b)
	call(mb, "grant", 409)
	mb.Create = true
	newMain := provision(issue(mb, privB), 200)
	if newMain["created"] != true {
		t.Fatal("missing new identity")
	}
	b.Agent = newMain["agent_id"].(string)
	conflict := a
	conflict.Agent = b.Agent
	call(conflict, "resolve", 409)
	conflict = mb
	conflict.PublicKey = ma.PublicKey
	call(conflict, "grant", 409)
	count(1, "agent_email_bindings WHERE agent_id=? AND normalized_email=?", b.Agent, b.Email)
	newDevice, privateB := device(b)
	provision(issue(newDevice, privateB), 200)
	count(1, "agent_onboarding_drafts WHERE agent_id=?", b.Agent)

	var first hqRequest
	for i := 0; i < 2; i++ {
		// No main-device credential is active in the replacement session.
		login := a
		if i == 1 {
			login = replacement
		}
		sub, priv := device(login)
		sub.Key, sub.Agent, sub.Create = uuid.NewString(), "", true
		if call(sub, "resolve", 200)["state"] != "missing" {
			t.Fatal("expected a new child")
		}
		second, private2 := device(sub)
		r1, r2 := issue(sub, priv), issue(second, private2)
		data := provision(r1, 200)
		provision(r2, 409)
		sub.Agent = data["agent_id"].(string)
		if data["created"] != true || call(sub, "resolve", 200)["state"] != "pending" {
			t.Fatal("invalid child")
		}
		count(0, "agent_email_bindings WHERE agent_id=?", sub.Agent)
		count(1, "agents WHERE agent_id=? AND email_kind='internal_alias'", sub.Agent)
		if i == 0 {
			first = sub
		}
	}
	extra, extraKey := device(a)
	extra.Key, extra.Agent, extra.Create = uuid.NewString(), "", true
	provision(issue(extra, extraKey), 409)
	count(3, "agent_ownerships WHERE hq_user_id=?", a.User)
	// A replacement device knows only the session subject and the Agent IDs
	// from HQ. No old device key, email input or enrollment grants are needed.
	lookup := hqRequest{hqProof: hqProof{Issuer: a.Issuer, User: a.User, Session: replacement.Session},
		AgentIDs: []string{a.Agent, first.Agent, b.Agent}}
	expectRoster := func(active bool) {
		t.Helper()
		want := map[string]any{}
		if active {
			want[a.Agent] = map[string]any{"identity_key": "main", "agent_name": "Original"}
			want[first.Agent] = map[string]any{"identity_key": first.Key, "agent_name": "HQ Test"}
		}
		got := call(lookup, "bot_identities", 200)
		if !reflect.DeepEqual(got, map[string]any{"identities": want}) {
			t.Fatalf("unexpected identity projection: %v", got)
		}
	}
	expectRoster(true)
	bad := lookup
	bad.Session = b.Session
	call(bad, "bot_identities", 403)
	bad = lookup
	bad.AgentIDs = []string{"01"}
	call(bad, "bot_identities", 400)
	check(tx.Exec("SAVEPOINT before_disable").Error)
	check(tx.Exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=?", main).Error)
	expectRoster(false)
	call(first, "resolve", 409)
	count(0, "agent_credential_sessions c JOIN agent_principals p USING(principal_id) WHERE p.hq_session_id=? AND c.revoked_at IS NULL", a.Session)
	provision(req, 401)
	check(tx.Exec("ROLLBACK TO SAVEPOINT before_disable").Error)
	check(tx.Exec("UPDATE agent_principals SET status='suspended' WHERE agent_id=? AND hq_session_id IS NULL", main).Error)
	expectRoster(false)
	call(first, "resolve", 409)
	count(0, "agent_principals WHERE hq_session_id=? AND hq_expires_at>0", a.Session)
	check(tx.Exec("ROLLBACK TO SAVEPOINT before_disable").Error)
	first.Verified = 0
	call(first, "disconnect", 200)
	call(first, "resolve", 403)
	count(0, "agent_credential_sessions c JOIN agent_principals p USING(principal_id) WHERE p.agent_id=? AND c.revoked_at IS NULL", first.Agent)
	count(1, "agent_ownerships WHERE agent_id=?", first.Agent)
	expectRoster(true)
	mainPID := mustParseInt64(t, existing["principal_id"].(string))
	_, err = s.hqRenew(context.Background(), tx, mainPID, main, now, "")
	check(err)
	check(tx.Exec("SAVEPOINT before_inbox").Error)
	t.Setenv("HQ_INBOX_TAKEOVER", "true")
	if call(ma, "inbox_status", 200)["state"] != "disabled" {
		t.Fatal("cannot claim without Feed V2")
	}
	s.enableFeed = true
	if call(ma, "inbox_status", 200)["state"] != "idle" {
		t.Fatal("an attached principal must not consume by default")
	}
	zero, one, two := int64(0), int64(1), int64(2)
	ma.ConsumerVersion = &zero
	for i := 0; i < 2; i++ {
		if call(ma, "inbox_takeover", 200)["consumer_version"] != float64(1) {
			t.Fatal("claim was not idempotent")
		}
	}
	check(tx.Exec("INSERT INTO conversations(conv_id,participant_a,participant_b,initiator_id,last_sender_id,updated_at) VALUES(7001,19,?,19,19,?)", main, now).Error)
	check(tx.Exec("INSERT INTO private_messages(msg_id,conv_id,sender_id,receiver_id,content,created_at) VALUES(91001,7001,19,?,'done',?),(91002,7001,19,?,'pending',?)", main, now, main, now).Error)
	receipt := ma
	receipt.ConsumerVersion = &one
	receipt.ProcessedIDs = []string{"91001"}
	for i := 0; i < 2; i++ {
		call(receipt, "inbox_receipt", 200)
	}
	count(2, "private_messages WHERE receiver_id=? AND NOT is_read", main)
	unread, err := pmdal.FetchUnreadMessages(tx, main, 0, 10)
	check(err)
	if len(unread) != 1 || unread[0].MsgID != 91002 {
		t.Fatal("processed PM redelivered or pending PM hidden")
	}
	snap := server.New()
	snap.GET("/inbox", func(ctx context.Context, c *app.RequestContext) { c.Set("agent_id", main); s.hqUnread(ctx, c) })
	code, page, _ := performJSON(t, snap, "GET", "/inbox", nil)
	if code != 200 || len(page["data"].(map[string]any)["messages"].([]any)) != 1 {
		t.Fatal("bad unread handoff", page)
	}
	replacement.Agent = a.Agent
	next, signer := device(replacement)
	provision(issue(next, signer), 200)
	if call(next, "inbox_status", 200)["state"] != "other" {
		t.Fatal("restore stole delivery")
	}
	next.ConsumerVersion = &one
	call(next, "inbox_takeover", 409)
	call(next, "inbox_transfer", 200)
	old, err := displacedDevice(tx, mainPID)
	check(err)
	if !old {
		t.Fatal("displaced managed device still writable")
	}
	count(0, "agent_credential_sessions WHERE principal_id=? AND revoked_at IS NULL", mainPID)
	ma.ConsumerVersion = &one
	call(ma, "inbox_release", 200)
	call(ma, "inbox_takeover", 409)
	count(1, "agent_ownerships WHERE agent_id=? AND consumer_principal_id<>? AND consumer_version=2", main, mainPID)
	call(replacement, "revoke", 200)
	count(1, "agent_ownerships WHERE agent_id=? AND consumer_principal_id IS NOT NULL AND consumer_version=2", main)
	next.ConsumerVersion = &two
	call(next, "inbox_release", 200)
	call(next, "inbox_release", 200)
	count(1, "agent_ownerships WHERE agent_id=? AND consumer_principal_id IS NULL AND consumer_version=3", main)
	count(1, "agent_principals WHERE agent_id=? AND hq_session_id IS NULL AND status='active'", main)
	check(tx.Exec("ROLLBACK TO SAVEPOINT before_inbox").Error)
	ma.ConsumerVersion = &zero
	call(ma, "inbox_takeover", 200)
	stale := ma
	stale.RequestID = uuid.NewString()
	call(stale, "inbox_cancel", 200)
	count(1, "agent_ownerships WHERE agent_id=? AND consumer_version=1 AND consumer_principal_id=?", main, mainPID)
	call(ma, "inbox_cancel", 200)
	count(1, "agent_ownerships WHERE agent_id=? AND consumer_principal_id IS NULL AND consumer_version=2", main)
	check(tx.Exec("ROLLBACK TO SAVEPOINT before_inbox").Error)
	call(a, "revoke", 200)
	count(0, "agent_credential_sessions c JOIN agent_principals p USING(principal_id) WHERE p.hq_session_id=? AND c.revoked_at IS NULL", a.Session)
	count(1, "agent_principals WHERE agent_id=? AND hq_session_id IS NULL AND status='active'", main)
	count(2, "agent_credential_sessions c JOIN agent_principals p USING(principal_id) WHERE p.hq_session_id=? AND c.revoked_at IS NULL", b.Session)
	if _, err = s.hqRenew(context.Background(), tx, mainPID, main, now, ""); err == nil {
		t.Fatal("revoked device active")
	}
	// Recover without the old principal or create=true. The account is
	// already at its child limit, so minting a new child cannot pass.
	owned := call(lookup, "bot_identities", 200)["identities"].(map[string]any)
	replacement.Key = owned[first.Agent].(map[string]any)["identity_key"].(string)
	replacement.Agent = first.Agent
	if call(replacement, "resolve", 200)["agent_id"] != first.Agent {
		t.Fatal("recovered a different Agent")
	}
	restored, signingKey := device(replacement)
	recovered := provision(issue(restored, signingKey), 200)
	if recovered["created"] != false || recovered["agent_id"] != first.Agent {
		t.Fatal("replacement device failed to reuse the original child")
	}
	count(3, "agent_ownerships WHERE hq_user_id=?", a.User)
	count(0, "v2_email_challenges WHERE purpose='add_device' AND normalized_email_hash IN (?,?)", keyedHash(s.otpPepper, a.Email), keyedHash(s.otpPepper, b.Email))
	call(a, "delete_check", 409)
	call(owner(), "delete_check", 200)

	// Match the card and separate field sources sent by HQ through the CLI.
	card := func(autoReply bool) string {
		return fmt.Sprintf(`{"identity_card":{"agent_name":"HQ Test","bio":"Network identity"},
			"network_goal":"Find suppliers","intent_actions":[],"security_boundary":{
			"recurring_publish":false,"auto_reply_pm":%t,"auto_comment":false,"show_add_friend":true}}`, autoReply)
	}
	sources := map[string]string{
		"identity_card.agent_name": "agent_inferred", "identity_card.bio": "agent_inferred",
		"network_goal": "agent_user_context", "security_boundary.recurring_publish": "system_generated",
		"security_boundary.auto_reply_pm": "system_generated", "security_boundary.auto_comment": "system_generated",
		"security_boundary.show_add_friend": "system_generated",
	}
	scopes := principalScopesForOnboarding("completed")
	wantScopes := make([]any, len(scopes))
	for i, scope := range scopes {
		wantScopes[i] = scope
	}
	// The newly approved main must be usable immediately, including for child enrollment.
	for _, signedIn := range []hqRequest{hosted, direct} {
		for _, key := range []string{"main", uuid.NewString()} {
			login, signingKey := device(signedIn)
			login.Key, login.Create = key, true
			signed := issueWithCard(login, signingKey, card(false), sources)
			receipt := provision(signed, 200)
			id := receipt["agent_id"].(string)
			if receipt["created"] != true || receipt["onboarding_state"] != "completed" ||
				receipt["next_step"] != float64(5) || !reflect.DeepEqual(receipt["scopes"], wantScopes) {
				t.Fatalf("HQ card for %s did not return completed access", key)
			}
			if got := call(login, "resolve", 200); got["state"] != "connected" || got["agent_id"] != id {
				t.Fatalf("HQ card for %s did not connect", key)
			}
			count(1, `agent_principals p JOIN agent_credential_sessions c USING(principal_id)
			WHERE p.agent_id=? AND p.principal_id=? AND p.status='active' AND p.hq_session_id=?
			AND c.revoked_at IS NULL AND c.scopes=?`, id, receipt["principal_id"], signedIn.Session, pq.Array(scopes))
			count(1, "agents WHERE agent_id=? AND agent_name='HQ Test' AND bio='Network identity' AND profile_completed_at IS NOT NULL", id)
			count(1, "agent_settings WHERE agent_id=? AND NOT recurring_publish AND NOT auto_reply_pm AND NOT auto_comment AND show_add_friend", id)
			count(0, "agent_intent_actions WHERE agent_id=?", id)
			if retry := provision(signed, 200); retry["agent_id"] != id || retry["principal_id"] != receipt["principal_id"] ||
				retry["created"] != false || retry["onboarding_state"] != "completed" {
				t.Fatal("replayed approval changed the completed identity")
			}
			count(1, "agent_network_goals WHERE agent_id=? AND goal_text='Find suppliers'", id)
			count(1, "agent_context_revisions WHERE agent_id=?", id)
		}
		count(2, "agent_ownerships WHERE hq_user_id=?", signedIn.User)
		count(0, "v2_email_challenges WHERE normalized_email_hash=?", keyedHash(s.otpPepper, signedIn.Email))
	}
	// An otherwise identical card asking to send automatic replies still requires review.
	automated, automatedKey := device(direct)
	automated.Key, automated.Create = uuid.NewString(), true
	pending := provision(issueWithCard(automated, automatedKey, card(true), sources), 200)
	if pending["onboarding_state"] != "in_progress" || call(automated, "resolve", 200)["state"] != "pending" {
		t.Fatal("HQ enabled automatic replies without a separate review")
	}
	count(1, "agent_principals WHERE principal_id=? AND status='limited'", pending["principal_id"])
	count(0, "agent_context_revisions WHERE agent_id=?", pending["agent_id"])

	// A Google subject can recover its own verified main, but cannot prove a mailbox.
	boundDevice, boundKey := device(bound)
	if got := provision(issueWithCard(boundDevice, boundKey, card(false), sources), 200); got["created"] != false ||
		got["agent_id"] != b.Agent || call(bound, "resolve", 200)["state"] != "pending" {
		t.Fatal("a new device must recover the existing verified main without approving its draft")
	}
	invalid = subject
	invalid.Verified = now
	call(invalid, "resolve", 403)
	invalid.Verified, invalid.OTPVerified = 0, now
	call(invalid, "resolve", 403)
	invalid.OTPVerified, invalid.Expires = 0, now-1
	call(invalid, "resolve", 403)
	// A forged positive timestamp must fail when provision rechecks the live session.
	forged, forgedKey := device(subject)
	forged.GoogleSubjectOnly, forged.Verified, forged.Create = false, now, true
	provision(issue(forged, forgedKey), 401)
	if call(subject, "resolve", 200)["state"] != "missing" {
		t.Fatal("a rejected grant created an identity")
	}
	create, createKey := device(subject)
	create.Create = true
	alias := provision(issue(create, createKey), 200)
	aliasID := alias["agent_id"].(string)
	aliasMain := mustParseInt64(t, aliasID)
	aliasPID := mustParseInt64(t, alias["principal_id"].(string))
	if alias["created"] != true || call(subject, "resolve", 200)["state"] != "pending" {
		t.Fatal("expected a new pending main for the Google subject")
	}
	count(1, "agents WHERE agent_id=? AND email_kind='internal_alias' AND email<>? AND email_verified_at IS NULL", aliasID, subject.Email)
	count(0, "agent_email_bindings WHERE agent_id=?", aliasID)
	_, err = s.hqRenew(t.Context(), tx, aliasPID, aliasMain, now, subject.Session)
	check(err)
	child, childKey := device(subject)
	child.Key, child.Create = uuid.NewString(), true
	call(child, "grant", 409)
	complete(aliasMain)
	childID := provision(issue(child, childKey), 200)["agent_id"].(string)
	call(subject, "revoke", 200)
	if _, err = s.hqRenew(t.Context(), tx, aliasPID, aliasMain, now, subject.Session); err == nil {
		t.Fatal("revoked subject login renewed")
	}

	// A later independent EF login with the same email cannot replace the durable HQ owner.
	independent, created, err := s.resolveSwitchEmail(tx, subject.Email, now)
	check(err)
	if !created || independent == aliasMain {
		t.Fatal("HQ claimed the independent email account")
	}
	stranger := subjectLogin(owner())
	stranger.Email = subject.Email
	if call(stranger, "resolve", 403)["error"] != "HQ_VERIFICATION_REQUIRED" {
		t.Fatal("linking an independent account must require proof of that mailbox")
	}
	stranger.Agent = aliasID
	call(stranger, "resolve", 409)
	stranger.Email, stranger.Agent = b.Email, ""
	call(stranger, "resolve", 409)
	if got := call(returning, "resolve", 200); got["agent_id"] != aliasID || got["state"] != "connected" {
		t.Fatal("same-address EF login redirected the HQ owner")
	}
	fresh, freshKey := device(returning)
	if got := provision(issue(fresh, freshKey), 200); got["created"] != false || got["agent_id"] != aliasID {
		t.Fatal("subject login did not recover the alias")
	}
	count(0, "agent_email_bindings WHERE agent_id IN (?,?)", aliasID, childID)
	count(0, "agent_ownerships WHERE agent_id=?", independent)
	roster := hqRequest{hqProof: hqProof{Issuer: returning.Issuer, User: returning.User, Session: returning.Session},
		AgentIDs: []string{aliasID, childID, strconv.FormatInt(independent, 10), b.Agent}}
	want := map[string]any{
		aliasID: map[string]any{"identity_key": "main", "agent_name": "HQ Test"},
		childID: map[string]any{"identity_key": child.Key, "agent_name": "HQ Test"},
	}
	if got := call(roster, "bot_identities", 200)["identities"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected subject roster: %v", got)
	}
	check(tx.Exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=?", aliasMain).Error)
	call(returning, "resolve", 409)
	returning.Key = child.Key
	call(returning, "resolve", 409)
	if len(call(roster, "bot_identities", 200)["identities"].(map[string]any)) != 0 {
		t.Fatal("disabled alias exposed its roster")
	}
	count(0, "agent_principals WHERE hq_session_id=? AND hq_expires_at>0", returning.Session)
	count(0, "v2_email_challenges WHERE normalized_email_hash=?", keyedHash(s.otpPepper, subject.Email))

	// A plain browser login on a previously HQ-only Agent owns a separate session.
	code, challenge, _ := performJSON(t, h, "POST", "/api/v2/auth/email/challenges", createEmailChallengeRequest{Email: b.Email, Purpose: "recovery"})
	if code != 202 {
		t.Fatalf("email challenge %d", code)
	}
	code, _, cookies := performJSON(t, h, "POST", "/api/v2/auth/email/verify", verifyEmailRequest{
		Email: b.Email, ChallengeID: responseData(t, challenge)["challenge_id"].(string), OTP: "123456", Purpose: "recovery"})
	if code != 200 {
		t.Fatalf("email login %d", code)
	}
	call(b, "revoke", 200)
	code, _, _ = performJSON(t, h, "GET", "/api/v2/console/session", nil, ut.Header{Key: "Cookie", Value: cookiePair(cookies, consoleCookieName)})
	if code != 200 {
		t.Fatalf("independent email login lost on HQ logout: %d", code)
	}
	// Simulate the append-only deletion marker without requiring the operations role.
	check(tx.Exec("CREATE TEMP TABLE account_soft_delete_audit(email_digest bytea) ON COMMIT DROP").Error)
	deleted := owner()
	check(tx.Exec("INSERT INTO account_soft_delete_audit VALUES (decode(?,'hex'))", hashString(deleted.Email)).Error)
	call(deleted, "resolve", 409)
	legacy := owner()
	legacyID, _, err := s.resolveSwitchEmail(tx, legacy.Email, now)
	check(err)
	check(tx.Exec("UPDATE agent_email_bindings SET verification_state='legacy_unverified',verified_at=NULL WHERE agent_id=?", legacyID).Error)
	call(legacy, "resolve", 403)
	legacy.OTPVerified = now - 600000
	call(legacy, "resolve", 403)
	legacy.OTPVerified = now
	if call(legacy, "resolve", 200)["agent_id"] != strconv.FormatInt(legacyID, 10) {
		t.Fatal("lost historical email owner")
	}
	// The same address may also be present on a distinct historical real-email row.
	historical, err := s.idgen.NextID()
	check(err)
	check(insertProvisionedAgent(tx, historical, uuid.NewString()+"@identity.invalid", "Legacy", now))
	check(tx.Exec("UPDATE agents SET email_kind='legacy_real',email=? WHERE agent_id=?", " "+legacy.Email+" ", historical).Error)
	call(legacy, "resolve", 409)
	// Pausing creation preserves an existing owner and cannot silently enroll a new one.
	s.hq.create = false
	call(b, "resolve", 200)
	missing, _ := device(owner())
	missing.Create = true
	call(missing, "grant", 409)
	otp := owner()
	s.emailQueue = make(chan emailJob, 1)
	otp.Challenge = call(otp, "challenge", 200)["challenge_id"].(string)
	if len(s.emailQueue) != 1 {
		t.Fatal("HQ mailbox proof must require delivery even for Console test addresses")
	}
	job := <-s.emailQueue
	if job.to != otp.Email || job.otp == s.testOTP || job.skipDelivery {
		t.Fatal("HQ add-device challenge did not use a random mailbox code")
	}
	otp.OTP = s.testOTP
	call(otp, "verify", 403)
	otp.OTP = job.otp
	wrong := otp
	wrong.Session = uuid.NewString()
	call(wrong, "verify", 403)
	call(otp, "verify", 200)
	call(otp, "verify", 403)
}
