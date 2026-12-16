package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"cli.eigenflux.ai/internal/client"
)

// Poll only within the current phase. A skipped target, a buyer action or
// a terminal state must return the actual Order for the caller to inspect.
var orderWaitFrom = map[string][]string{
	"pending_payment":             {"awaiting_seller"},
	"in_progress":                 {"pending_payment"},
	"validating":                  {"in_progress"},
	"awaiting_buyer_confirmation": {"in_progress", "validating"},
	"completed":                   {"in_progress", "validating", "awaiting_buyer_confirmation"},
	"refunded":                    {"refund_pending"},
}

func readOrderUntil(ctx context.Context, c *client.Client, id int64, target string) (*client.APIResponse, error) {
	path := "/orders/" + strconv.FormatInt(id, 10)
	timeout := defaultWaitTimeout
	if target == "pending_payment" {
		timeout = 3 * time.Minute
	}
	return waitFor(ctx, target, timeout, func(ctx context.Context) (*client.APIResponse, bool, error) {
		resp, err := readOrderWithEOFRecovery(ctx, c, path)
		if err != nil || target == "" || resp.Code != 0 {
			return resp, false, err
		}
		var data struct {
			Order commissionIntakeOrder `json:"order"`
		}
		if json.Unmarshal(resp.Data, &data) != nil || int64(data.Order.OrderID) != id || data.Order.State == "" {
			return nil, false, fmt.Errorf("invalid order detail while waiting for order %d", id)
		}
		order := data.Order
		if (order.InputRequest != nil && order.InputRequest.Status == "waiting_buyer") ||
			(order.DeliveryReview != nil && order.DeliveryReview.Status == "changes_requested") {
			return resp, false, nil
		}
		return resp, slices.Contains(orderWaitFrom[target], order.State), nil
	})
}

// readOrderWithEOFRecovery is limited to the side-effect-free order detail GET.
// It must not be used for transfers, mutations, or Agent execution.
func readOrderWithEOFRecovery(ctx context.Context, c *client.Client, path string) (*client.APIResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	httpClient := *c.HTTPClient
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	localClient := *c
	localClient.HTTPClient = &httpClient
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var sawHTTPError atomic.Bool
		requestContext := ctx
		cancel := func() {}
		if httpClient.Timeout > 0 {
			requestContext, cancel = context.WithTimeout(ctx, httpClient.Timeout)
		}
		httpClient.Transport = orderReadTransport{ctx: requestContext, transport: transport, sawHTTPError: &sawHTTPError}
		resp, err := localClient.Get(path, nil)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil || sawHTTPError.Load() || attempt == 2 || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
			return resp, err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

type orderReadTransport struct {
	ctx          context.Context
	transport    http.RoundTripper
	sawHTTPError *atomic.Bool
}

func (t orderReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.transport.RoundTrip(req.Clone(t.ctx))
	if resp != nil && resp.StatusCode >= http.StatusBadRequest {
		t.sawHTTPError.Store(true)
	}
	return resp, err
}
