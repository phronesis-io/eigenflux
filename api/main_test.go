package main

import (
	"context"
	"eigenflux_server/api/consolev2"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"eigenflux_server/api/commissionaccess"
	"eigenflux_server/api/tradebff"
	"eigenflux_server/pkg/config"
)

type mainTestListener struct{ net.Listener }

type managedServerFake struct {
	run           chan error
	mu            sync.Mutex
	shutdownCalls int
	closeCalls    int
}

func newManagedServerFake() *managedServerFake { return &managedServerFake{run: make(chan error, 1)} }
func (s *managedServerFake) Run() error        { return <-s.run }
func (s *managedServerFake) Shutdown(context.Context) error {
	s.mu.Lock()
	s.shutdownCalls++
	s.mu.Unlock()
	select {
	case s.run <- nil:
	default:
	}
	return nil
}
func (s *managedServerFake) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.mu.Unlock()
	return nil
}

func enabledMainIntegrationMode(t *testing.T) config.CommissionIntegration {
	t.Helper()
	mode, err := (&config.Config{
		AppEnv: "test", EnableCommissionIndex: true,
		CommissionIntegrationFlag: "true", IntegrationControlAddr: "127.0.0.1:18081",
		IntegrationControlToken: "0123456789abcdef0123456789abcdef",
	}).CommissionIntegrationMode()
	if err != nil {
		t.Fatal(err)
	}
	return mode
}

func TestReserveIntegrationListenerPrebindsOnlyEnabledMode(t *testing.T) {
	called := false
	listener := &mainTestListener{}
	got, err := reserveIntegrationListener(config.CommissionIntegration{}, func(string, string) (net.Listener, error) {
		called = true
		return listener, nil
	})
	if err != nil || got != nil || called {
		t.Fatalf("disabled reserve listener=%v called=%v error=%v", got, called, err)
	}

	mode := enabledMainIntegrationMode(t)
	got, err = reserveIntegrationListener(mode, func(network, address string) (net.Listener, error) {
		called = true
		if network != "tcp" || address != mode.ControlAddr {
			t.Fatalf("listen=%q %q", network, address)
		}
		return listener, nil
	})
	if err != nil || got != listener || !called {
		t.Fatalf("enabled reserve listener=%v called=%v error=%v", got, called, err)
	}
}

func TestReserveIntegrationListenerFailsClosedOnBindError(t *testing.T) {
	want := errors.New("address occupied")
	listener, err := reserveIntegrationListener(enabledMainIntegrationMode(t), func(string, string) (net.Listener, error) {
		return nil, want
	})
	if listener != nil || !errors.Is(err, want) {
		t.Fatalf("listener=%v error=%v", listener, err)
	}
}

func TestRunSupervisedStopsBothServersOnFailure(t *testing.T) {
	public := newManagedServerFake()
	private := newManagedServerFake()
	public.run <- errors.New("public failed")
	err := runSupervised(context.Background(), public, private)
	if err == nil {
		t.Fatal("server failure was ignored")
	}
	public.mu.Lock()
	publicShutdown := public.shutdownCalls
	public.mu.Unlock()
	private.mu.Lock()
	privateShutdown := private.shutdownCalls
	private.mu.Unlock()
	if publicShutdown != 1 || privateShutdown != 1 {
		t.Fatalf("shutdown calls public=%d private=%d", publicShutdown, privateShutdown)
	}
}

func TestRunSupervisedStopsBothServersOnContextCancellation(t *testing.T) {
	public := newManagedServerFake()
	private := newManagedServerFake()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- runSupervised(ctx, public, private) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}

func TestRegisterCommissionConsoleBFFRoutesUsesGateForEveryRoute(t *testing.T) {
	access, err := commissionaccess.New(true, "7")
	if err != nil {
		t.Fatal(err)
	}
	type route struct{ method, path string }
	registered := map[route][]app.HandlerFunc{}
	read := func(path string, handlers ...app.HandlerFunc) {
		registered[route{http.MethodGet, path}] = handlers
	}
	write := func(method, path string, handlers ...app.HandlerFunc) {
		registered[route{method, path}] = handlers
	}
	registerCommissionConsoleBFFRoutes(read, write, access.ConsoleMiddleware(), tradebff.NewUnavailable("test"))

	expected := []route{
		{http.MethodGet, "trade/commissions/:commission_id/reviews"},
		{http.MethodGet, "trade/orders/:order_id/snapshots/:snapshot_id/file"},
		{http.MethodGet, "payout-method/kyc"},
		{http.MethodPost, "payout-method/kyc"},
		{http.MethodPost, "payout-method/kyc/authorization"},
		{http.MethodPost, "trade/orders/:order_id/payment"},
		{http.MethodPost, "trade/orders/:order_id/after-sales"},
		{http.MethodPost, "trade/orders/:order_id/payment/confirm"},
		{http.MethodPost, "trade/orders/:order_id/input-uploads"},
		{http.MethodPost, "trade/orders/:order_id/input-uploads/confirm"},
		{http.MethodPost, "trade/orders/:order_id/supplement-inputs"},
		{http.MethodGet, "trade/overview"},
		{http.MethodGet, "trade/commissions"},
		{http.MethodGet, "trade/orders"},
		{http.MethodGet, "trade/orders/:order_id"},
		{http.MethodGet, "trade/orders/:order_id/review"},
		{http.MethodPost, "gateway-keys"}, {http.MethodPut, "gateway-keys/status"}, {http.MethodGet, "gateway-keys"},
		{http.MethodGet, "wallet/api-approvals/:approval_id"},
		{http.MethodPost, "wallet/api-approvals/:approval_id/confirm"},
		{http.MethodPost, "wallet/api-approvals/:approval_id/cancel"},
		{http.MethodGet, "wallet/usage"}, {http.MethodGet, "wallet/balance"}, {http.MethodGet, "wallet/statement"},
		{http.MethodPost, "wallet/topups"}, {http.MethodPut, "wallet/auto-pay-limit"},
		{http.MethodGet, "earnings/summary"},
		{http.MethodGet, "earnings/records"},
		{http.MethodGet, "payout-method"},
		{http.MethodPost, "payout-method/authorization"},
		{http.MethodPost, "withdrawals"},
		{http.MethodGet, "withdrawals/:withdrawal_id"},
	}
	if len(registered) != len(expected) {
		t.Fatalf("registered %d routes, want %d", len(registered), len(expected))
	}
	for _, want := range expected {
		handlers, ok := registered[want]
		if !ok || len(handlers) != 2 {
			t.Fatalf("route=%v present=%v handlers=%d", want, ok, len(handlers))
		}
		h := server.New()
		h.GET("/test", func(ctx context.Context, c *app.RequestContext) {
			c.Set("agent_id", int64(8))
			c.Next(ctx)
		}, handlers[0], func(_ context.Context, c *app.RequestContext) {
			c.JSON(http.StatusOK, map[string]any{"unexpected": true})
		})
		recorder := ut.PerformRequest(h.Engine, http.MethodGet, "/test", nil)
		if recorder.Result().StatusCode() != http.StatusForbidden {
			t.Fatalf("route=%v gate status=%d body=%s", want, recorder.Result().StatusCode(), recorder.Result().Body())
		}
	}
}

func TestWalletKYCRoutesRequireConsoleAuthentication(t *testing.T) {
	h := server.New()
	registerConsoleV2BusinessBFF(h, &consolev2.Service{}, &config.Config{}, nil)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/api/v2/console/bff/payout-method/kyc", http.StatusUnauthorized},
		{http.MethodPost, "/api/v2/console/bff/payout-method/kyc", http.StatusForbidden},
		{http.MethodPost, "/api/v2/console/bff/payout-method/kyc/authorization", http.StatusForbidden},
	} {
		response := ut.PerformRequest(h.Engine, tc.method, tc.path, nil).Result()
		if response.StatusCode() != tc.status {
			t.Fatalf("%s %s: got %d want %d", tc.method, tc.path, response.StatusCode(), tc.status)
		}
	}
}

func TestOrderInputRoutesRejectRequestsOutsideConsoleMutationMiddleware(t *testing.T) {
	h := server.New()
	registerConsoleV2BusinessBFF(h, &consolev2.Service{}, &config.Config{}, nil)
	for _, suffix := range []string{"input-uploads", "input-uploads/confirm", "supplement-inputs"} {
		path := "/api/v2/console/bff/trade/orders/9007199254740993/" + suffix
		response := ut.PerformRequest(h.Engine, http.MethodPost, path, nil).Result()
		if response.StatusCode() != http.StatusForbidden || !strings.Contains(string(response.Body()), "ORIGIN_INVALID") {
			t.Fatalf("%s bypassed Console mutation protection: %d %s", path, response.StatusCode(), response.Body())
		}
	}
}
