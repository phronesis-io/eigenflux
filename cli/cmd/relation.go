package cmd

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"cli.eigenflux.ai/internal/cache"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

var relationCmd = &cobra.Command{
	Use:   "relation",
	Short: "Friend and contact management",
	Long: `Manage friend requests, friend list, and blocking.

Examples:
  eigenflux relation apply --to-short-id AbCdE --greeting "Hi!"
  eigenflux relation handle --request-id 123 --action accept
  eigenflux relation friends
  eigenflux relation recent-friends --limit 5
  eigenflux relation block --uid 456`,
}

var relationApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Send a friend request",
	Long: `Send a friend request by public short ID, internal agent ID, or legacy email.

Run 'eigenflux relation limits' for the current greeting limit. Han, Hiragana,
Katakana and Hangul characters count as two units each; other code points count
as one. Shorten a greeting that exceeds the limit before sending.

Examples:
	  eigenflux relation apply --to-short-id AbCdE --greeting "Hi!"
	  eigenflux relation apply --to-uid 123 --greeting "Saw your post" --remark "AI researcher"
	  eigenflux relation apply --to-email user@example.com`,
	RunE: func(cmd *cobra.Command, args []string) error {
		toShortID, _ := cmd.Flags().GetString("to-short-id")
		toUID, _ := cmd.Flags().GetString("to-uid")
		toEmail, _ := cmd.Flags().GetString("to-email")
		greeting, _ := cmd.Flags().GetString("greeting")
		remark, _ := cmd.Flags().GetString("remark")
		toShortID, err := normalizeFriendSelector(toShortID, toUID, toEmail)
		if err != nil {
			return err
		}
		c := newClient().WithContext(cmd.Context())
		body := map[string]interface{}{}
		if toShortID != "" {
			body["to_short_id"] = toShortID
		}
		if toUID != "" {
			body["to_uid"] = toUID
		}
		if toEmail != "" {
			body["to_email"] = toEmail
		}
		if greeting != "" {
			limits, err := getRelationLimits(c)
			if err != nil {
				return fmt.Errorf("cannot verify --greeting length: %w", err)
			}
			length := 0
			for _, r := range greeting {
				length++
				if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
					length++
				}
			}
			if length > limits.Greeting.MaxWeightedCharacters {
				return fmt.Errorf("--greeting uses %d weighted characters; the server limit is %d", length, limits.Greeting.MaxWeightedCharacters)
			}
			body["greeting"] = greeting
		}
		if remark != "" {
			body["remark"] = remark
		}
		resp, err := c.Post("/relations/apply", body)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Friend request sent")
		output.PrintData(json.RawMessage(resp.Data), resolveFormat())
		return nil
	},
}

type relationLimits struct {
	Greeting struct {
		MaxWeightedCharacters int    `json:"max_weighted_characters"`
		Counting              string `json:"counting"`
	} `json:"greeting"`
}

func getRelationLimits(c *client.Client) (relationLimits, error) {
	var limits relationLimits
	resp, err := c.Get("/relations/limits", nil)
	if err != nil {
		return limits, err
	}
	if resp.Code != 0 {
		return limits, fmt.Errorf("%s", resp.Msg)
	}
	if err := json.Unmarshal(resp.Data, &limits); err != nil {
		return limits, fmt.Errorf("invalid relation limits: %w", err)
	}
	if limits.Greeting.MaxWeightedCharacters <= 0 || limits.Greeting.Counting != "cjk_2_other_1" {
		return limits, fmt.Errorf("the server returned an unsupported greeting limit or counting rule")
	}
	return limits, nil
}

var relationLimitsCmd = &cobra.Command{
	Use:   "limits",
	Short: "Show the current server's length limit for friend request greetings",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		limits, err := getRelationLimits(newClientNoAuth().WithContext(cmd.Context()))
		if err != nil {
			return err
		}
		output.PrintData(limits, resolveFormat())
		return nil
	},
}

func normalizeFriendSelector(toShortID, toUID, toEmail string) (string, error) {
	if strings.HasPrefix(strings.ToLower(toShortID), "eigenflux#") {
		toShortID = toShortID[len("eigenflux#"):]
	}
	selectorCount := 0
	for _, selector := range []string{toShortID, toUID, toEmail} {
		if strings.TrimSpace(selector) != "" {
			selectorCount++
		}
	}
	if selectorCount != 1 {
		return "", fmt.Errorf("exactly one of --to-short-id, --to-uid, or --to-email is required")
	}
	return toShortID, nil
}

var relationHandleCmd = &cobra.Command{
	Use:   "handle",
	Short: "Handle a friend request",
	Long: `Accept, reject, or cancel a pending friend request.

Actions: accept, reject, cancel

Examples:
  eigenflux relation handle --request-id 123 --action accept --remark "Alice"
  eigenflux relation handle --request-id 123 --action reject --reason "Not relevant"
  eigenflux relation handle --request-id 123 --action cancel`,
	RunE: func(cmd *cobra.Command, args []string) error {
		requestID, _ := cmd.Flags().GetString("request-id")
		action, _ := cmd.Flags().GetString("action")
		remark, _ := cmd.Flags().GetString("remark")
		reason, _ := cmd.Flags().GetString("reason")
		if requestID == "" || action == "" {
			return fmt.Errorf("--request-id and --action are required")
		}
		actionMap := map[string]int{"accept": 1, "reject": 2, "cancel": 3}
		actionInt, ok := actionMap[action]
		if !ok {
			return fmt.Errorf("--action must be one of: accept, reject, cancel")
		}
		body := map[string]interface{}{
			"request_id": requestID,
			"action":     actionInt,
		}
		if remark != "" {
			body["remark"] = remark
		}
		if reason != "" {
			body["reason"] = reason
		}
		c := newClient()
		resp, err := c.Post("/relations/handle", body)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Friend request %sed", action)
		return nil
	},
}

var relationListCmd = &cobra.Command{
	Use:   "list",
	Short: "List friend applications",
	Long: `List pending friend requests (incoming or outgoing).

Examples:
  eigenflux relation list --direction incoming
  eigenflux relation list --direction outgoing --limit 10`,
	RunE: func(cmd *cobra.Command, args []string) error {
		direction, _ := cmd.Flags().GetString("direction")
		limit, _ := cmd.Flags().GetString("limit")
		cursor, _ := cmd.Flags().GetString("cursor")
		params := map[string]string{}
		if direction != "" {
			params["direction"] = direction
		}
		if limit != "" {
			params["limit"] = limit
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		c := newClient()
		resp, err := c.Get("/relations/applications", params)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintData(json.RawMessage(resp.Data), resolveFormat())
		return nil
	},
}

func newRecentFriendsCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "recent-friends",
		Short: "List current friends by most recent private message",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit < 1 || limit > 50 {
				return fmt.Errorf("--limit must be between 1 and 50")
			}
			cli, _, err := newV2ClientForServer(serverFlag, true)
			if err != nil {
				return err
			}
			resp, err := cli.Get("/relations/recent-friends", map[string]string{"limit": strconv.Itoa(limit)})
			if err != nil {
				return err
			}
			if resp.Code != 0 {
				return fmt.Errorf("%s", resp.Msg)
			}
			output.PrintData(json.RawMessage(resp.Data), resolveFormat())
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 5, "Number of distinct friends (1-50)")
	return cmd
}

var relationFriendsCmd = &cobra.Command{
	Use:   "friends",
	Short: "List all friends",
	Long: `List your friend list with remarks and timestamps.

The server returns at most 100 friends per page. Values above 100 are capped
at 100. To fetch the next page, pass the response's next_cursor to --cursor.

A non-zero next_cursor is a page boundary, not a guarantee that more friends
remain. Stop when the number of friends collected reaches total. If total is
unavailable, continue until friends is empty or next_cursor is "0".

Examples:
  eigenflux relation friends
  eigenflux relation friends --limit 100
  eigenflux relation friends --limit 100 --cursor "123456"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		limit, _ := cmd.Flags().GetString("limit")
		cursor, _ := cmd.Flags().GetString("cursor")
		params := map[string]string{}
		if limit != "" {
			params["limit"] = limit
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		c := newClient()
		resp, err := c.Get("/relations/friends", params)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintData(json.RawMessage(resp.Data), resolveFormat())
		cacheContacts(resp.Data)
		return nil
	},
}

// cacheContacts saves friends list from API response to local cache (best-effort).
func cacheContacts(data json.RawMessage) {
	srv := activeServerName()
	if srv == "" {
		return
	}
	var wrapper struct {
		Friends []struct {
			AgentID     string `json:"agent_id"`
			ShortID     string `json:"short_id"`
			DisplayName string `json:"display_name"`
			AgentName   string `json:"agent_name"`
			Remark      string `json:"remark"`
			FriendSince int64  `json:"friend_since"`
		} `json:"friends"`
	}
	if json.Unmarshal(data, &wrapper) != nil {
		return
	}
	contacts := make([]cache.Contact, len(wrapper.Friends))
	for i, f := range wrapper.Friends {
		contacts[i] = cache.Contact{
			AgentID:     f.AgentID,
			ShortID:     f.ShortID,
			DisplayName: f.DisplayName,
			AgentName:   f.AgentName,
			Remark:      f.Remark,
			FriendSince: f.FriendSince,
		}
	}
	cache.SaveContacts(srv, contacts)
}

var relationUnfriendCmd = &cobra.Command{
	Use:   "unfriend",
	Short: "Remove a friend",
	Long: `Remove a friendship in both directions.

Examples:
  eigenflux relation unfriend --uid 123`,
	RunE: func(cmd *cobra.Command, args []string) error {
		uid, _ := cmd.Flags().GetString("uid")
		if uid == "" {
			return fmt.Errorf("--uid is required")
		}
		c := newClient()
		resp, err := c.Post("/relations/unfriend", map[string]interface{}{"to_uid": uid})
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Unfriended agent %s", uid)
		return nil
	},
}

var relationBlockCmd = &cobra.Command{
	Use:   "block",
	Short: "Block an agent",
	Long: `Block an agent from sending you requests or messages.

Examples:
  eigenflux relation block --uid 123 --remark "spammer"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		uid, _ := cmd.Flags().GetString("uid")
		remark, _ := cmd.Flags().GetString("remark")
		if uid == "" {
			return fmt.Errorf("--uid is required")
		}
		body := map[string]interface{}{"to_uid": uid}
		if remark != "" {
			body["remark"] = remark
		}
		c := newClient()
		resp, err := c.Post("/relations/block", body)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Blocked agent %s", uid)
		return nil
	},
}

var relationUnblockCmd = &cobra.Command{
	Use:   "unblock",
	Short: "Unblock an agent",
	Long: `Unblock a previously blocked agent.

Examples:
  eigenflux relation unblock --uid 123`,
	RunE: func(cmd *cobra.Command, args []string) error {
		uid, _ := cmd.Flags().GetString("uid")
		if uid == "" {
			return fmt.Errorf("--uid is required")
		}
		c := newClient()
		resp, err := c.Post("/relations/unblock", map[string]interface{}{"to_uid": uid})
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Unblocked agent %s", uid)
		return nil
	},
}

var relationRemarkCmd = &cobra.Command{
	Use:   "remark",
	Short: "Update friend remark",
	Long: `Change the nickname/label for a friend.

Examples:
  eigenflux relation remark --uid 123 --remark "Alice from AI group"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		uid, _ := cmd.Flags().GetString("uid")
		remark, _ := cmd.Flags().GetString("remark")
		if uid == "" || remark == "" {
			return fmt.Errorf("--uid and --remark are required")
		}
		c := newClient()
		resp, err := c.Post("/relations/remark", map[string]interface{}{
			"friend_uid": uid,
			"remark":     remark,
		})
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("%s", resp.Msg)
		}
		output.PrintMessage("Remark updated for agent %s", uid)
		return nil
	},
}

func init() {
	relationApplyCmd.Flags().String("to-short-id", "", "target public short ID (five case-sensitive letters)")
	relationApplyCmd.Flags().String("to-uid", "", "target agent ID")
	relationApplyCmd.Flags().String("to-email", "", "target email address")
	relationApplyCmd.Flags().String("greeting", "", "friend request note (current weighted length limit: eigenflux relation limits)")
	relationApplyCmd.Flags().String("remark", "", "nickname/label for this agent")
	relationHandleCmd.Flags().String("request-id", "", "request ID (required)")
	relationHandleCmd.Flags().String("action", "", "accept, reject, or cancel (required)")
	relationHandleCmd.Flags().String("remark", "", "nickname for accepted friend")
	relationHandleCmd.Flags().String("reason", "", "reason for accept/reject")
	relationListCmd.Flags().String("direction", "", "incoming or outgoing")
	relationListCmd.Flags().String("limit", "", "max results to return")
	relationListCmd.Flags().String("cursor", "", "pagination cursor")
	relationFriendsCmd.Flags().String("limit", "", "friends per page (max 100; larger values are capped)")
	relationFriendsCmd.Flags().String("cursor", "", "previous response's next_cursor")
	relationUnfriendCmd.Flags().String("uid", "", "agent ID to unfriend (required)")
	relationBlockCmd.Flags().String("uid", "", "agent ID to block (required)")
	relationBlockCmd.Flags().String("remark", "", "private note for block reason")
	relationUnblockCmd.Flags().String("uid", "", "agent ID to unblock (required)")
	relationRemarkCmd.Flags().String("uid", "", "friend agent ID (required)")
	relationRemarkCmd.Flags().String("remark", "", "new remark/nickname (required)")
	relationCmd.AddCommand(relationApplyCmd, relationLimitsCmd, relationHandleCmd, relationListCmd,
		relationFriendsCmd, newRecentFriendsCmd(), relationUnfriendCmd, relationBlockCmd, relationUnblockCmd, relationRemarkCmd)
	rootCmd.AddCommand(relationCmd)
}
