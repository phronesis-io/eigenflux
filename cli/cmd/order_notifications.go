package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/maintenance"
	watchstate "cli.eigenflux.ai/internal/watch"
)

type orderNotification struct {
	NotificationID string                   `json:"notification_id"`
	SourceType     string                   `json:"source_type"`
	Type           string                   `json:"type"`
	CreatedAt      int64                    `json:"created_at"`
	Payload        orderNotificationPayload `json:"payload"`
}

type orderNotificationPayload struct {
	FundingSource    string                             `json:"funding_source"`
	WaitReason       string                             `json:"wait_reason"`
	ReviewID         notificationID                     `json:"review_id"`
	ReviewScore      int32                              `json:"review_score"`
	OrderID          notificationID                     `json:"order_id"`
	OrderVersion     int64                              `json:"order_version"`
	RecipientRole    string                             `json:"recipient_role"`
	State            string                             `json:"state"`
	FromState        string                             `json:"from_state"`
	ToState          string                             `json:"to_state"`
	CommandKind      string                             `json:"command_kind"`
	ActorKind        string                             `json:"actor_kind"`
	EventKind        string                             `json:"event_kind"`
	SnapshotID       notificationID                     `json:"snapshot_id"`
	OccurredAt       int64                              `json:"occurred_at"`
	PaymentDueAt     int64                              `json:"payment_due_at"`
	SellerConfirmDue int64                              `json:"seller_confirm_due_at"`
	DeliveryDueAt    int64                              `json:"delivery_due_at"`
	BuyerConfirmDue  int64                              `json:"buyer_confirm_due_at"`
	DeliveryReview   *dispatch.CommissionDeliveryReview `json:"delivery_review,omitempty"`
}

type notificationID int64

func (id *notificationID) UnmarshalJSON(raw []byte) error {
	text := strings.TrimSpace(string(raw))
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		text = value
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid notification ID: %w", err)
	}
	*id = notificationID(value)
	return nil
}

func (id notificationID) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(id), 10))
}

func drainCommissionNotifications(api *client.Client, format, language string, writer io.Writer) error {
	if api == nil {
		return nil
	}
	owned, err := orderNotificationsOwnedByWatch(api)
	if err != nil {
		return err
	}
	if owned {
		return nil
	}
	expected, err := watchBindingIdentity()
	if err != nil {
		return err
	}
	if strings.TrimRight(api.BaseURL, "/") != strings.TrimRight(expected.Endpoint, "/")+"/api/v2" {
		return errWatchConfiguration
	}
	cursor := ""
	for {
		params := map[string]string{"limit": "50"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		credentials, err := refreshPinnedV2Credentials(context.Background(), expected.Server, expected.Endpoint, false, expected.AgentID, expected.PrincipalID)
		if err != nil {
			return err
		}
		readAPI := *api
		readAPI.Token = credentials.AccessToken
		readAPI.OnUnauthorized = func() (string, error) {
			refreshed, err := refreshPinnedV2Credentials(context.Background(), expected.Server, expected.Endpoint, true, expected.AgentID, expected.PrincipalID)
			if err != nil {
				return "", err
			}
			return refreshed.AccessToken, nil
		}
		response, err := readAPI.Get("/notifications/pending", params)
		if err != nil {
			return fmt.Errorf("list pending notifications: %w", err)
		}
		if response.Code != 0 {
			return fmt.Errorf("list pending notifications: %s", response.Msg)
		}
		var page commissionNotificationPage
		if err := json.Unmarshal(response.Data, &page); err != nil {
			return fmt.Errorf("parse pending notifications: %w", err)
		}
		var listingEvents []maintenance.Event
		err = auth.WithV2CredentialsLockContext(context.Background(), expected.Server, 35*time.Second, func() error {
			current, err := watchBindingIdentity()
			if err != nil {
				return err
			}
			if !sameBindingIdentity(expected, current) {
				return errWatchIdentity
			}
			owned, err = orderNotificationsOwnedByWatch(api)
			if err != nil {
				return err
			}
			credentials, err := auth.LoadV2Credentials(expected.Server)
			if err != nil {
				return err
			}
			ackAPI := *api
			ackAPI.Token, ackAPI.OnUnauthorized = credentials.AccessToken, nil
			moderationOwned, moderationOwnerKnown := false, false
			ackItems := make([]map[string]string, 0, len(page.Notifications))
			for _, raw := range page.Notifications {
				var header struct {
					Source string `json:"source_type"`
				}
				if json.Unmarshal(raw, &header) != nil {
					continue
				}
				if header.Source == moderationNotificationSource {
					if !moderationOwnerKnown {
						moderationOwned, err = moderationNotificationsOwnedByWatch(api)
						if err != nil {
							return err
						}
						moderationOwnerKnown = true
					}
					if moderationOwned {
						continue
					}
					notice, err := parseModerationNotification(raw, expected.AgentID)
					if err != nil {
						continue
					}
					fresh, err := saveModerationNotice(expected.Home, expected.Scope, expected.AgentID, notice)
					if err != nil {
						return err
					}
					if fresh {
						if err := renderModerationNotification(writer, format, language, notice); err != nil {
							return err
						}
					}
					if fresh && notice.Payload.Status == "published" {
						listingEvents = append(listingEvents, listingQueueEvent(listingNoticeObservation(notice), "skipped", "legacy_stream"))
					}
					ackItems = append(ackItems, map[string]string{"notification_id": strconv.FormatInt(int64(notice.ID), 10), "source_type": moderationNotificationSource})
					continue
				}
				if header.Source != "commission_order" || owned {
					continue
				}
				var notification orderNotification
				if err := json.Unmarshal(raw, &notification); err != nil {
					return err
				}
				if err := validateOrderNotification(notification); err != nil {
					return err
				}
				if err := renderOrderNotification(writer, format, language, notification); err != nil {
					return fmt.Errorf("write Order notification: %w", err)
				}
				ackItems = append(ackItems, map[string]string{
					"notification_id": notification.NotificationID,
					"source_type":     notification.SourceType,
					"receipt_kind":    "displayed",
				})
			}
			if len(ackItems) > 0 {
				ackResponse, err := postNotificationACK(&ackAPI, ackItems)
				if err != nil {
					return fmt.Errorf("acknowledge Order notifications: %w", err)
				}
				if ackResponse.Code != 0 {
					return fmt.Errorf("acknowledge Order notifications: %s", ackResponse.Msg)
				}
			}
			return nil
		})
		scope := maintenance.Scope{Home: expected.Home, Server: expected.Server, AgentID: expected.AgentID}
		_ = maintenance.RecordListingBroadcasts(scope, listingEvents)
		if err != nil {
			return err
		}
		if !page.HasMore {
			return nil
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			return fmt.Errorf("pending notification cursor did not advance")
		}
		cursor = page.NextCursor
	}
}

// A persisted binding keeps ownership while watch is stopped. A legacy stream
// must not render and ACK work already assigned to the durable dispatch inbox.
func orderNotificationsOwnedByWatch(api *client.Client) (bool, error) {
	return notificationsOwnedByWatch(api, false)
}
func moderationNotificationsOwnedByWatch(api *client.Client) (bool, error) {
	return notificationsOwnedByWatch(api, true)
}
func notificationsOwnedByWatch(api *client.Client, moderation bool) (bool, error) {
	cfg, err := config.Load()
	if err != nil {
		return false, err
	}
	srv, err := cfg.GetActive(serverFlag)
	if err != nil {
		return false, err
	}
	home, err := watchstate.CanonicalHome(config.HomeDir())
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(dispatch.BindingPath(home, srv.Name)); os.IsNotExist(err) {
		owner, err := readNotificationWatch(home, srv.Name)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		expected, err := watchBindingIdentity()
		if err != nil {
			return false, err
		}
		if !sameBindingIdentity(owner, expected) {
			return false, errWatchIdentity
		}
		if strings.TrimRight(api.BaseURL, "/") != strings.TrimRight(owner.Endpoint, "/")+"/api/v2" {
			return false, errWatchConfiguration
		}
		return true, nil
	} else if err != nil {
		return false, err
	}
	binding, err := dispatch.ReadBinding(home, srv.Name)
	if err != nil {
		return false, err
	}
	if !moderation && !binding.Handles("commission_order") {
		return false, nil
	}
	expected, err := watchBindingIdentity()
	if err != nil {
		return false, err
	}
	if !sameBindingIdentity(binding, expected) {
		return false, errWatchIdentity
	}
	if strings.TrimRight(api.BaseURL, "/") != strings.TrimRight(binding.Endpoint, "/")+"/api/v2" {
		return false, errWatchConfiguration
	}
	return true, nil
}

func validateOrderNotification(notification orderNotification) error {
	notificationID, err := strconv.ParseInt(notification.NotificationID, 10, 64)
	if err != nil || notificationID <= 0 {
		return fmt.Errorf("invalid Order notification ID")
	}
	payload := notification.Payload
	if payload.OrderID <= 0 || payload.OrderVersion <= 0 || payload.SnapshotID <= 0 || payload.OccurredAt <= 0 ||
		(payload.RecipientRole != "buyer" && payload.RecipientRole != "seller") || payload.ToState == "" {
		return fmt.Errorf("invalid Order notification payload %s", notification.NotificationID)
	}
	return nil
}

func renderOrderNotification(writer io.Writer, format, language string, notification orderNotification) error {
	if format == "json" {
		return json.NewEncoder(writer).Encode(map[string]interface{}{
			"type": "commission_order_notification", "notification": notification,
		})
	}
	role, summary := localizedOrderNotificationText(language, notification.Type, notification.Payload)
	timestamp := time.UnixMilli(notification.Payload.OccurredAt).Format("2006-01-02 15:04:05")
	_, err := fmt.Fprintf(writer, "[%s] %s #%d v%d · %s · %s\n", timestamp,
		localizedOrderLabel(language), int64(notification.Payload.OrderID), notification.Payload.OrderVersion, role, summary)
	return err
}

func localizedOrderLabel(language string) string {
	if language == "zh" {
		return "订单"
	}
	return "Order"
}

// Result notices can keep the same order state and version. Resolve their fixed
// event text before falling back to the ordinary state-change description.
func localizedOrderNotificationText(language, notificationType string, payload orderNotificationPayload) (string, string) {
	role, fallback := localizedOrderNotification(language, payload.RecipientRole, payload.ToState)
	for _, kind := range []string{payload.EventKind, notificationType} {
		if commissionManualReviewResult(kind, payload) {
			copy := commissionDesktopCardTitles["delivery_manual_review"]
			if language == "zh" {
				return role, copy.zh
			}
			return role, copy.en
		}
		if summary := commissionResultNotificationText(language, kind); summary != "" {
			return role, summary
		}
		if kind == "order.reminder.buyer_confirmation_24h.v1" {
			if language == "zh" {
				return role, "售后期即将结束"
			}
			return role, "The after-sales period ends soon"
		}
	}
	if key := commissionDeliveryReviewCopyKey(payload); key != "" {
		copy := commissionDesktopCardTitles[key]
		if language == "zh" {
			return role, copy.zh
		}
		return role, copy.en
	}
	afterSales := map[string]struct{ zh, en string }{
		"refund_requested":     {"退款申请待平台处理", "Refund request pending platform review"},
		"complaint_filed":      {"投诉待平台处理", "Complaint pending platform review"},
		"after_sales_declined": {"售后申请已驳回", "After-sales request declined"},
		"after_sales_resolved": {"售后事项已处理", "After-sales request resolved"},
	}[payload.CommandKind]
	if afterSales.zh != "" {
		if language == "zh" {
			return role, afterSales.zh
		}
		return role, afterSales.en
	}
	if payload.CommandKind == "reject_order" && payload.ToState == "cancelled" {
		if language == "zh" {
			return role, "商家已拒单"
		}
		return role, "Seller declined the order"
	}
	return role, fallback
}

// A nonempty result also marks these events as informational: they never start
// Agent inspection or funds operations, regardless of the reported order state.
func commissionResultNotificationText(language, kind string) string {
	var zh, en string
	switch kind {
	case "order.review.created.v1":
		zh, en = "订单收到新评价", "New order review received"
	case "order.refund.processing_error.v1":
		zh, en = "退款处理异常，系统正在重试", "Refund processing issue; automatic retry in progress"
	case "order.refund.completed.v1":
		zh, en = "订单已取消，款项已退回", "Order cancelled; payment refunded"
	case "order.settlement.processing_error.v1":
		zh, en = "收益入账异常，系统正在重试", "Earnings credit issue; automatic retry in progress"
	case "order.settlement.completed.v1":
		zh, en = "订单收益已入账", "Order earnings credited to your platform wallet"
	case "order.validation.processing_error.v1":
		zh, en = "交付检查暂时异常，系统正在重试", "Delivery check temporarily unavailable; automatic retry in progress"
	}
	if language == "zh" {
		return zh
	}
	return en
}

func localizedOrderNotification(language, role, state string) (string, string) {
	if language == "zh" {
		roleName := map[string]string{"buyer": "买方", "seller": "卖方"}[role]
		if roleName == "" {
			roleName = "参与方"
		}
		summary := map[string]string{
			"awaiting_payment": "等待买方付款", "pending_payment": "等待买方付款",
			"awaiting_materials": "历史材料状态（已废弃，系统自动推进）", "preparing_materials": "历史材料状态（已废弃，系统自动推进）",
			"awaiting_seller": "等待卖方 Agent 检查接单", "in_progress": "卖方履约中",
			"validating": "平台验收中", "delivered": "交付待买方验收",
			"awaiting_buyer_confirmation": "交付已通过平台检查", "completed": "订单已完成",
			"cancelled": "订单已取消", "rejected": "订单已拒绝", "expired": "订单已过期",
			"refunding": "退款处理中", "refund_pending": "退款处理中", "refunded": "订单已退款",
		}[state]
		if summary == "" {
			summary = "订单已更新"
		}
		return roleName, summary
	}
	roleName := map[string]string{"buyer": "Buyer", "seller": "Seller"}[role]
	if roleName == "" {
		roleName = "Participant"
	}
	summary := map[string]string{
		"awaiting_payment": "Waiting for buyer payment", "pending_payment": "Waiting for buyer payment",
		"awaiting_materials": "Retired material state; automatic transition pending", "preparing_materials": "Retired material state; automatic transition pending",
		"awaiting_seller": "Awaiting seller Agent inspection and acceptance", "in_progress": "Fulfillment in progress",
		"validating": "Platform validation in progress", "delivered": "Delivery awaiting buyer review",
		"awaiting_buyer_confirmation": "Delivery passed the platform check", "completed": "Order completed",
		"cancelled": "Order cancelled", "rejected": "Order rejected", "expired": "Order expired",
		"refunding": "Refund in progress", "refund_pending": "Refund in progress", "refunded": "Order refunded",
	}[state]
	if summary == "" {
		summary = "Order updated"
	}
	return roleName, summary
}

// Observation metadata stays outside the legacy ACK body. Older gateways ignore
// the header; omitting it never changes the acknowledgement request.
func postNotificationACK(api *client.Client, items []map[string]string) (*client.APIResponse, error) {
	wire := make([]map[string]string, 0, len(items))
	receipts := make(map[string]string)
	for _, item := range items {
		copy := make(map[string]string, len(item))
		for key, value := range item {
			if key != "receipt_kind" {
				copy[key] = value
			}
		}
		wire = append(wire, copy)
		if item["source_type"] == "commission_order" && item["receipt_kind"] != "" {
			receipts[item["notification_id"]] = item["receipt_kind"]
		}
	}
	headers := make(map[string]string)
	if len(receipts) > 0 && len(receipts) <= 50 {
		if raw, err := json.Marshal(receipts); err == nil && len(raw) <= 8192 {
			headers["X-EigenFlux-Notification-Receipts"] = string(raw)
		}
	}
	return api.PostWithHeaders("/notifications/ack", map[string]interface{}{"notifications": wire}, headers)
}
