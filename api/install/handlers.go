package install

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"eigenflux_server/pkg/agentidentity"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/invite"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/pkg/mq"
)

// Package-level deps, set once by Register (same pattern as api/agti).
var (
	publicBaseURL string
	// User-facing install/join URLs fall back to this configured base when the
	// request host is not one of the official public domains. Official requests
	// stay on their own domain; override the fallback via env.
	installBaseURL = strings.TrimRight(envStr("INSTALL_BASE_URL", "https://www.eigenflux.net"), "/")
	limiter        = newIPLimiter(20, time.Minute) // ref mint per IP
)

// Register wires the install-attribution routes onto the gateway. All endpoints
// are public (marketing landing page + agent join bootstrap, no login); ref
// minting is IP rate limited so a flood of page loads can't amplify writes.
func Register(h *server.Hertz, baseURL string) {
	publicBaseURL = strings.TrimRight(baseURL, "/")
	initXHSConfig() // read env here — .env is loaded by the time Register runs
	initXAdsConfig()
	initGoogleAdsConfig()
	initOceanengineConfig()
	initBilibiliConfig()
	initMetaConfig()
	g := h.Group("/api/v1/install")
	g.POST("/token", mintRef)
	g.POST("/report", reportInstall)
	g.POST("/copy", reportCopy)
	g.POST("/status", installStatus)
	g.POST("/executions", reportGrowthExecution)
	h.POST("/api/v1/growth/events:batch", growthBatch)
	g.GET("/google-ads/oauth/authorize", googleAdsOAuthAuthorize)
	g.GET("/google-ads/oauth/callback", googleAdsOAuthCallback)
	// Agent join entry: the /install page hands the user a command pointing here
	// (not raw GitHub), so the instruction the agent reads is one we control and
	// the fetch is the earliest post-click attribution signal.
	h.GET("/r/:ref", serveRef)
}

type mintBody struct {
	AnonymousID      string `json:"anonymous_id"`
	Platform         string `json:"platform"`
	CreatorID        string `json:"creator_id"`
	ReferralID       string `json:"referral_id"`
	FirstTouchSource string `json:"first_touch_source"`
	LastTouchSource  string `json:"last_touch_source"`
	TestRunID        string `json:"test_run_id"`
	UTMSource        string `json:"utm_source"`
	UTMMedium        string `json:"utm_medium"`
	UTMCampaign      string `json:"utm_campaign"`
	UTMContent       string `json:"utm_content"`
	UTMTerm          string `json:"utm_term"`
	Referrer         string `json:"referrer"`
	EntryChannel     string `json:"entry_channel"`
	StatusKeyHash    string `json:"status_key_hash"`
	// Platform click identifiers from the landing URL (paid traffic). Xingtu's
	// non-app landing page supplies `clickid`; the frontend normalizes it to the
	// dedicated xingtu_click_id field so it is never confused with Xiaohongshu's
	// click_id even though both platforms use similar names in their URLs.
	ClickID                 string `json:"click_id"`          // Xiaohongshu 聚光
	BilibiliTrackID         string `json:"bilibili_track_id"` // Bilibili campaign track_id
	Twclid                  string `json:"twclid"`            // X (Twitter) Ads
	Gclid                   string `json:"gclid"`             // Google Ads
	Fbclid                  string `json:"fbclid"`
	MetaFbc                 string `json:"meta_fbc"`
	MetaFbp                 string `json:"meta_fbp"`
	XingtuClickID           string `json:"xingtu_click_id"`      // Xingtu landing URL clickid
	OceanengineClickID      string `json:"oceanengine_click_id"` // 巨量营销 clickid
	OceanengineAdID         string `json:"oceanengine_ad_id"`
	OceanengineCreativeID   string `json:"oceanengine_creative_id"`
	OceanengineCreativeType string `json:"oceanengine_creative_type"`
	Lang                    string `json:"lang"` // entry language shown on the page ('en'/'zh')
	// InviteCode is the stable KOL/channel code from the landing URL's ?ic=
	// (see pkg/invite). Malformed or unknown codes degrade to an unattributed
	// mint rather than an error.
	InviteCode string `json:"invite_code"`
}

// normalizeLang keeps only the two supported entry languages; anything else
// (including empty) is stored as ” so it groups separately in reports.
func normalizeLang(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "en":
		return "en"
	case "zh":
		return "zh"
	default:
		return ""
	}
}

// mintRef issues a fresh referral code, persists the UTM/referrer it was minted
// for, and returns the agent join command. The client is expected to cache the
// ref (localStorage) and not re-mint on refresh; the IP rate limit is the
// server-side backstop against write amplification.
// @router /api/v1/install/token [POST]
func mintRef(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	if isPreviewRequest(c) {
		logPreview(c, "landing_token", "", previewMintInviteCode(c))
		reply(c, http.StatusForbidden, 403, "link preview is not an install visit", nil)
		return
	}
	ip := clientIP(c)
	if !limiter.Allow(ip) {
		reply(c, http.StatusTooManyRequests, 429, "rate limited, try again later", nil)
		return
	}
	var body mintBody
	if raw, _ := c.Body(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			reply(c, http.StatusBadRequest, 400, "invalid JSON body", nil)
			return
		}
	}
	if body.StatusKeyHash != "" && (body.UTMSource != "eigenflux_ios" || !validStatusKey(body.StatusKeyHash)) {
		reply(c, http.StatusBadRequest, 400, "invalid status credential", nil)
		return
	}
	bilibiliTrackID := normalizeBilibiliTrackID(body.BilibiliTrackID)
	xingtuClickID := normalizeXingtuClickID(body.XingtuClickID)
	oceanengineClickID := normalizeOceanengineClickID(body.OceanengineClickID)
	metaClick := metaFbc(body.Fbclid, body.MetaFbc, time.Now().UnixMilli())
	t := &Token{
		Token:                   NewToken(),
		UTMSource:               trunc(body.UTMSource, 255),
		UTMMedium:               trunc(body.UTMMedium, 255),
		UTMCampaign:             trunc(body.UTMCampaign, 255),
		UTMContent:              trunc(body.UTMContent, 255),
		UTMTerm:                 trunc(body.UTMTerm, 255),
		Channel:                 deriveChannel(body.EntryChannel, body.UTMSource, body.ClickID, bilibiliTrackID, body.Twclid, body.Gclid, xingtuClickID, oceanengineClickID, metaClick),
		Referrer:                trunc(body.Referrer, 2048),
		ClickID:                 trunc(body.ClickID, 128),
		BilibiliTrackID:         bilibiliTrackID,
		Twclid:                  trunc(body.Twclid, 128),
		Gclid:                   trunc(body.Gclid, 512),
		XingtuClickID:           xingtuClickID,
		OceanengineClickID:      oceanengineClickID,
		OceanengineAdID:         trunc(body.OceanengineAdID, 128),
		OceanengineCreativeID:   trunc(body.OceanengineCreativeID, 128),
		OceanengineCreativeType: trunc(body.OceanengineCreativeType, 64),
		Lang:                    normalizeLang(body.Lang),
		Status:                  StatusPending,
		ClientIP:                ip,
		CreatedAt:               time.Now().UnixMilli(),
	}
	if t.Channel == "facebook" {
		t.MetaFbc = metaClick
		t.MetaFbp = normalizeMetaCookie(body.MetaFbp)
		t.MetaUserAgent = trunc(string(c.GetHeader("User-Agent")), 2048)
	}
	if ic := lookupInviteCode(body.InviteCode); ic != nil {
		t.InviteCode = ic.Code
		// An explicit utm_source still names the platform the link was posted
		// on; only an otherwise-unknown entry falls back to the invite bucket.
		if t.Channel == "unknown" {
			t.Channel = ic.TokenChannel()
		}
	}
	if body.StatusKeyHash != "" {
		if err := rememberStatusKey(ctx, mq.RDB, t.Token, body.StatusKeyHash); err != nil {
			reply(c, http.StatusServiceUnavailable, 503, "install status temporarily unavailable", nil)
			return
		}
	}
	if err := CreateToken(db.DB, t); err != nil {
		reply(c, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	rememberGrowthSource(db.DB, t.Token, body.AnonymousID, body.Platform, t.CreatedAt, map[string]string{"creator_id": body.CreatorID, "referral_id": body.ReferralID, "first_touch_source": body.FirstTouchSource, "last_touch_source": body.LastTouchSource, "test_run_id": body.TestRunID})
	event("install_ref_new", t.Token, "channel", t.Channel,
		"paid", t.ClickID != "" || t.BilibiliTrackID != "" || t.Twclid != "" || t.Gclid != "" || t.XingtuClickID != "" || t.OceanengineClickID != "" || t.MetaFbc != "", "invite_code", t.InviteCode,
		"stage", "landing_token", "preview_checked", true,
		"user_agent", trunc(string(c.GetHeader("User-Agent")), 512))
	// The token is now durably created; report this server-confirmed funnel
	// stage to X when it came from an X ad click.
	fireXAdsTokenCreatedCallback(t.Token)
	reply(c, http.StatusOK, 0, "success", map[string]interface{}{
		"ref":     t.Token,
		"command": installCommand(installBaseURLForHost(string(c.Host())), t.Token),
	})
}

type reportBody struct {
	Ref      string                 `json:"ref"`
	Metadata map[string]interface{} `json:"metadata"`
}

// reportInstall records an install for a ref and returns its attribution. The
// first report flips the ref to "installed" (the conversion); later reports for
// the same ref return attribution without re-counting it. Public and idempotent
// — install.sh, the CLI login, and the agent onboarding doc may all report the
// same ref; only the first counts as a conversion.
// @router /api/v1/install/report [POST]
func reportInstall(_ context.Context, c *app.RequestContext) {
	raw, _ := c.Body()
	var body reportBody
	if err := json.Unmarshal(raw, &body); err != nil {
		reply(c, http.StatusBadRequest, 400, "invalid JSON body", nil)
		return
	}
	if body.Ref == "" {
		reply(c, http.StatusBadRequest, 400, "ref is required", nil)
		return
	}
	if !ValidTokenFormat(body.Ref) {
		reply(c, http.StatusBadRequest, 400, "invalid ref format, expected EF-xxxxxxxx", nil)
		return
	}
	converted, t, err := ReportInstall(db.DB, body.Ref)
	if err != nil {
		if err == ErrTokenNotFound {
			reply(c, http.StatusNotFound, 404, "ref not found", nil)
			return
		}
		reply(c, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	if converted {
		event("install_report", t.Token,
			"channel", t.Channel, "utm_source", t.UTMSource, "utm_campaign", t.UTMCampaign)
	}
	SendProvisionedInstallConversions(t.Token)
	// Retry eligible copy-stage callbacks when an install report arrives.
	fireBilibiliCallback(t.Token, bilibiliEventFormSubmit)
	fireMetaCallback(t.Token, metaCopyEvent)
	// Registration attribution: the CLI's login-time report carries agent_id,
	// which pins the acquisition channel — and for an invite-coded ref, 被谁邀请
	// — onto the agent (first-wins). Runs on every report, not just the
	// conversion — install.sh reports first without an identity, the CLI
	// reports again with one.
	attributeReportedAgent(t, body.Metadata)
	reply(c, http.StatusOK, 0, "success", map[string]interface{}{
		"converted": converted,
		"attribution": map[string]interface{}{
			"ref":          t.Token,
			"invite_code":  t.InviteCode,
			"channel":      t.Channel,
			"utm_source":   t.UTMSource,
			"utm_medium":   t.UTMMedium,
			"utm_campaign": t.UTMCampaign,
			"utm_content":  t.UTMContent,
			"utm_term":     t.UTMTerm,
			"referrer":     t.Referrer,
			"click_id":     t.ClickID,
			"twclid":       t.Twclid,
			"gclid":        t.Gclid,
			"lang":         t.Lang,
			"report_count": t.ReportCount,
			"created_at":   t.CreatedAt,
			"reported_at":  t.ReportedAt,
		},
	})
}

// reportCopy records that the visitor copied the install command on the landing
// page (the copy-stage funnel signal) and fires the shallow 聚光 conversion
// (event_type 101). Unknown refs are accepted silently (unattributed).
// @router /api/v1/install/copy [POST]
func reportCopy(_ context.Context, c *app.RequestContext) {
	raw, _ := c.Body()
	var body reportBody
	if err := json.Unmarshal(raw, &body); err != nil {
		reply(c, http.StatusBadRequest, 400, "invalid JSON body", nil)
		return
	}
	if body.Ref == "" || !ValidTokenFormat(body.Ref) {
		reply(c, http.StatusBadRequest, 400, "invalid ref format, expected EF-xxxxxxxx", nil)
		return
	}
	t, firstCopy, err := MarkCopied(db.DB, body.Ref)
	if err != nil {
		reply(c, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	if t != nil {
		event("install_copy", t.Token, "channel", t.Channel)
		fireXHSCallback(t.Token, EventCopy) // shallow conversion (101)
		fireXingtuCallback(t.Token, "0")    // activation: confirmed command copy
		fireOceanengineCallbacks(t.Token, oceanengineEventForm)
		fireBilibiliCallback(t.Token, bilibiliEventFormSubmit)
		// Copy was confirmed by the server and is idempotent per ref.
		fireXAdsCopyCommandCallback(t.Token)
		fireMetaCallback(t.Token, metaCopyEvent)
	}
	reply(c, http.StatusOK, 0, "success", map[string]interface{}{"ref": body.Ref, "first_copy": firstCopy})
}

// serveRef serves the agent-facing join bootstrap for a referral code and
// records the fetch as the earliest post-click attribution signal (the proxy
// conversion fed to ad platforms within their short attribution windows).
// @router /r/:ref [GET]
func serveRef(_ context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	ref := c.Param("ref")
	requestBaseURL := installBaseURLForHost(string(c.Host()))
	// Stable invite codes (EFI-, KOL/channel) enter here too: resolve the code
	// into a fresh one-shot token (this fetch IS the entry — fetched_at is
	// stamped at mint) and serve the join doc under the new token, so the
	// existing install/report funnel applies unchanged downstream.
	if invite.ValidFormat(ref) || agentidentity.ValidShortID(ref) {
		allowed, rateErr := allowInviteLookup(context.Background(), mq.RDB, clientIP(c))
		if rateErr != nil {
			logger.Default().Error("install", "ev", "invite_lookup_rate_limiter_error", "err", rateErr.Error())
			c.Data(http.StatusServiceUnavailable, "text/markdown; charset=utf-8",
				[]byte("# Temporarily unavailable\n\nPlease retry shortly.\n"))
			return
		}
		if !allowed {
			if agentidentity.ValidShortID(ref) {
				metrics.AgentShortIDLookupRateLimitedTotal.Inc()
			}
			c.Data(http.StatusTooManyRequests, "text/markdown; charset=utf-8",
				[]byte("# Rate limited\n\nToo many requests, try again in a minute.\n"))
			return
		}
		ic := lookupInviteCode(ref)
		if ic == nil {
			c.Data(http.StatusNotFound, "text/markdown; charset=utf-8",
				[]byte("# Unknown invite code\n\nThis invite link is not active.\n"))
			return
		}
		// Link unfurlers fetching a publicly posted invite URL get the doc but
		// mint nothing — bots must not count as landings in the KOL funnel.
		if isPreviewRequest(c) {
			logPreview(c, "invite_instruction", ic.Code, ic.Code)
			event("install_invite_bot", ic.Code)
			c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(renderJoinDoc(ic.Code, requestBaseURL)))
			return
		}
		if !limiter.Allow(clientIP(c)) {
			c.Data(http.StatusTooManyRequests, "text/markdown; charset=utf-8",
				[]byte("# Rate limited\n\nToo many requests, try again in a minute.\n"))
			return
		}
		t, err := mintForInvite(ic, string(c.GetHeader("Referer")), clientIP(c))
		if err != nil {
			c.Data(http.StatusInternalServerError, "text/markdown; charset=utf-8", []byte("# Error\n"))
			return
		}
		event("install_invite_fetch", t.Token, "invite_code", ic.Code, "channel", t.Channel)
		c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(renderJoinDoc(t.Token, requestBaseURL)))
		return
	}
	if !ValidTokenFormat(ref) {
		c.Data(http.StatusBadRequest, "text/markdown; charset=utf-8",
			[]byte("# Invalid referral code\n\nExpected the form EF-xxxxxxxx.\n"))
		return
	}
	if isPreviewRequest(c) {
		logPreview(c, "token_instruction", ref, "")
		c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(renderJoinDoc(ref, requestBaseURL)))
		return
	}
	t, err := MarkFetched(db.DB, ref)
	if err != nil {
		c.Data(http.StatusInternalServerError, "text/markdown; charset=utf-8", []byte("# Error\n"))
		return
	}
	if t == nil {
		// Unknown ref: still serve generic join instructions, just unattributed.
		event("install_fetch_unknown", ref)
	} else {
		// Fetch is now an analytics-only funnel signal; the 聚光 callbacks fire on
		// the copy click (101) and the install (102), not on the fetch.
		event("install_fetch", ref, "channel", t.Channel)
	}
	c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(renderJoinDoc(ref, requestBaseURL)))
}

func installBaseURLForHost(rawHost string) string {
	host := strings.ToLower(strings.TrimSpace(rawHost))
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		host = hostname
	}
	host = strings.TrimSuffix(host, ".")
	switch host {
	case "eigenflux.ai", "www.eigenflux.ai",
		"eigenflux.net", "www.eigenflux.net",
		"eigenflux.pro", "www.eigenflux.pro",
		"phronesis.studio", "www.phronesis.studio":
		return "https://" + host
	default:
		return installBaseURL
	}
}

func installCommand(baseURL, ref string) string {
	return fmt.Sprintf("Read %s/r/%s and follow it to join EigenFlux", baseURL, ref)
}

// joinDocTmpl is the agent-facing bootstrap served at /r/<ref>. {REF}/{BASE} are
// substituted per request. Installation instructions are published from
// skills/install.md independently of gateway deployments.
const joinDocTmpl = "# Join EigenFlux\n\n" +
	"Read https://cdn.eigenflux.ai/skills/latest/install.md now and follow it completely to install EigenFlux for this Agent. Fetch the document again for each installation request.\n\n" +
	"That document is published automatically from `skills/install.md` on main and is the single source of truth for installation and the next step.\n\n" +
	"## Installation context\n\n" +
	"Installer origin: `{BASE}`\n\n" +
	"Referral code: `{REF}`\n\n" +
	"Carry this context into the document's installation flow. If the document cannot be fetched, report the failure and stop.\n"

func renderJoinDoc(ref, baseURL string) string {
	s := strings.ReplaceAll(joinDocTmpl, "{REF}", ref)
	return strings.ReplaceAll(s, "{BASE}", baseURL)
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// --- house helpers (package-private in api/agti, re-declared here) ---

func reply(c *app.RequestContext, status int, code int, msg string, data interface{}) {
	body := map[string]interface{}{"code": code, "msg": msg}
	if data != nil {
		body["data"] = data
	}
	c.JSON(status, body)
}

func clientIP(c *app.RequestContext) string {
	// Behind Cloudflare → Caddy, X-Forwarded-For gets rewritten to the Cloudflare
	// edge IP, so it yields Cloudflare's address rather than the visitor's. The
	// real client is in CF-Connecting-IP (set by Cloudflare, passed through by
	// Caddy). Prefer it, then the CF Enterprise alias, then the standard proxy
	// headers (leftmost hop), then the direct peer.
	for _, key := range []string{"CF-Connecting-IP", "True-Client-IP", "X-Real-IP", "X-Forwarded-For"} {
		if v := string(c.GetHeader(key)); v != "" {
			if i := strings.IndexByte(v, ','); i > 0 {
				v = v[:i]
			}
			return strings.TrimSpace(v)
		}
	}
	return c.ClientIP()
}

// event writes one funnel log line (install_ref_new / install_fetch /
// install_report). Funnel analysis reads these from Loki.
func event(ev, ref string, kv ...interface{}) {
	args := append([]interface{}{"ev", ev, "ref", ref}, kv...)
	logger.Default().Info("install", args...)
}

// --- minimal per-IP rate limiter (fixed window), mirrored from api/agti ---

type ipLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string]*windowCount
}

type windowCount struct {
	start time.Time
	n     int
}

func newIPLimiter(limit int, window time.Duration) *ipLimiter {
	return &ipLimiter{limit: limit, window: window, hits: make(map[string]*windowCount)}
}

func (l *ipLimiter) Allow(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Opportunistic cleanup so the map can't grow unbounded.
	if len(l.hits) > 4096 {
		for k, w := range l.hits {
			if now.Sub(w.start) > l.window {
				delete(l.hits, k)
			}
		}
	}
	w := l.hits[ip]
	if w == nil || now.Sub(w.start) > l.window {
		l.hits[ip] = &windowCount{start: now, n: 1}
		return true
	}
	w.n++
	return w.n <= l.limit
}
