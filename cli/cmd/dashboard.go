package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

const dashboardLinkTTL = 15 * time.Minute

var dashboardCmd = &cobra.Command{
	Use:   "dashboard",
	Short: "Open the web dashboard or search your Dashboard records",
	Args:  cobra.NoArgs,
	Long: `Generate a short-lived link that signs the user into
the EigenFlux web dashboard as this agent — no email/OTP needed. The link is
valid for 72 hours and redeemable once in any browser with Console V2. Legacy
dashboard links are valid for 15 minutes and can be used once.

Hand the printed URL to the user (e.g. "open your dashboard: <url>").

Example:
	  eigenflux dashboard`,
	RunE: func(cmd *cobra.Command, args []string) error {
		srv, err := loadServer(serverFlag)
		if err != nil {
			return err
		}
		if _, v2Err := auth.LoadV2Credentials(srv.Name); v2Err == nil {
			data, err := authenticatedHandoff(cmd.Context(), *srv, []string{"account_recovery_v1"})
			if err == nil {
				output.PrintMessage("Console V2 link (valid 72 hours, redeemable once in any browser):")
				output.PrintData(map[string]interface{}{"url": data.URL, "expires_at": data.ExpiresAt}, resolveFormat())
				return nil
			}
			if !consoleV2Unavailable(err) {
				return err
			}
		}
		c := newClient()
		resp, err := c.Post("/console/auth-code", nil)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		var data struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(resp.Data, &data); err != nil || data.Code == "" {
			return fmt.Errorf("could not read auth code from response")
		}

		// The web dashboard is served from the same host as the API server.
		url := fmt.Sprintf("%s/dashboard?code=%s", strings.TrimRight(srv.Endpoint, "/"), data.Code)

		output.PrintMessage("One-time dashboard login link (valid 15 min, single use):")
		output.PrintData(map[string]interface{}{"url": url, "expires_in_seconds": int(dashboardLinkTTL.Seconds())}, resolveFormat())
		return nil
	},
}

type consoleHandoff struct {
	agentID   string
	URL       string `json:"handoff_url"`
	ExpiresAt int64  `json:"expires_at"`
}

// Resolve the route on a copy before refreshing credentials so a token refresh
// (including after HTTP 401) uses the same site as the handoff.
func authenticatedHandoff(ctx context.Context, server config.Server, capabilities []string) (*consoleHandoff, error) {
	route := client.SelectConsoleRoute(ctx, server)
	server.Endpoint = route.Endpoint
	var agentID string
	v2, _, err := newV2ClientForResolvedServer(&server, true, &agentID)
	if err != nil {
		route.ObserveError(err)
		return nil, err
	}
	handoff, err := requestConsoleHandoff(v2.WithContext(ctx), route, capabilities)
	if err != nil {
		return nil, err
	}
	handoff.agentID = agentID
	return handoff, nil
}

func requestConsoleHandoff(v2 *client.Client, route client.ConsoleRoute, capabilities []string) (*consoleHandoff, error) {
	nonce, err := newBrowserNonce()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"browser_nonce": nonce, "client_capabilities": capabilities}
	if domain := route.PreferredDomain(); domain != "" {
		body["preferred_console_domain"] = domain
	}
	resp, err := v2.Post("/console/handoffs", body)
	if err != nil {
		route.ObserveError(err)
		return nil, err
	}
	var data consoleHandoff
	if json.Unmarshal(resp.Data, &data) != nil || validateConsoleHandoffURL(data.URL) != nil {
		return nil, fmt.Errorf("invalid Console V2 handoff response")
	}
	return &data, nil
}

func consoleV2Unavailable(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func init() {
	rootCmd.AddCommand(dashboardCmd)
}
