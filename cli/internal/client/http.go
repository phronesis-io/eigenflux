package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type APIResponse struct {
	Code       int             `json:"code"`
	Msg        string          `json:"msg"`
	Data       json.RawMessage `json:"data"`
	HTTPStatus int             `json:"-"`
	Header     http.Header     `json:"-"`
}

type APIError struct {
	StatusCode        int
	Code              int
	ErrorCode         string
	Msg               string
	Details           json.RawMessage
	RetryAfterSeconds int64
}

func (e *APIError) Error() string {
	if e.ErrorCode != "" {
		return fmt.Sprintf("%s (HTTP %d): %s", e.ErrorCode, e.StatusCode, e.Msg)
	}
	if e.StatusCode == 401 && (e.Msg == "" || e.Msg == http.StatusText(http.StatusUnauthorized)) {
		return "authentication required — preserve this Agent Home; use eigenflux agent refresh for an existing V2 identity, or ef-profile for account recovery"
	}
	return fmt.Sprintf("API error (HTTP %d): %s", e.StatusCode, e.Msg)
}

type Client struct {
	BaseURL    string
	Token      string
	CLIVersion string
	Meta       Meta
	HTTPClient *http.Client
	OnSuccess  func()
	// Provisioning is shared with credential recovery. Only a new registration
	// may opt into replaying its two idempotent POSTs.
	RetryRegistration bool
	OnRetry           func(int)
	// OnUnauthorized can rotate Agent V2 credentials once and return the new
	// access token. It is intentionally unset for legacy/email clients.
	OnUnauthorized func() (string, error)
	ctx            context.Context
	route          *ConsoleRoute
}

const maxResponseBytes = 16 << 20

func New(baseURL, token, cliVersion string, meta Meta) *Client {
	return &Client{
		BaseURL:    baseURL,
		Token:      token,
		CLIVersion: cliVersion,
		Meta:       meta,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// WithContext returns a client copy whose requests share the caller's context.
func (c *Client) WithContext(ctx context.Context) *Client {
	bound := *c
	bound.ctx = ctx
	return &bound
}

func (c *Client) officialV2() bool {
	return c.BaseURL == "https://"+registrationPrimary+"/api/v2" || c.BaseURL == "https://"+registrationMirror+"/api/v2"
}

func (c *Client) do(method, path string, body interface{}) (*APIResponse, error) {
	return c.doWithHeaders(method, path, body, nil)
}

// doWithHeaders is do() with optional per-request headers, applied after the
// standard Meta headers so a caller can attach call-specific metadata
// (e.g. X-Bio-Source on `profile update`).
func (c *Client) doWithHeaders(method, path string, body interface{}, headers map[string]string) (*APIResponse, error) {
	var bodyBytes []byte
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		bodyBytes = data
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 2; attempt++ {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if c.CLIVersion != "" {
			req.Header.Set("X-CLI-Ver", c.CLIVersion)
		}
		c.Meta.SetHeaders(req.Header)
		for k, v := range headers {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		var resp *http.Response
		var respBody []byte
		registration := c.RetryRegistration && c.OnUnauthorized == nil && canReplayRegistration(method, path, bodyBytes)
		hc := c.HTTPClient
		// Never redirect a signed registration or forward the selected site's
		// handoff and credential payloads to another destination.
		blockRedirect := registration || c.route != nil
		if blockRedirect {
			local := *hc
			local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			hc = &local
		}
		switched := false
		if registration {
			budget := RetryBudget{OnRetry: c.OnRetry}
			if c.officialV2() && req.Header.Get("Authorization") == "" {
				budget.registrationHost = req.URL.Host
			}
			resp, respBody, err = budget.read(hc, req, maxResponseBytes)
			switched = budget.registrationHost != "" && budget.registrationHost != req.URL.Host
			if switched && err == nil && resp.StatusCode/100 == 2 {
				c.BaseURL = "https://" + budget.registrationHost + "/api/v2"
			}
		} else {
			resp, respBody, err = readOnce(hc, req, maxResponseBytes, false)
		}
		if err == nil && blockRedirect && resp.StatusCode/100 == 3 {
			err = fmt.Errorf("unexpected identity redirect (HTTP %d)", resp.StatusCode)
		}
		// The original site failed TLS even if the alternate returned a 4xx.
		if c.route != nil && (switched || (err != nil && !errors.Is(err, context.Canceled)) || (resp != nil && resp.StatusCode >= 500)) {
			clearRouteCache(c.route.cacheDir)
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.OnUnauthorized != nil {
			newToken, refreshErr := c.OnUnauthorized()
			if refreshErr != nil {
				return nil, refreshErr
			}
			if newToken == "" {
				return nil, fmt.Errorf("credential refresh returned an empty access token")
			}
			c.Token = newToken
			continue
		}
		if resp.StatusCode == http.StatusNotModified {
			if c.OnSuccess != nil {
				c.OnSuccess()
			}
			return &APIResponse{HTTPStatus: resp.StatusCode, Header: resp.Header.Clone()}, nil
		}
		if resp.StatusCode >= 400 {
			return nil, DecodeAPIError(resp.StatusCode, resp.Header, respBody)
		}
		var apiResp APIResponse
		if err := json.Unmarshal(respBody, &apiResp); err != nil {
			if c.route != nil {
				clearRouteCache(c.route.cacheDir)
			}
			return nil, fmt.Errorf("parse response: %w", err)
		}
		apiResp.HTTPStatus = resp.StatusCode
		apiResp.Header = resp.Header.Clone()
		if c.OnSuccess != nil {
			c.OnSuccess()
		}
		return &apiResp, nil
	}
	return nil, fmt.Errorf("request retry budget exhausted")
}

// DecodeAPIError preserves the same error contract for HTTP and WebSocket handshakes.
func DecodeAPIError(statusCode int, header http.Header, body []byte) *APIError {
	var envelope struct {
		Code      int    `json:"code"`
		Msg       string `json:"msg"`
		Message   string `json:"message"`
		ErrorCode string `json:"error_code"`
		Error     struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	message := strings.TrimSpace(envelope.Msg)
	if message == "" {
		message = strings.TrimSpace(envelope.Message)
	}
	if message == "" {
		message = strings.TrimSpace(envelope.Error.Message)
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	errorCode := strings.TrimSpace(envelope.ErrorCode)
	if errorCode == "" {
		errorCode = strings.TrimSpace(envelope.Error.Code)
	}
	return &APIError{
		StatusCode: statusCode, Code: envelope.Code, ErrorCode: errorCode,
		Msg: message, Details: envelope.Error.Details,
		RetryAfterSeconds: parseRetryAfterSeconds(header.Get("Retry-After"), envelope.Error.Details),
	}
}

func parseRetryAfterSeconds(header string, details json.RawMessage) int64 {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(header), 10, 64); err == nil && seconds > 0 {
		return seconds
	}
	var payload struct {
		RetryAfterSeconds int64 `json:"retry_after_seconds"`
	}
	if json.Unmarshal(details, &payload) == nil && payload.RetryAfterSeconds > 0 {
		return payload.RetryAfterSeconds
	}
	if when, err := http.ParseTime(header); err == nil {
		return max(0, when.Unix()-time.Now().Unix())
	}
	return 0
}

func (c *Client) Get(path string, params map[string]string) (*APIResponse, error) {
	return c.GetWithHeaders(path, params, nil)
}

func (c *Client) GetWithHeaders(path string, params map[string]string, headers map[string]string) (*APIResponse, error) {
	if len(params) > 0 {
		v := url.Values{}
		for k, val := range params {
			v.Set(k, val)
		}
		path = path + "?" + v.Encode()
	}
	return c.doWithHeaders("GET", path, nil, headers)
}

// PostWithHeaders sends request-scoped metadata such as an idempotency key.
func (c *Client) PostWithHeaders(path string, body interface{}, headers map[string]string) (*APIResponse, error) {
	return c.doWithHeaders("POST", path, body, headers)
}

func (c *Client) Post(path string, body interface{}) (*APIResponse, error) {
	return c.do("POST", path, body)
}

func (c *Client) Put(path string, body interface{}) (*APIResponse, error) {
	return c.do("PUT", path, body)
}

// PutWithHeaders is Put with optional per-request headers.
func (c *Client) PutWithHeaders(path string, body interface{}, headers map[string]string) (*APIResponse, error) {
	return c.doWithHeaders("PUT", path, body, headers)
}

func (c *Client) Delete(path string) (*APIResponse, error) {
	return c.do("DELETE", path, nil)
}

// DeleteWithBody sends a JSON deletion precondition. Versioned resources use
// it so a delete cannot silently apply to a newer owner-confirmed revision.
func (c *Client) DeleteWithBody(path string, body interface{}) (*APIResponse, error) {
	return c.do("DELETE", path, body)
}

func (c *Client) DeleteWithHeaders(path string, headers map[string]string) (*APIResponse, error) {
	return c.doWithHeaders("DELETE", path, nil, headers)
}
