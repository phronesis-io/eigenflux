// Package wechatauth verifies native WeChat grants before account lookup.
// It has no public routes, account linking or session issuance.
package wechatauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	attemptTTL = 120 * time.Second
	codeTTL    = 15 * time.Minute
	// Both keys in the atomic claim must share one Redis Cluster slot.
	prefix = "console:v2:{wechat-native}:"
)

var (
	ErrInvalid     = errors.New("invalid or expired WeChat authorization")
	ErrUnavailable = errors.New("WeChat authorization unavailable")
	stateFormat    = regexp.MustCompile("^[a-f0-9]{48}$")
	codeFormat     = regexp.MustCompile("^[A-Za-z0-9._~-]{1,256}$")
)

type Start struct {
	BundleID  string `json:"bundle_id"`
	Challenge string `json:"challenge"`
}

type Grant struct {
	BundleID string `json:"bundle_id"`
	State    string `json:"state"`
	Code     string `json:"code"`
	Verifier string `json:"verifier"`
}

// Subject is scoped to the configured mobile application. It is not an account.
type Subject struct {
	AppID  string
	OpenID string
}

type Client struct {
	db                      redis.Cmdable
	bundleID, appID, secret string
	http                    *http.Client
}

func (Grant) Format(f fmt.State, _ rune)  { fmt.Fprint(f, "wechat grant [redacted]") }
func (Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, "wechat client [redacted]") }

// Inbound grants and internal subjects must never become response or log payloads.
func (Subject) Format(f fmt.State, _ rune)   { fmt.Fprint(f, "wechat subject [redacted]") }
func (Grant) MarshalJSON() ([]byte, error)   { return []byte(`"[redacted]"`), nil }
func (Subject) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Grant) LogValue() slog.Value           { return slog.StringValue("[redacted]") }
func (Subject) LogValue() slog.Value         { return slog.StringValue("[redacted]") }

// New pins one server-selected bundle to its own mobile credentials.
// Never choose the client using an unverified bundle_id or HQ web credentials.
func New(db redis.Cmdable, bundleID, appID, secret string) (*Client, error) {
	switch bundleID {
	case "ai.eigenflux.app", "ai.eigenflux.app.beta", "ai.eigenflux.app.dev",
		"net.eigenflux.app", "net.eigenflux.app.beta", "net.eigenflux.app.dev":
	default:
		return nil, ErrUnavailable
	}
	if db == nil || !codeFormat.MatchString(appID) || !codeFormat.MatchString(secret) {
		return nil, ErrUnavailable
	}
	return &Client{db: db, bundleID: bundleID, appID: appID, secret: secret, http: providerClient()}, nil
}

// All components preceding a variable-length component are either fixed length
// or restricted to unreserved ASCII. Keep session IDs and grants out of Redis.
func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func validProof(s string) bool {
	if len(s) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32
}

func (c *Client) sessionKey(session string) string {
	return prefix + "attempt:" + digest(c.bundleID, c.appID, session)
}

// Begin replaces any pending attempt for this server-authenticated pre-login
// session. The session binding must come from outside the JSON request.
func (c *Client) Begin(ctx context.Context, session string, req Start) (string, error) {
	if session == "" || req.BundleID != c.bundleID || !validProof(req.Challenge) {
		return "", ErrInvalid
	}
	var nonce [24]byte
	rand.Read(nonce[:])
	state := hex.EncodeToString(nonce[:])
	if err := c.db.Set(ctx, c.sessionKey(session), digest(state, req.Challenge), attemptTTL).Err(); err != nil {
		return "", ErrUnavailable
	}
	return state, nil
}

// Never spend a valid attempt on a mismatched proof. A matching submission
// closes the attempt even if the code was already claimed in another session.
var claim = redis.NewScript(`
    if redis.call('GET', KEYS[1]) ~= ARGV[1] or redis.call('PTTL', KEYS[1]) <= 0 then
        return 0
    end
    redis.call('DEL', KEYS[1])
    if redis.call('SET', KEYS[2], '1', 'NX', 'EX', ARGV[2]) then return 1 end
    return 0
`)

// Exchange claims the attempt and code before network I/O. A timeout or ambiguous
// provider result requires a fresh authorization, never a retry of the grant.
func (c *Client) Exchange(ctx context.Context, session string, grant Grant) (Subject, error) {
	if session == "" || grant.BundleID != c.bundleID || !stateFormat.MatchString(grant.State) ||
		!validProof(grant.Verifier) || !codeFormat.MatchString(grant.Code) {
		return Subject{}, ErrInvalid
	}
	sum := sha256.Sum256([]byte(grant.Verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	keys := []string{c.sessionKey(session), prefix + "code:" + digest(c.appID, grant.Code)}
	ok, err := claim.Run(ctx, c.db, keys, digest(grant.State, challenge), int64(codeTTL/time.Second)).Int()
	if err != nil {
		return Subject{}, ErrUnavailable
	}
	if ok != 1 {
		return Subject{}, ErrInvalid
	}
	return c.exchangeCode(ctx, grant.Code)
}
