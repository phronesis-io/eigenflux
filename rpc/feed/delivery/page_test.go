package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"eigenflux_server/pkg/replaylog"
	"eigenflux_server/rpc/sort/discovery"
)

func TestLegacyPagesRecordOnlyDeliveredRows(t *testing.T) {
	s, e, r := setup(t)
	ctx := context.Background()
	base := e.x.Candidates[0]
	base.FinalScore = .9
	e.x.Candidates = nil
	for i := int64(0); i < 3; i++ {
		c := base
		c.Document.Ref.ID += i
		c.Document.GroupID += i
		e.x.Candidates = append(e.x.Candidates, c)
	}
	var impression string
	for pos, action := range []string{"refresh", "load_more", "load_more"} {
		out, more, err := s.ServePage(ctx, 1, action, 1, nil)
		if err != nil || len(out.Items) != 1 || more != (pos < 2) {
			t.Fatalf("page %d: %+v %v %v", pos, out, more, err)
		}
		if pos == 0 {
			impression = out.ImpressionID
		}
		if out.ImpressionID != impression {
			t.Fatal("impression changed across pages")
		}
		await(t, func() bool { return r.XLen(ctx, replaylog.StreamName).Val() == int64(pos+1) })
		rows, err := r.XRange(ctx, replaylog.StreamName, "-", "+").Result()
		if err != nil || len(rows) != pos+1 {
			t.Fatalf("prefetched sample recorded: %d %v", len(rows), err)
		}
		var delivered []replaylog.ServedItem
		if err = json.Unmarshal([]byte(rows[pos].Values["items"].(string)), &delivered); err != nil {
			t.Fatal(err)
		}
		if len(delivered) != 1 || delivered[0].Position != pos || delivered[0].Score != .9 {
			t.Fatalf("position/score: %+v", delivered)
		}
		if rows[pos].Values["impression_id"] != impression {
			t.Fatal("sample impression mismatch")
		}
	}
	out, more, err := s.ServePage(ctx, 1, "load_more", 1, nil)
	if err != nil || more || len(out.Items) != 0 || e.calls != 1 {
		t.Fatal(out, more, err, e.calls)
	}
}
func TestLegacyPagePreparationFailureDoesNotAdvance(t *testing.T) {
	s, e, r := setup(t)
	ctx := context.Background()
	e.x.Candidates = e.x.Candidates[:1]
	_, _, err := s.ServePage(ctx, 1, "refresh", 1, func(context.Context, *discovery.Execution) error { return fmt.Errorf("hydration failed") })
	if err == nil || r.XLen(ctx, replaylog.StreamName).Val() != 0 || r.Exists(ctx, "discovery:feed:1:page").Val() != 0 {
		t.Fatal("failed page was committed")
	}
}
func TestLegacyPageUsesFrozenContextAndSkipsMissingDetails(t *testing.T) {
	s, e, r := setup(t)
	ctx := context.Background()
	base := e.x.Candidates[0]
	e.x.Candidates = nil
	for i := int64(0); i < 3; i++ {
		c := base
		c.Document.Ref.ID += i
		e.x.Candidates = append(e.x.Candidates, c)
	}
	first, more, err := s.ServePage(ctx, 1, "refresh", 1, nil)
	if err != nil || !more {
		t.Fatal(first, more, err)
	}
	// Changed source state cannot cause a Sort call for the frozen page.
	e.err = discovery.Failure(409, "context_changed")
	prepared := 0
	next, more, err := s.ServePage(ctx, 1, "load_more", 1, func(_ context.Context, x *discovery.Execution) error {
		prepared++
		if x.Candidates[0].Document.Ref.ID == 78 {
			x.Candidates = nil
		}
		return nil
	})
	if err != nil || more || len(next.Items) != 1 || next.Items[0].Ref.ID != 79 || e.calls != 1 || prepared != 2 {
		t.Fatal(next, more, err, e.calls, prepared)
	}
	await(t, func() bool { return r.XLen(ctx, replaylog.StreamName).Val() == 2 })
	entries := r.XRange(ctx, replaylog.StreamName, "-", "+").Val()
	for _, entry := range entries {
		var rows []replaylog.ServedItem
		if err := json.Unmarshal([]byte(entry.Values["items"].(string)), &rows); err != nil {
			t.Fatal(err)
		}
		if rows[0].SourceID == 78 {
			t.Fatal("missing candidate was recorded")
		}
		if rows[0].SourceID == 79 && rows[0].Position != 1 {
			t.Fatal("skipped candidate left a position gap")
		}
	}
}

func TestLegacyPageRecordingFailureDoesNotStopPagination(t *testing.T) {
	s, e, r := setup(t)
	ctx := context.Background()
	r.Set(ctx, replaylog.StreamName, "wrong", 0)
	before := recordingFailures("sample")
	first, more, err := s.ServePage(ctx, 1, "refresh", 1, nil)
	if err != nil || !more {
		t.Fatal(first, more, err)
	}
	next, _, err := s.ServePage(ctx, 1, "load_more", 1, nil)
	if err != nil || next.ImpressionID != first.ImpressionID || next.Items[0].Ref.Type == first.Items[0].Ref.Type || e.calls != 1 {
		t.Fatal(next, err)
	}
	await(t, func() bool {
		return recordingFailures("sample") >= before+2 && r.SIsMember(ctx, "impr:agent:1:items", "77").Val() && r.SIsMember(ctx, "impr:discovery:agent:1:items", "commission:77").Val()
	})
}

func TestLegacyPageHonorsLimitWithoutPadding(t *testing.T) {
	s, e, r := setup(t)
	ctx := context.Background()
	first, more, err := s.ServePage(ctx, 1, "refresh", 2, nil)
	if err != nil || len(first.Items) != 2 || !more {
		t.Fatal(first, more, err)
	}
	next, more, err := s.ServePage(ctx, 1, "load_more", 10, nil)
	if err != nil || len(next.Items) != 1 || more || next.ImpressionID != first.ImpressionID || e.calls != 1 {
		t.Fatal(next, more, err)
	}
	await(t, func() bool { return r.XLen(ctx, replaylog.StreamName).Val() == 2 })
	entries := r.XRange(ctx, replaylog.StreamName, "-", "+").Val()
	seen := map[int]bool{}
	for _, entry := range entries {
		var rows []replaylog.ServedItem
		if err := json.Unmarshal([]byte(entry.Values["items"].(string)), &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if seen[row.Position] {
				t.Fatal("duplicate position")
			}
			seen[row.Position] = true
		}
	}
	if !seen[0] || !seen[1] || !seen[2] || len(seen) != 3 {
		t.Fatal(seen)
	}
}

func TestEmptyDiscoveryDoesNotBlockDelivery(t *testing.T) {
	for _, status := range []string{"insufficient_context", "no_match", "below_threshold", "exhausted"} {
		t.Run(status, func(t *testing.T) {
			s, e, redis := setup(t)
			e.x = discovery.Execution{Mode: discovery.Recommendation, Status: status, Candidates: []discovery.Candidate{}, FallbackReason: "empty_agent_context"}
			ctx := context.Background()
			direct, err := s.Serve(ctx, 1, discovery.Request{}, discovery.Recommendation, "")
			if err != nil || direct.Status != status || direct.Items == nil || len(direct.Items) != 0 || direct.HasMore {
				t.Fatal(direct, err)
			}
			page, more, err := s.ServePage(ctx, 1, "refresh", 20, nil)
			if err != nil || more || page.Status != status || page.FallbackReason != "empty_agent_context" || page.Items == nil || len(page.Items) != 0 {
				t.Fatal(page, more, err)
			}
			if redis.XLen(ctx, replaylog.StreamName).Val() != 0 {
				t.Fatal("empty result recorded an exposure")
			}
		})
	}
}

func TestUserFriendLimitAcrossFrozenPages(t *testing.T) {
	s, e, _ := setup(t)
	e.x.SourceLimits = []discovery.SourceLimit{{Source: "friend", Numerator: 1, Denominator: 2}}
	base := e.x.Candidates[0]
	e.x.Candidates = nil
	for id := int64(1); id <= 8; id++ {
		c := base
		c.Context.ID = id
		c.Document.Ref.ID = id
		if id <= 5 {
			c.Document.Channels = []string{"friend", "lexical"}
		}
		e.x.Candidates = append(e.x.Candidates, c)
	}
	// A missing friend's details must not consume capacity or be counted.
	prepare := func(_ context.Context, x *discovery.Execution) error {
		kept := x.Candidates[:0]
		for _, c := range x.Candidates {
			if c.Document.Ref.ID != 1 {
				kept = append(kept, c)
			}
		}
		x.Candidates = kept
		return nil
	}
	for i, tc := range []struct {
		limit int
		want  []int64
	}{{4, []int64{2, 3, 6, 7}}, {2, []int64{4, 8}}, {1, nil}} {
		action := "load_more"
		if i == 0 {
			action = "refresh"
		}
		out, more, err := s.ServePage(context.Background(), 1, action, tc.limit, prepare)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Items) != len(tc.want) {
			t.Fatalf("page %d: %+v", i, out)
		}
		for j, item := range out.Items {
			if item.Ref.ID != tc.want[j] {
				t.Fatalf("page %d item %d: %d want %d", i, j, item.Ref.ID, tc.want[j])
			}
		}
		if more != (i < 2) {
			t.Fatalf("page %d has_more=%v", i, more)
		}
	}
	if e.calls != 1 {
		t.Fatalf("prefetch called %d times", e.calls)
	}
}

func TestRefreshShadowUsesDeliveredPositionsAndStaysOutOfPageState(t *testing.T) {
	s, e, r := setup(t)
	const now int64 = 10000
	event := &discovery.RatingAgeShadow{AgentID: 1, RequestTime: now}
	e.x.RatingAgeShadow = event
	base := e.x.Candidates[0]
	e.x.Candidates = nil
	for i := int64(0); i < 3; i++ {
		c := base
		c.Document.Ref.ID = 1 + i
		c.Document.FreshAt = now - 100*(1+i)
		e.x.Candidates = append(e.x.Candidates, c)
	}
	ctx := context.Background()
	page, _, err := s.ServePage(ctx, 1, "refresh", 1, func(_ context.Context, batch *discovery.Execution) error {
		if batch.Candidates[0].Document.Ref.ID == 1 {
			batch.Candidates = nil
		}
		return nil
	})
	if err != nil || len(page.Items) != 1 || event.ImpressionID == "" || event.ImpressionID != page.ImpressionID || len(event.DeliveredDCN) != 1 || *event.DeliveredDCN[0] != 200 {
		t.Fatalf("unexpected delivered shadow: %v, %v", event, err)
	}
	raw, err := r.Get(ctx, "discovery:feed:1:page").Result()
	if err != nil || strings.Contains(raw, "rating_age_shadow") {
		t.Fatalf("shadow persisted: %v", err)
	}
}
