package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/maintenance"
)

func TestMaintenanceFailureMetadataUploadsToStrictOldGatewayWithoutBlockingQueue(t *testing.T) {
	type oldOuter struct {
		Environment maintenance.RuntimeEnvironment `json:"environment"`
		Scheduler   *maintenance.SchedulerReadback `json:"scheduler,omitempty"`
	}
	type oldEvent struct {
		maintenance.Event
		OuterLoop *oldOuter `json:"outer_loop,omitempty"`
	}
	scope := maintenance.Scope{Home: t.TempDir(), Server: "test", AgentID: "42"}
	failed := maintenance.NewEvent(maintenance.NewID(), "watch", "auto", "skills", "failed")
	failed.ErrorCode = "skills_failed"
	failed.OuterLoop = &maintenance.OuterLoopObservation{Environment: maintenance.DetectRuntimeEnvironment(), FailureReason: "skills_target_unresolved"}
	ordinary := maintenance.NewEvent(maintenance.NewID(), "cli", "auto", "check", "started")
	for _, e := range []maintenance.Event{failed, ordinary} {
		if err := maintenance.Record(scope, e); err != nil {
			t.Fatal(err)
		}
	}
	// Ensure this fixture really rejects the new nested body field.
	raw, _ := json.Marshal(map[string]interface{}{"events": []maintenance.Event{failed}})
	var baseline struct {
		Events []oldEvent `json:"events"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&baseline) == nil {
		t.Fatal("old gateway fixture accepted new body field")
	}
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v2/maintenance/events:batch" {
			t.Error(r.URL.Path)
		}
		var reasons map[string]string
		if err := json.Unmarshal([]byte(r.Header.Get(watchFailuresHeader)), &reasons); err != nil || reasons[failed.EventID] != "skills_target_unresolved" || len(reasons) != 1 {
			t.Errorf("wrong metadata: %v %v", reasons, err)
		}
		var body struct {
			Events []oldEvent `json:"events"`
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&body); err != nil {
			t.Errorf("old gateway rejected body: %v", err)
			http.Error(w, "unknown field", 400)
			return
		}
		if len(body.Events) != 2 {
			t.Errorf("mixed batch lost: %+v", body)
		} else if body.Events[0].ErrorCode != "skills_failed" {
			t.Errorf("watch error code lost: %+v", body.Events[0])
		}
		if failed.OuterLoop.FailureReason != "skills_target_unresolved" {
			t.Error("source event mutated")
		}
		state, err := maintenance.Snapshot(scope)
		if err != nil || len(state.Events) != 2 || state.Events[0].OuterLoop.FailureReason != "skills_target_unresolved" {
			t.Errorf("local journal changed before ACK: %+v %v", state, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"accepted_events":2}}`))
	}))
	defer api.Close()
	c := client.New(api.URL+"/api/v2", "token", "test", client.Meta{})
	if err := maintenance.Flush(scope, time.Now(), func(events []maintenance.Event) error { _, err := postMaintenanceEvents(c, events); return err }); err != nil {
		t.Fatal(err)
	}
	state, err := maintenance.Snapshot(scope)
	if err != nil || len(state.Events) != 0 || state.Failures != 0 || state.NextFlush != 0 || calls != 1 {
		t.Fatalf("compatibility upload blocked queue: %+v calls=%d err=%v", state, calls, err)
	}
	if failed.OuterLoop.FailureReason != "skills_target_unresolved" {
		t.Fatal("original detail lost")
	}
}

func TestMaintenanceRuntimeFailureUploadDrainsBatchAfterLegacyRejection(t *testing.T) {
	scope := maintenance.Scope{Home: t.TempDir(), Server: "test", AgentID: "42"}
	cycle, err := maintenance.StartCycle(scope, "full", []string{"feed"}, maintenance.RuntimeObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if err := maintenance.ReportCycleWithErrorCode(scope, cycle.ID, "feed", "failed", "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := maintenance.ReportCycle(scope, cycle.ID, "cycle", "failed"); err != nil {
		t.Fatal(err)
	}
	queued, err := maintenance.Snapshot(scope)
	if err != nil || len(queued.Events) != 4 || queued.Events[2].ErrorCode != "timeout" {
		t.Fatalf("unexpected queued receipts: %+v, %v", queued.Events, err)
	}
	failedID := queued.Events[2].EventID
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Events []maintenance.Event `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Events) != len(queued.Events) {
			t.Errorf("unexpected batch: %+v, %v", body, err)
			http.Error(w, "invalid batch", http.StatusBadRequest)
			return
		}
		for i, event := range body.Events {
			if event.EventID != queued.Events[i].EventID || event.Runtime == nil {
				t.Errorf("runtime receipt changed: %+v", event)
			}
			// The old gateway rejects any runtime error code in the request body.
			if event.ErrorCode != "" {
				http.Error(w, "unexpected runtime metadata", http.StatusBadRequest)
				return
			}
		}
		var failures map[string]string
		if err := json.Unmarshal([]byte(r.Header.Get(runtimeFailuresHeader)), &failures); err != nil || len(failures) != 1 || failures[failedID] != "timeout" {
			t.Errorf("unexpected runtime failure header: %v, %v", failures, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"code":0,"data":{"accepted_events":4}}`))
	}))
	defer api.Close()
	c := client.New(api.URL+"/api/v2", "token", "test", client.Meta{})
	now := time.Now()
	err = maintenance.Flush(scope, now, func(events []maintenance.Event) error {
		_, err := c.Post("/maintenance/events:batch", map[string]interface{}{"events": events})
		return err
	})
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("legacy gateway should reject in-body error codes: %v", err)
	}
	if err := maintenance.Flush(scope, now.Add(time.Minute), func(events []maintenance.Event) error {
		_, err := postMaintenanceEvents(c, events)
		if events[2].ErrorCode != "timeout" {
			t.Error("upload mutated the queued failure category")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	state, err := maintenance.Snapshot(scope)
	if err != nil || len(state.Events) != 0 || state.RuntimeFailures != 0 || state.RuntimeNextFlush != 0 || calls.Load() != 2 {
		t.Fatalf("old gateway blocked runtime receipts: %+v, calls=%d, err=%v", state, calls.Load(), err)
	}
}

func TestPMOwnerNoticeDoesNotBlockLegacyMaintenanceUpload(t *testing.T) {
	pm := maintenance.NewEvent(maintenance.NewID(), "notifier", "auto", "pm_owner_notice", "submitted")
	pm.Source, pm.Platform = "heartbeat", "darwin"
	legacy := maintenance.NewEvent(maintenance.NewID(), "cli", "auto", "check", "started")
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch struct{ Events []maintenance.Event }
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch calls.Add(1) {
		case 1:
			if len(batch.Events) != 2 {
				t.Errorf("expected the full batch, got %+v", batch.Events)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"INVALID_MAINTENANCE_EVENT","message":"uninstall metadata requires uninstall phase"}}`))
		case 2:
			if len(batch.Events) != 1 || batch.Events[0].EventID != legacy.EventID {
				t.Errorf("expected only legacy maintenance, got %+v", batch.Events)
			}
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			t.Error("unexpected extra upload")
		}
	}))
	defer api.Close()
	c := &client.Client{BaseURL: api.URL, HTTPClient: api.Client()}
	if _, err := postMaintenanceEvents(c, []maintenance.Event{pm, legacy}); err != nil || calls.Load() != 2 {
		t.Fatalf("legacy upload failed after %d calls: %v", calls.Load(), err)
	}
}

func TestBackgroundMaintenanceOpensClientOnlyWhenReady(t *testing.T) {
	scope := maintenance.Scope{Home: t.TempDir(), Server: "test", AgentID: "1"}
	endpoint := "https://example.invalid"
	cached := &auth.V2Credentials{AccessToken: "fixture", Scopes: []string{"onboarding:write"}}
	openErr := errors.New("test credential refresh")
	opens := 0
	flush := func() error {
		return flushBackgroundMaintenance(scope, endpoint, cached, func() (*client.Client, error) {
			opens++
			return nil, openErr
		}, nil)
	}
	if err := flush(); err != nil || opens != 0 {
		t.Fatalf("empty queue opened client %d times: %v", opens, err)
	}
	event := maintenance.NewEvent(maintenance.NewID(), "cli", "auto", "adoption", "runtime_ready")
	event.ToVersion, event.RunningVersion = "1.0.33", "1.0.33"
	if err := maintenance.Record(scope, event); err != nil {
		t.Fatal(err)
	}
	if err := flush(); err != nil || opens != 0 {
		t.Fatalf("onboarding pause opened client %d times: %v", opens, err)
	}
	cached.Scopes = []string{"settings:write"}
	if err := flush(); !errors.Is(err, openErr) || opens != 1 {
		t.Fatalf("ready batch opened client %d times: %v", opens, err)
	}
	if err := flush(); err != nil || opens != 1 {
		t.Fatalf("retry backoff opened client %d times: %v", opens, err)
	}
}

func TestPMOwnerNoticeDetailsKeepLegacyWireAndExistingNoticeID(t *testing.T) {
	noticeID := maintenance.NewID()
	pm := maintenance.NewEvent(noticeID, "watch", "auto", "pm_owner_notice", "unconfirmed")
	pm.Source, pm.Platform = "codex", "darwin"
	pm.ReasonCategory, pm.ErrorCode, pm.PMReadback = "readback", "timeout", "delivered"
	if err := maintenance.Validate(pm); err != nil {
		t.Fatal(err)
	}
	bad := pm
	bad.ErrorCode = "arbitrary host error text"
	if maintenance.Validate(bad) == nil {
		t.Fatal("accepted raw error text")
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch struct{ Events []maintenance.Event }
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Events) != 1 {
			t.Errorf("unexpected wire batch: %+v, %v", batch, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wire := batch.Events[0]
		if wire.AttemptID != noticeID || wire.EventID != pm.EventID || wire.Result != "unconfirmed" ||
			wire.ErrorCode != "" || wire.ReasonCategory != "" || wire.PMReadback != "" {
			t.Errorf("changed the original receipt: %+v", wire)
		}
		var extras map[string]string
		if err := json.Unmarshal([]byte(r.Header.Get(pmNoticeDetailsHeader)), &extras); err != nil ||
			extras[pm.EventID] != "readback:timeout:delivered" {
			t.Errorf("incorrect details header: %v, %v", extras, err)
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer api.Close()
	c := &client.Client{BaseURL: api.URL, HTTPClient: api.Client()}
	if _, err := postMaintenanceEvents(c, []maintenance.Event{pm}); err != nil {
		t.Fatal(err)
	}
}

func TestPMNoticeDiagnosticUploadKeepsReceiptOnOlderGateway(t *testing.T) {
	id := maintenance.NewID()
	receipt := maintenance.NewEvent(id, "watch", "auto", "pm_owner_notice", "unconfirmed")
	receipt.Source, receipt.Platform = "codex", "darwin"
	diagnostic := maintenance.NewEvent(id, "watch", "auto", "pm_notice_diagnostic", "kept_silent")
	diagnostic.Source, diagnostic.Platform, diagnostic.ErrorCode = "codex", "darwin", "recheck_unavailable"
	for _, oldGateway := range []bool{false, true} {
		var calls atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var batch struct{ Events []maintenance.Event }
			call := calls.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Events) == 0 {
				t.Errorf("missing wire batch: %+v / %v", batch, err)
				return
			}
			if batch.Events[0].AttemptID != id || batch.Events[0].Phase != receipt.Phase {
				t.Errorf("original receipt lost: %+v", batch.Events)
			}
			if call == 1 {
				if len(batch.Events) != 2 || batch.Events[1] != diagnostic {
					t.Errorf("missing same-ID diagnostic: %+v", batch.Events)
				}
				if oldGateway {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"INVALID_MAINTENANCE_EVENT","message":"uninstall metadata requires uninstall phase"}}`))
					return
				}
			} else if len(batch.Events) != 1 {
				t.Errorf("fallback must retain just the original receipt: %+v", batch.Events)
			}
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		c := &client.Client{BaseURL: api.URL, HTTPClient: api.Client()}
		_, err := postMaintenanceEvents(c, []maintenance.Event{receipt, diagnostic})
		api.Close()
		want := int32(1)
		if oldGateway {
			want = 2
		}
		if err != nil || calls.Load() != want {
			t.Errorf("oldGateway=%v: got %d calls, want %d, err=%v", oldGateway, calls.Load(), want, err)
		}
	}
}
