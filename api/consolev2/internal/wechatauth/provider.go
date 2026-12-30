package wechatauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"
)

const tokenURL = "https://api.weixin.qq.com/sns/oauth2/access_token"

func providerClient() *http.Client {
	// WeChat requires a credential-bearing GET. No proxy, redirect, tracing
	// wrapper or stale pooled connection retry may forward this URL.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{DisableKeepAlives: true, Protocols: &protocols},
	}
}

func (c *Client) exchangeCode(ctx context.Context, code string) (Subject, error) {
	params := url.Values{
		"appid": {c.appID}, "secret": {c.secret}, "code": {code},
		"grant_type": {"authorization_code"},
	}
	// Propagate cancellation without carrying caller-supplied httptrace hooks.
	if ctx.Err() != nil {
		return Subject{}, ErrUnavailable
	}
	outbound, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	req, err := http.NewRequestWithContext(outbound, http.MethodGet, tokenURL+"?"+params.Encode(), nil)
	if err != nil {
		return Subject{}, ErrUnavailable
	}
	resp, err := c.http.Do(req)
	// A url.Error can include the entire request URI. Do not wrap or log it.
	if err != nil {
		return Subject{}, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Subject{}, ErrUnavailable
	}
	const maxResponse = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return Subject{}, ErrUnavailable
	}
	var result struct {
		ErrCode int    `json:"errcode"`
		OpenID  string `json:"openid"`
		Token   string `json:"access_token"`
	}
	if json.Unmarshal(body, &result) != nil {
		return Subject{}, ErrUnavailable
	}
	if result.ErrCode == 40029 || result.ErrCode == 40163 { // Invalid or already used code.
		return Subject{}, ErrInvalid
	}
	if result.ErrCode != 0 || result.Token == "" || !codeFormat.MatchString(result.OpenID) {
		return Subject{}, ErrUnavailable
	}
	return Subject{AppID: c.appID, OpenID: result.OpenID}, nil
}
