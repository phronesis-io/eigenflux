package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

func TestNotificationOnlyScanResumesPastLegacyBacklog(t *testing.T) {
	requests, acks := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/notifications/ack" {
			var body struct {
				Notifications []map[string]string `json:"notifications"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Notifications) != 1 || body.Notifications[0]["source_type"] != "commission_order" {
				t.Error("acknowledged an unowned legacy notification", err, body)
			}
			acks++
			io.WriteString(out, `{"code":0,"data":{}}`)
			return
		}
		requests++
		pageIndex, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		page := commissionNotificationPage{HasMore: true, NextCursor: strconv.Itoa(pageIndex + 1), Notifications: []json.RawMessage{json.RawMessage(`{"source_type":"milestone","notification_id":"1"}`)}}
		if pageIndex == commissionPollPages {
			page = commissionNotificationPage{Notifications: []json.RawMessage{commissionTestNotification(81, 901, "42")}}
		}
		json.NewEncoder(out).Encode(map[string]interface{}{"code": 0, "data": page})
	}))
	defer server.Close()
	watch := newNotificationWatch(t, server.URL)
	for cycle := 0; cycle < 2; cycle++ {
		if err := watch.pollCommissionNotifications(context.Background()); err != nil {
			t.Fatal(err)
		}
		if requests != cycle*(commissionPollPages+1)+commissionPollPages || acks != cycle {
			t.Fatal("scan did not remain bounded or reset after a complete walk", requests, acks)
		}
		if err := watch.pollCommissionNotifications(context.Background()); err != nil {
			t.Fatal(err)
		}
		if requests != (cycle+1)*(commissionPollPages+1) || acks != cycle+1 {
			t.Fatal("orders behind legacy backlog were starved", requests, acks)
		}
	}
	if pending, _ := watch.desktop.Counts(); pending != 1 {
		t.Fatal("duplicate delivery after complete rescan", pending)
	}
}

func TestNotificationScanRetriesFailedSinkAfterResumedWalk(t *testing.T) {
	acks, requests := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/notifications/ack" {
			acks++
			io.WriteString(out, `{"code":0,"data":{}}`)
			return
		}
		requests++
		index, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		page := commissionNotificationPage{HasMore: index < commissionPollPages, NextCursor: strconv.Itoa(index + 1), Notifications: []json.RawMessage{}}
		if index == 0 {
			page.Notifications = []json.RawMessage{moderationTestNotification("42", "review")}
		}
		json.NewEncoder(out).Encode(map[string]interface{}{"code": 0, "data": page})
	}))
	defer server.Close()
	watch := newCommissionWatch(t, server.URL, "commission_order")
	path := moderationInboxPath(watch.home, watch.scope)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := watch.pollCommissionNotifications(context.Background()); err == nil {
		t.Fatal("sink failure hidden")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := watch.pollCommissionNotifications(context.Background()); err != nil {
		t.Fatal(err)
	}
	if acks != 0 || requests != commissionPollPages+1 {
		t.Fatal("did not finish the bounded scan before retry", requests, acks)
	}
	if err := watch.pollCommissionNotifications(context.Background()); err != nil {
		t.Fatal(err)
	}
	if acks != 1 {
		t.Fatal("failed row was skipped after scan reset", acks)
	}
}

func TestNotificationScanDetectsCursorCycleAcrossPolls(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		requests++
		cursor := strconv.Itoa(requests)
		if requests > commissionPollPages {
			cursor = "1"
		}
		fmt.Fprintf(out, `{"code":0,"data":{"notifications":[],"has_more":true,"next_cursor":%q}}`, cursor)
	}))
	defer server.Close()
	watch := newNotificationWatch(t, server.URL)
	if err := watch.pollCommissionNotifications(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := watch.pollCommissionNotifications(context.Background()); err == nil || requests != commissionPollPages+1 || watch.commissionPollCursor != "" {
		t.Fatal("cursor cycle crossed polling boundary", requests, err)
	}
}

func TestNotificationScanRecoversPageFailure(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(strconv.FormatBool(invalid), func(t *testing.T) {
			requests := 0
			var retriedCursor string
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				requests++
				if requests == commissionPollPages+1 {
					if invalid {
						out.WriteHeader(http.StatusBadRequest)
						io.WriteString(out, `{"code":400,"error_code":"INVALID_NOTIFICATION_PAGE","msg":"invalid page"}`)
					} else {
						out.WriteHeader(http.StatusServiceUnavailable)
						io.WriteString(out, `{"code":503,"msg":"unavailable"}`)
					}
					return
				}
				if requests == commissionPollPages+2 {
					retriedCursor = r.URL.Query().Get("cursor")
					io.WriteString(out, `{"code":0,"data":{"notifications":[],"has_more":false}}`)
					return
				}
				fmt.Fprintf(out, `{"code":0,"data":{"notifications":[],"has_more":true,"next_cursor":%q}}`, strconv.Itoa(requests))
			}))
			defer server.Close()
			watch := newNotificationWatch(t, server.URL)
			if err := watch.pollCommissionNotifications(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := watch.pollCommissionNotifications(context.Background()); err == nil {
				t.Fatal("page error hidden")
			}
			if err := watch.pollCommissionNotifications(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := strconv.Itoa(commissionPollPages)
			if invalid {
				want = ""
			}
			if retriedCursor != want {
				t.Fatalf("recovery cursor=%q, want %q", retriedCursor, want)
			}
		})
	}
}
