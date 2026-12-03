package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"eigenflux_server/rpc/sort/discoverylr"
)

func TestFeedbackBatchRanksAndFallsBackAtomically(t *testing.T) {
	e, src, _, _ := challengerFixture()
	src.docs[0].Channels = []string{"new_recall_v2"}
	var calls atomic.Int32
	var mode atomic.Value
	mode.Store("valid")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var batch feedbackBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		if batch.Owner != 1 || batch.When != testNow || len(batch.Candidates) < 3 {
			t.Errorf("unexpected batch: %+v", batch)
		}
		rows := []map[string]any{}
		for _, c := range batch.Candidates {
			if len(c.Features) != len(discoverylr.RatingFeatureNames) || c.Channels == nil {
				t.Error("expected frozen v1 inputs")
			}
			if c.Item == 1 && !slices.Contains(c.Channels, "new_recall_v2") {
				t.Errorf("paired feedback lost v2 channel: %v", c.Channels)
			}
			// Make item 2 win even though v2 assigns a different ordering.
			grade := -1.0
			if c.Item == 2 {
				grade = 2
			}
			rows = append(rows, map[string]any{"score": grade, "item_cold": false})
		}
		// Independent local-midnight computation.
		zone := time.FixedZone("Shanghai", 8*3600)
		when := time.UnixMilli(batch.When).In(zone)
		cutoff := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, zone).UnixMilli()
		switch mode.Load() {
		case "missing":
			delete(rows[len(rows)-1], "item_cold")
		case "range":
			rows[len(rows)-1]["score"] = 2.01
		case "day":
			cutoff -= 86400000
		case "short":
			rows = rows[:1]
		case "unavailable":
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"feature_contract_version": feedbackContract, "model_version": "test-dcn", "snapshot_cutoff_ms": cutoff, "rows": rows})
	}))
	defer server.Close()
	e.Feedback = &FeedbackClient{server.URL, server.Client()}
	runProfile(t, e)
	if calls.Load() != 0 {
		t.Fatal("disabled scorer received work")
	}
	e.FeedbackBPS = 10000
	x := runProfile(t, e)
	if calls.Load() != 1 || x.Candidates[0].Document.Ref.ID != 2 {
		t.Fatalf("unexpected order %v, calls %d", ids(x), calls.Load())
	}
	for _, c := range x.Candidates {
		if c.LR != nil || c.Feedback == nil || c.Feedback.Baseline.Contract != discoverylr.RatingV2Contract || c.Feedback.ItemCold || PublicItem(c).Match["score_kind"] != "expected_feedbackscore" || c.RankingScore() != (c.Feedback.Score+1)/3 {
			t.Fatalf("incorrect model evidence: %+v", c)
		}
	}
	original := ids(x)

	pairedCalls := 0
	e.RatingAgeShadowBPS = 10000
	e.PairedRatingPolicies = func(_ context.Context, in []Candidate, _ Mode, _ int) (PairedRatingResult, error) {
		pairedCalls++
		baseline := append([]Candidate(nil), in...)
		for i := range baseline {
			c := &baseline[i]
			c.LR, c.Feedback = c.Feedback.Baseline, nil
			c.FinalScore = c.RankingScore()
		}
		return PairedRatingResult{Serving: in, Baseline: baseline, Survivors: in[:1]}, nil
	}
	paired := runProfile(t, e)
	if got := ids(paired); !slices.Equal(got, original) || calls.Load() != 2 || paired.RatingAgeShadow == nil || paired.RatingAgeShadow.ContextRows != 1 || paired.RatingAgeShadow.AgentID != 1 {
		t.Fatalf("shadow changed serving or called the scorer twice: %v", got)
	}
	beforeReplay := pairedCalls
	replayed, err := e.ReplayContexts(context.Background(), 1, x.Contexts, []Kind{Broadcast}, 20, testNow)
	if err != nil || !slices.Equal(ids(replayed), original) || pairedCalls != beforeReplay || replayed.RatingAgeShadow != nil {
		t.Fatalf("replay ran a shadow policy or changed the page: pairs %d -> %d, ids %v, err %v", beforeReplay, pairedCalls, ids(replayed), err)
	}
	// Legacy prefetch has its own internal limit. Only Feed knows the refresh
	// size. Both paths hand off the event to the component recording delivery.
	prefetched, err := e.Execute(WithRatingAgePageLimit(context.Background(), 1), 1, Request{SourceKinds: []Kind{Broadcast}, Prefetch: true}, Recommendation, testNow)
	if err != nil || prefetched.RatingAgeShadow == nil || prefetched.RatingAgeShadow.Limit != 1 || len(prefetched.RatingAgeShadow.Page.DCNv2) != 1 || prefetched.RatingAgeShadow.AgentID != 1 {
		t.Fatalf("invalid prefetch handoff: %v %v", err, prefetched.RatingAgeShadow)
	}
	for _, bad := range []string{"short", "missing", "range", "day", "unavailable"} {
		mode.Store(bad)
		fallback := runProfile(t, e)
		if fallback.RatingAgeShadow != nil {
			t.Fatal("shadow included unpaired fallback")
		}
		for _, c := range fallback.Candidates {
			if c.Feedback != nil || c.LR == nil || c.LR.Contract != discoverylr.RatingV2Contract {
				t.Fatalf("%s: mixed ranking", bad)
			}
		}
	}
}

func TestFeedbackOutcomeKeepsAssignmentAcrossFallback(t *testing.T) {
	e := Engine{RatingNextBPS: 10000}
	v1 := []Candidate{{LR: &discoverylr.Result{Contract: discoverylr.RatingContract}}}
	for _, arm := range []string{"control", "treatment"} {
		if got := e.feedbackOutcome(arm, 1, v1, nil); got != "fallback" {
			t.Fatal(arm, got)
		}
		if got := e.feedbackOutcome(arm, 1, []Candidate{{LR: &discoverylr.Result{Contract: discoverylr.SnapshotContract}}}, nil); got != "gbdt_bypass" {
			t.Fatal(arm, got)
		}
		if got := e.feedbackOutcome(arm, 1, nil, nil); got != "empty" {
			t.Fatal(arm, got)
		}
	}
	e.RatingNextBPS = 0
	if e.feedbackOutcome("control", 1, v1, nil) != "served" || e.feedbackOutcome("treatment", 1, []Candidate{{Feedback: &FeedbackEvidence{}}}, nil) != "served" {
		t.Fatal("incorrect served classification")
	}
}
