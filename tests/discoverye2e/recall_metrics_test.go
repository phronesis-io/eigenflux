package discoverye2e

import (
	"context"
	"eigenflux_server/rpc/feed/delivery"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"eigenflux_server/pkg/bloomfilter"
	"eigenflux_server/pkg/mq"
	"eigenflux_server/rpc/sort/discovery"
	"github.com/stretchr/testify/require"
)

func recallCounter(t *testing.T, portEnv, metric string, sources ...string) float64 {
	t.Helper()
	source := "keyword"
	if len(sources) > 0 {
		source = sources[0]
	}
	return labeledCounter(t, portEnv, metric+`{source="`+source+`"}`)
}

func labeledCounter(t *testing.T, portEnv, series string) float64 {
	t.Helper()
	prefix := series + " "
	port, err := strconv.Atoi(os.Getenv(portEnv))
	require.NoError(t, err)
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", port+1000))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, prefix) {
			count, err := strconv.ParseFloat(strings.TrimPrefix(line, prefix), 64)
			require.NoError(t, err)
			return count
		}
	}
	return 0
}

func TestDiscoveryRecallMetrics(t *testing.T) {
	s := startStack(t)
	input := s.saved(t, "broadcast")
	request := discovery.Request{NeedIDs: []string{fmt.Sprint(input.NeedInputID)}, SourceKinds: []discovery.Kind{discovery.Broadcast}}
	candidates := func() float64 { return recallCounter(t, "SORT_RPC_PORT", "recall_feed_total") }
	impressions := func() float64 { return recallCounter(t, "FEED_RPC_PORT", "recall_impression_total") }
	beforeCandidates, beforeImpressions := candidates(), impressions()
	result := s.recommend(t, request, "recall-metrics")
	require.Len(t, result.Items, 1)
	require.Equal(t, s.item, result.Items[0].Ref.ID)
	require.Equal(t, beforeCandidates+1, candidates())
	require.Equal(t, beforeImpressions+1, impressions())
	require.Equal(t, result, s.recommend(t, request, "recall-metrics"))
	require.Equal(t, beforeCandidates+1, candidates(), "retry must not rerun recall")
	require.Equal(t, beforeImpressions+1, impressions(), "retry must not count another delivery")
	s.search(t, discovery.Request{Query: "landing page design", SourceKinds: []discovery.Kind{discovery.Broadcast}}, "")
	require.Equal(t, beforeCandidates+1, candidates(), "search must not enter feed metrics")
	require.Equal(t, beforeImpressions+1, impressions(), "search must not enter feed metrics")
}

func TestFirstAndSecondStageRecallDeliverIndependently(t *testing.T) {
	namespace := fmt.Sprintf("rec:two-stage-e2e-%d", time.Now().UnixNano())
	s := startStack(t, map[string]string{
		"ENABLE_NEW_RECALL": "true", "ENABLE_NEW_RECALL_V2": "", "BLOOM_LOOKBACK_DAYS": "7", "REC_REDIS_NAMESPACE": namespace,
	})
	ctx := context.Background()
	second := s.item + 1000
	s.addSocialNeighbor(t, second)
	now := time.Now().UnixMilli()
	s.sql(t, "INSERT INTO item_stats(item_id,author_agent_id,consumed_count,created_at,updated_at) VALUES (?,?,2,?,?) ON CONFLICT(item_id) DO UPDATE SET consumed_count=2", second, s.author, now, now)
	s.sql(t, "INSERT INTO followup_labels(id,agent_id,item_id,kind,dedup_key,reported_at,created_at) VALUES(?,?,?,'surface',?,?,?)", second, s.owner, second, fmt.Sprint(second), now, now)
	t.Cleanup(func() {
		s.sql(t, "DELETE FROM new_recall_v2_claims WHERE item_id=?", second)
		s.sql(t, "DELETE FROM followup_labels WHERE item_id=?", second)
		s.sql(t, "DELETE FROM item_stats WHERE item_id=?", second)
	})
	publish := func(channel string, id int64) {
		key := namespace + ":" + channel
		require.NoError(t, mq.RDB.Set(ctx, key+":active_version", "v1", time.Minute).Err())
		require.NoError(t, mq.RDB.Set(ctx, key+":v1:index", id, time.Minute).Err())
	}
	request := discovery.Request{SourceKinds: []discovery.Kind{discovery.Broadcast}, Limit: 10}
	publish("new_recall", s.item)
	failures := func() float64 {
		return labeledCounter(t, "SORT_RPC_PORT", `discovery_channel_failures_total{channel="new_recall_v2",kind="broadcast"}`)
	}
	before := failures()
	first := s.recommend(t, request, "before-first-v2-publication")
	require.NotContains(t, first.Reasons, "broadcast:new_recall_v2_unavailable")
	require.NotEmpty(t, first.Items)
	require.Equal(t, before, failures())
	key := namespace + ":new_recall_v2:active_version"
	require.NoError(t, mq.RDB.LPush(ctx, key, "wrong-type").Err())
	broken := s.recommend(t, request, "unreadable-v2-version")
	require.Contains(t, broken.Reasons, "broadcast:new_recall_v2_unavailable")
	require.Greater(t, failures(), before)
	require.NoError(t, mq.RDB.Del(ctx, key).Err())
	exclusive := func() float64 {
		return labeledCounter(t, "FEED_RPC_PORT", `new_recall_v2_impressions_total{overlap="v2_only"}`)
	}
	priorExclusive := exclusive()
	publish("new_recall_v2", second)
	// The second-stage group's delivery from seven calendar dates ago has aged out.
	bucket := bloomfilter.GetKeyForDate(time.Now().AddDate(0, 0, -7))
	member := fmt.Sprintf("%d:%d", s.other, second)
	require.NoError(t, mq.RDB.SAdd(ctx, bucket, member).Err())
	t.Cleanup(func() { mq.RDB.SRem(ctx, bucket, member) })
	result := decode[discovery.Response](t, s.call(t, "POST", "/api/v2/discovery/recommendations", s.otherToken, "", request, 200))
	require.Len(t, result.Items, 2)
	require.Equal(t, priorExclusive+1, exclusive())
	for id, channel := range map[int64]string{s.item: "new_recall", second: "new_recall_v2"} {
		require.Eventually(t, func() bool {
			var labels []string
			err := s.db.Raw(`SELECT jsonb_array_elements_text(item_features->'search'->'document'->'channels')
				FROM replay_logs WHERE impression_id=? AND item_id=? AND delivered`, result.ImpressionID, id).Scan(&labels).Error
			return err == nil && len(labels) == 1 && labels[0] == channel
		}, 10*time.Second, 50*time.Millisecond)
	}
	// An additional surface unlocks exactly one more slot across concurrent
	// impressions. Re-reading a previously admitted impression is idempotent.
	claim := func(key string) (bool, error) {
		got, err := delivery.ClaimSecondStage(ctx, s.db, key, []int64{second})
		return got[second], err
	}
	same, err := claim(result.ImpressionID)
	require.NoError(t, err)
	require.True(t, same)
	denied, err := claim("before-second-surface")
	require.NoError(t, err)
	require.False(t, denied)
	s.sql(t, "INSERT INTO followup_labels(id,agent_id,item_id,kind,dedup_key,reported_at,created_at) VALUES(?,?,?,'surface',?,?,?)", second+1, s.other, second, fmt.Sprint(second+1), now, now)
	var wg sync.WaitGroup
	type attempt struct {
		granted bool
		err     error
	}
	results := make(chan attempt, 24)
	for i := range cap(results) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := claim(fmt.Sprintf("%s-%d", result.ImpressionID, i))
			results <- attempt{ok, err}
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for r := range results {
		require.NoError(t, r.err)
		if r.granted {
			wins++
		}
	}
	require.Equal(t, 1, wins)

}
