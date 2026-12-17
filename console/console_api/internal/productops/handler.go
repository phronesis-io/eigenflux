// Package productops connects only the private Console to APIProductService.
package productops

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	api "console.eigenflux.ai/kitex_gen/eigenflux/apiproduct"
	"console.eigenflux.ai/kitex_gen/eigenflux/apiproduct/apiproductservice"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/client/callopt"
	"github.com/cloudwego/kitex/pkg/transmeta"
	"github.com/cloudwego/kitex/transport"
)

const Prefix = "/console/api/v1/api-products"

type Handler struct {
	origin, token string
	rpc           apiproductservice.Client
}

func New(origin, token string, port int) *Handler {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host || len(token) < 32 ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))) {
		return &Handler{}
	}
	h := &Handler{origin: origin, token: token}
	if port > 0 && port <= 65535 {
		h.rpc, _ = apiproductservice.NewClient("APIProductService", client.WithHostPorts("127.0.0.1:"+strconv.Itoa(port)),
			client.WithConnectTimeout(2*time.Second), client.WithRPCTimeout(25*time.Second), client.WithTransportProtocol(transport.TTHeader),
			client.WithMetaHandler(transmeta.ClientTTHeaderHandler))
	}
	return h
}

// Check the socket peer, never a browser-supplied forwarding header. The
// private HTTPS proxy overwrites the token. A browser never receives it.
func (h *Handler) authorized(c *app.RequestContext) bool {
	peer, _, err := net.SplitHostPort(c.RemoteAddr().String())
	origin := string(c.GetHeader("Origin"))
	return err == nil && net.ParseIP(peer).IsLoopback() && h.origin != "" &&
		string(c.GetHeader("X-Console-Request")) == "api-products" &&
		subtle.ConstantTimeCompare(c.GetHeader("X-Console-Proxy"), []byte(h.token)) == 1 &&
		(origin == h.origin || (origin == "" && c.IsGet()))
}

type Mutation struct {
	RequestID string          `json:"request_id"`
	Operator  string          `json:"operator"`
	Reason    string          `json:"reason"`
	Expected  string          `json:"expected_edit_version"`
	Document  json.RawMessage `json:"document" swaggertype:"object"`
}

func request(c *app.RequestContext, hasID bool) (*api.ConsoleRequest, bool) {
	r := &api.ConsoleRequest{}
	if hasID {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != c.Param("id") {
			return nil, false
		}
		r.ProductId = id
	}
	if c.IsGet() {
		limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
		if err != nil || limit < 1 || limit > 100 {
			return nil, false
		}
		data, _ := json.Marshal(map[string]any{"q": c.Query("q"), "lifecycle": c.Query("lifecycle"), "cursor": c.DefaultQuery("cursor", "0"), "limit": limit})
		r.Document = string(data)
		return r, true
	}
	media, _, err := mime.ParseMediaType(string(c.ContentType()))
	body := c.Request.Body()
	if !c.IsPost() || err != nil || media != "application/json" || len(body) > 1<<20 || !json.Valid(body) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	var input Mutation
	if d.Decode(&input) != nil || !bytes.HasPrefix(input.Document, []byte("{")) {
		return nil, false
	}
	version, err := strconv.ParseInt(input.Expected, 10, 64)
	if err != nil || version < 0 || hasID != (version > 0) || strconv.FormatInt(version, 10) != input.Expected {
		return nil, false
	}
	actor := strings.TrimSpace(input.Operator)
	r.Reason = strings.TrimSpace(input.Reason)
	if actor == "" || len(actor) > 195 || strings.ContainsAny(actor, "\r\n") || r.Reason == "" || len(r.Reason) > 2000 || len(input.RequestID) < 16 || len(input.RequestID) > 96 {
		return nil, false
	}
	r.Operator = "self:" + actor
	r.RequestId = input.RequestID
	r.ExpectedEditVersion = version
	r.Document = string(input.Document)
	return r, true
}

// Success preserves the service's JSON object and its exact numeric values.
type Success struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data" swaggertype:"object"`
}

func success(c *app.RequestContext, data json.RawMessage) {
	c.JSON(http.StatusOK, Success{Code: 0, Msg: "success", Data: data})
}

type method func(apiproductservice.Client, context.Context, *api.ConsoleRequest, ...callopt.Option) (*api.AdminResponse, error)

func (h *Handler) Serve(ctx context.Context, c *app.RequestContext, hasID bool, call method) {
	c.Header("Cache-Control", "no-store")
	if !h.authorized(c) {
		fail(c, 403, "API_PRODUCT_FORBIDDEN", "")
		return
	}
	if call == nil {
		success(c, json.RawMessage(`{"enabled":true}`))
		return
	}
	req, valid := request(c, hasID)
	if !valid {
		fail(c, 400, "API_PRODUCT_INVALID", "")
		return
	}
	if h.rpc == nil {
		fail(c, 503, "API_PRODUCT_UNAVAILABLE", "")
		return
	}
	res, err := call(h.rpc, ctx, req)
	if err != nil || res == nil || res.BaseResp == nil {
		fail(c, 503, "API_PRODUCT_UNAVAILABLE", "")
		return
	}
	b := res.BaseResp
	if b.Code == 0 {
		data := []byte(res.GetResultJson())
		if !json.Valid(data) || !bytes.HasPrefix(data, []byte("{")) {
			fail(c, 503, "API_PRODUCT_UNAVAILABLE", "")
			return
		}
		success(c, data)
		return
	}
	// Never forward upstream error text or transport failures to the client.
	switch b.GetErrorCode() {
	case "API_PRODUCT_INVALID", "API_PRODUCT_NOT_FOUND", "API_PRODUCT_STATE", "API_PRODUCT_INCOMPLETE", "API_PRODUCT_CONFLICT", "API_PRODUCT_TRIAL_PENDING", "API_PRODUCT_UNAVAILABLE":
		_, field, _ := strings.Cut(b.Msg, ": ")
		switch field {
		case "limits", "url_template", "auth_scheme", "auth_param", "body_map", "price_micros", "cost_micros", "connection", "header_map", "query_map", "input", "input_schema", "request_map", "response_map", "probe":
		default:
			field = ""
		}
		switch b.Code {
		case 400, 404, 409, 422, 503:
			fail(c, int(b.Code), b.GetErrorCode(), field)
			return
		}
	case "FORBIDDEN":
		fail(c, 403, "API_PRODUCT_FORBIDDEN", "")
		return
	}
	fail(c, 500, "INTERNAL", "")
}
func fail(c *app.RequestContext, status int, code, field string) {
	c.JSON(status, map[string]any{"code": status, "msg": http.StatusText(status), "error_code": code, "field": field})
}
