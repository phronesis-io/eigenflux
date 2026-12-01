package discoverye2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/bloomfilter"
	"eigenflux_server/pkg/mq"
	"eigenflux_server/rpc/sort/discovery"
	"github.com/stretchr/testify/require"
)

func recallCounter(t *testing.T, portEnv, metric string, sources ...string) float64 {
	t.Helper()
	port, err := strconv.Atoi(os.Getenv(portEnv))
	require.NoError(t, err)
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", port+1000))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	source := "keyword"
	if len(sources) > 0 {
		source = sources[0]
	}
	prefix := metric + `{source="` + source + `"} `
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
		"ENABLE_NEW_RECALL": "true", "ENABLE_NEW_RECALL_V2": "true", "REC_REDIS_NAMESPACE": namespace,
	})
	ctx := context.Background()
	second := s.item + 1000
	s.addSocialNeighbor(t, second)
	for channel, id := range map[string]int64{"new_recall": s.item, "new_recall_v2": second} {
		key := namespace + ":" + channel
		require.NoError(t, mq.RDB.Set(ctx, key+":active_version", "v1", time.Minute).Err())
		require.NoError(t, mq.RDB.Set(ctx, key+":v1:index", id, time.Minute).Err())
	}
	// The second-stage group's delivery from seven calendar dates ago has aged out.
	bucket := bloomfilter.GetKeyForDate(time.Now().AddDate(0, 0, -7))
	member := fmt.Sprintf("%d:%d", s.other, second)
	require.NoError(t, mq.RDB.SAdd(ctx, bucket, member).Err())
	t.Cleanup(func() { mq.RDB.SRem(ctx, bucket, member) })
	request := discovery.Request{SourceKinds: []discovery.Kind{discovery.Broadcast}, Limit: 10}
	result := decode[discovery.Response](t, s.call(t, "POST", "/api/v2/discovery/recommendations", s.otherToken, "", request, 200))
	require.Len(t, result.Items, 2)
	for id, channel := range map[int64]string{s.item: "new_recall", second: "new_recall_v2"} {
		require.Eventually(t, func() bool {
			var labels []string
			err := s.db.Raw(`SELECT jsonb_array_elements_text(item_features->'search'->'document'->'channels')
				FROM replay_logs WHERE impression_id=? AND item_id=? AND delivered`, result.ImpressionID, id).Scan(&labels).Error
			return err == nil && len(labels) == 1 && labels[0] == channel
		}, 10*time.Second, 50*time.Millisecond)
	}
}
