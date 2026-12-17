package productops

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	api "console.eigenflux.ai/kitex_gen/eigenflux/apiproduct"
	"console.eigenflux.ai/kitex_gen/eigenflux/apiproduct/apiproductservice"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/route/param"
	"github.com/cloudwego/kitex/client/callopt"
)

type peer struct {
	network.Conn
	ip string
}

func (p peer) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(p.ip), Port: 3333} }

const origin = "https://console.internal"
const token = "only-the-internal-proxy-knows-this"
const mutation = `{"operator":" 张三 ","reason":"轮换","request_id":"0123456789abcdefgh","expected_edit_version":"23","document":{"secret":"test-secret"}}`

func requestContext() *app.RequestContext {
	c := app.NewContext(1)
	c.SetConn(peer{ip: "127.0.0.1"})
	c.Params = param.Params{{Key: "id", Value: "9223372036854775806"}}
	c.Request.Header.SetMethod("POST")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-Console-Request", "api-products")
	c.Request.Header.Set("X-Console-Proxy", token)
	c.Request.Header.Set("Origin", origin)
	c.Request.SetBodyString(mutation)
	return c
}

func TestSourceBoundary(t *testing.T) {
	h := New(origin, token, 0)
	for _, modify := range []func(*app.RequestContext){
		func(c *app.RequestContext) { c.Request.Header.Del("Origin") },
		func(c *app.RequestContext) { c.Request.Header.Set("Origin", "https://other.internal") },
		func(c *app.RequestContext) { c.Request.Header.Del("X-Console-Proxy") },
		func(c *app.RequestContext) { c.Request.Header.Del("X-Console-Request") },
		func(c *app.RequestContext) {
			c.SetConn(peer{ip: "192.168.7.2"})
			c.Request.Header.Set("X-Forwarded-For", "127.0.0.1")
		},
	} {
		c := requestContext()
		modify(c)
		h.Serve(context.Background(), c, false, nil)
		if c.Response.StatusCode() != 403 {
			t.Fatal("untrusted request accepted")
		}
	}
	if New("http://console.internal", token, 0).origin != "" || New(origin, "", 0).origin != "" {
		t.Fatal("unsafe configuration")
	}
	c := requestContext()
	c.Request.Header.SetMethod("GET")
	c.Request.Header.Del("Origin")
	if !h.authorized(c) {
		t.Fatal("same-origin read rejected")
	}
	h.Serve(context.Background(), c, true, apiproductservice.Client.GetProduct)
	if c.Response.StatusCode() != 503 {
		t.Fatal("unconfigured client should fail closed")
	}
}

type fake struct {
	apiproductservice.Client
	seen *api.ConsoleRequest
	code int32
}

func (f *fake) ChangeCredential(_ context.Context, r *api.ConsoleRequest, _ ...callopt.Option) (*api.AdminResponse, error) {
	f.seen = r
	payload := `{"product_id":"9223372036854775806","edit_version":"24"}`
	if f.code < 0 {
		return nil, errors.New("test-secret")
	}
	code := "API_PRODUCT_CONFLICT"
	return &api.AdminResponse{BaseResp: &api.ProductBaseResp{Code: f.code, Msg: "test-secret", ErrorCode: &code}, ResultJson: &payload}, nil
}
func TestCredentialBoundary(t *testing.T) {
	h := New(origin, token, 0)
	for code, want := range map[int32]int{0: 200, 409: 409, -1: 503, 500: 500} {
		f := &fake{code: code}
		h.rpc = f
		c := requestContext()
		h.Serve(context.Background(), c, true, apiproductservice.Client.ChangeCredential)
		if c.Response.StatusCode() != want || strings.Contains(string(c.Response.Body()), "test-secret") || string(c.Response.Header.Peek("Cache-Control")) != "no-store" {
			t.Fatalf("unexpected %d response", code)
		}
		var body struct {
			Code      int               `json:"code"`
			Msg       string            `json:"msg"`
			ErrorCode string            `json:"error_code"`
			Data      map[string]string `json:"data"`
		}
		if err := json.Unmarshal(c.Response.Body(), &body); err != nil {
			t.Fatal(err)
		}
		if want == 200 {
			if body.Code != 0 || body.Msg != "success" || body.Data["product_id"] != "9223372036854775806" {
				t.Fatal("invalid success envelope")
			}
		} else if body.Code != want || body.Msg == "" || body.ErrorCode != map[int]string{409: "API_PRODUCT_CONFLICT", 500: "INTERNAL", 503: "API_PRODUCT_UNAVAILABLE"}[want] || body.Data != nil {
			t.Fatal("invalid error envelope")
		}
		if f.seen == nil || f.seen.Operator != "self:张三" || f.seen.ExpectedEditVersion != 23 || f.seen.ProductId != 9223372036854775806 || f.seen.Document != `{"secret":"test-secret"}` {
			t.Fatal("incorrect projection")
		}
	}
	for _, modify := range []func(*app.RequestContext){
		func(c *app.RequestContext) { c.Request.Header.Set("Content-Type", "text/plain") },
		func(c *app.RequestContext) { c.Request.SetBodyString(strings.Replace(mutation, "张三", " ", 1)) },
		func(c *app.RequestContext) { c.Request.SetBodyString(strings.Replace(mutation, "23\"", "0\"", 1)) },
		func(c *app.RequestContext) { c.Request.SetBodyString(mutation + "{}") },
		func(c *app.RequestContext) { c.Params[0].Value = "0" },
	} {
		c := requestContext()
		modify(c)
		h.Serve(context.Background(), c, true, apiproductservice.Client.ChangeCredential)
		if c.Response.StatusCode() != 400 {
			t.Fatal("invalid envelope accepted")
		}
	}
}
