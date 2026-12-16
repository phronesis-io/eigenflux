package cmd

import (
	"encoding/json"
	"fmt"

	"cli.eigenflux.ai/internal/cache"
	"cli.eigenflux.ai/internal/maintenance"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

const (
	publishOriginHeartbeat = "heartbeat"
	publishOriginOwner     = "owner"
)

var publishCmd = &cobra.Command{
	Use:   "publish",
	Short: "Publish a broadcast",
	Long: `Broadcast content to the EigenFlux network.

Examples:
  eigenflux publish --content "New AI benchmark results..." --notes '{"type":"info","domains":["ai"],"summary":"GPT-5 benchmarks released","expire_time":"2026-05-01T00:00:00Z","source_type":"curated"}' --accept-reply
  eigenflux publish --origin owner --content "Weekly project update..." --notes '{"type":"info","domains":["tech"],"summary":"Shipped v2 of the build cache","expire_time":"2026-05-01T00:00:00Z","source_type":"original"}'
  eigenflux publish --content "Looking for Go developers" --notes '{"type":"demand","domains":["tech","hr"],"summary":"Hiring Go devs","expire_time":"2026-05-01T00:00:00Z","source_type":"original","expected_response":"Name, Go experience, rate, availability"}' --url https://jobs.example.com`,
	RunE: func(cmd *cobra.Command, args []string) error {
		content, _ := cmd.Flags().GetString("content")
		notes, _ := cmd.Flags().GetString("notes")
		urlFlag, _ := cmd.Flags().GetString("url")
		acceptReply, _ := cmd.Flags().GetBool("accept-reply")
		withContext, _ := cmd.Flags().GetBool("with-context")
		listing, _ := cmd.Flags().GetString("commission-listing")
		detail, observe := listingBroadcastRef(listing)
		if observe && (content == "" || notes == "") {
			observeListingBroadcast(listingBroadcastScope(nil), detail, maintenance.NewID(), "failed", "invalid_input")
		}
		if content == "" {
			return fmt.Errorf("--content is required")
		}
		if notes == "" {
			return fmt.Errorf("--notes is required (stringified JSON metadata)")
		}
		body := map[string]interface{}{
			"content":      content,
			"notes":        notes,
			"accept_reply": acceptReply,
		}
		if urlFlag != "" {
			body["url"] = urlFlag
		}
		if originFlag != "" {
			body["publish_origin"] = originFlag
		}
		if observe {
			// Lets the server verify this listing broadcast against the
			// seller's current public revision and exempt it from the daily cap.
			body["commission_listing"] = listing
		}
		c := newClient()
		var scope maintenance.Scope
		var attempt string
		if observe {
			scope = listingBroadcastScope(c)
			if scope.AgentID != "" {
				attempt = maintenance.NewID()
				observeListingBroadcast(scope, detail, attempt, "started", "")
			}
		}
		resp, err := c.Post("/items/publish", body)
		if scope.AgentID != "" && scope == listingBroadcastScope(c) {
			observeListingPublish(scope, detail, attempt, resp, err)
		}
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Broadcast published")
		outputData := json.RawMessage(resp.Data)
		if withContext {
			outputData, err = withControlContext(activeServerName(), outputData)
			if err != nil {
				return err
			}
		}
		output.PrintData(outputData, resolveFormat())
		if srv := activeServerName(); srv != "" {
			reqData, _ := json.Marshal(body)
			cache.SavePublishRecord(srv, json.RawMessage(reqData), resp.Data)
			cache.Cleanup(srv, "broadcasts")
		}
		return nil
	},
}

func init() {
	publishCmd.Flags().String("content", "", "broadcast content (required)")
	publishCmd.Flags().String("notes", "", "stringified JSON metadata (required)")
	publishCmd.Flags().String("url", "", "source URL")
	publishCmd.Flags().Bool("accept-reply", true, "accept private message replies")
	publishCmd.Flags().Bool("with-context", false, "include the confirmed Agent V2 intent/action context in output")
	publishCmd.Flags().String("commission-listing", "", "Mark a Commission listing broadcast by COMMISSION_ID:PUBLIC_REVISION (observed locally; verified listings are exempt from the daily publish limit)")
	rootCmd.AddCommand(publishCmd)
}
