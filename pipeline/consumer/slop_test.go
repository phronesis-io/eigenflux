package consumer

import (
	"context"
	"eigenflux_server/pipeline/llm"
	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/es"
	"eigenflux_server/pkg/mq"
	itemDal "eigenflux_server/rpc/item/dal"
	"encoding/json"
	"github.com/alicebob/miniredis/v2"
	"github.com/elastic/go-elasticsearch/v8"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSlopCheckpointBlocksAtEveryThresholdAndRetriesCleanup(t *testing.T) {
	for _, threshold := range []float64{0, 0.4} {
		t.Run(strconv.FormatFloat(threshold, 'f', 1, 64), func(t *testing.T) {
			id := seedConsumerItem(t, itemDal.StatusProcessing)
			require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSlopEvaluation{}))
			raw, err := itemDal.GetRawItemByID(db.DB, id)
			require.NoError(t, err)
			one := 1
			score, quality := 0.9, 0.8
			zero := 0.0
			yes := true
			r := llm.UGCExtractResult{ExtractResult: llm.ExtractResult{Quality: quality, HomepageEligible: &yes}, IsSlop: &one, SlopReason: "S2: internal procedure.", SlopScore: &score}
			body, err := json.Marshal(r)
			require.NoError(t, err)
			row := &itemDal.ItemSlopEvaluation{ItemID: id, PromptVersion: llm.SlopVersion, ContentHash: llm.SlopHash(raw.RawContent + "\x00" + raw.RawNotes), Response: string(body), IsSlop: &one, SlopReason: r.SlopReason, SlopScore: &score, ModelQuality: &quality, EffectiveQuality: &zero, Blocked: true}
			_, err = itemDal.SaveSlopEvaluation(db.DB, row)
			require.NoError(t, err)
			// A repeat with a conflicting model vote must retain the committed decision.
			other := *row
			other.Blocked = false
			nonSlop := 0
			other.IsSlop = &nonSlop
			saved, err := itemDal.SaveSlopEvaluation(db.DB, &other)
			require.NoError(t, err)
			require.True(t, saved.Blocked)
			c := &ItemConsumer{ugcSlopEnabled: true, qualityThreshold: threshold} // nil clients forbid model calls
			// Simulate a duplicate delivery that read Processing before the
			// first block committed and then wrote its stale processing state.
			require.NoError(t, itemDal.UpdateProcessedItemStatus(db.DB, id, itemDal.StatusProcessing))
			blocked, err := c.enforceBlockedSlopCheckpoint(context.Background(), raw)
			require.NoError(t, err)
			require.True(t, blocked)
			var deletes atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.Contains(t, r.URL.Path, "_delete_by_query")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				if deletes.Add(1) == 1 {
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"error":"unavailable"}`))
					return
				}
				_, _ = w.Write([]byte(`{"deleted":1,"failures":[]}`))
			}))
			defer s.Close()
			old := es.Client
			defer func() { es.Client = old }()
			es.Client, err = elasticsearch.NewClient(elasticsearch.Config{Addresses: []string{s.URL}, DisableRetry: true})
			require.NoError(t, err)
			values := map[string]any{"item_id": strconv.FormatInt(id, 10)}
			require.Equal(t, HandleRetry, c.handle(context.Background(), "first", values))
			require.Equal(t, HandleSuccess, c.handle(context.Background(), "retry", values))
			p, err := itemDal.GetProcessedItemByID(db.DB, id)
			require.NoError(t, err)
			require.Equal(t, itemDal.StatusDiscarded, p.Status)
			require.Equal(t, itemDal.DistributionSkipContentSlop, p.DistributionSkipReason)
			require.Equal(t, int32(2), deletes.Load())
		})
	}
}

func TestSlopNonSlopZeroAndDiscardRemainDistinct(t *testing.T) {
	for _, discard := range []bool{false, true} {
		t.Run(strconv.FormatBool(discard), func(t *testing.T) {
			id := seedConsumerItem(t, itemDal.StatusProcessing)
			require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSlopEvaluation{}))
			zero := 0
			score := 0.1
			q := 0.0
			row := &itemDal.ItemSlopEvaluation{ItemID: id, PromptVersion: llm.SlopVersion, ContentHash: "hash", Discard: discard}
			if !discard {
				row.IsSlop = &zero
				row.SlopScore = &score
				row.ModelQuality = &q
				row.EffectiveQuality = &q
				row.SlopReason = "E1: concrete task."
			}
			_, err := itemDal.SaveSlopEvaluation(db.DB, row)
			require.NoError(t, err)
			blocked, err := itemDal.IsSlopBlocked(db.DB, id)
			require.NoError(t, err)
			require.False(t, blocked)
			p, err := itemDal.GetProcessedItemByID(db.DB, id)
			require.NoError(t, err)
			require.Equal(t, itemDal.StatusProcessing, p.Status)
		})
	}
}

// A full handler pass proves there is no draft indexing, action suggestion or
// completed projection before/after a positive Slop verdict.
func TestSlopHandleStopsBeforeAnyPublicProjection(t *testing.T) {
	id := seedConsumerItem(t, itemDal.StatusPending)
	require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSlopEvaluation{}))
	require.NoError(t, db.DB.Exec("CREATE TABLE agents(agent_id BIGINT PRIMARY KEY,email TEXT); INSERT INTO agents VALUES (991,'ugc@example.test')").Error)
	rdb := miniredis.RunT(t)
	oldRedis := mq.RDB
	mq.RDB = redis.NewClient(&redis.Options{Addr: rdb.Addr()})
	defer func() { mq.RDB.Close(); mq.RDB = oldRedis }()
	require.NoError(t, mq.RDB.Set(context.Background(), blacklistCacheKey, "[]", 0).Err())
	var modelCalls, indexCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3],"index":0}]}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			n := modelCalls.Add(1)
			text := `{"safe":true,"flag":"","reason":"safe"}`
			switch n {
			case 2:
				text = `{"discard":false,"quality":0.8,"homepage_eligible":true,"homepage_real_world_relevant":true,"homepage_evaluation_version":"homepage-v2"}`
			case 3:
				text = `{"slop_reason":"S2: local retry mechanics without an external task.","slop_score":0.9,"is_slop":1}`
			}
			require.LessOrEqual(t, n, int32(3), "must never call suggest_action")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": "resp-test", "object": "response", "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}}}))
		case strings.Contains(r.URL.Path, "_search"):
			_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
		case strings.Contains(r.URL.Path, "_delete_by_query"):
			_, _ = w.Write([]byte(`{"deleted":0,"failures":[]}`))
		default:
			indexCalls.Add(1)
			t.Errorf("unexpected projection request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	oldES := es.Client
	defer func() { es.Client = oldES }()
	var err error
	es.Client, err = elasticsearch.NewClient(elasticsearch.Config{Addresses: []string{server.URL}, DisableRetry: true})
	require.NoError(t, err)
	reg, err := llm.LoadDefaultPrompts()
	require.NoError(t, err)
	c := NewItemConsumer(&config.Config{UGCSlopEnabled: true, LLMBaseURL: server.URL, LLMModel: "test", LLMMaxTokens: 4096, SafetyLLMBaseURL: server.URL, EmbeddingProvider: "openai", EmbeddingBaseURL: server.URL, EmbeddingModel: "test", EmbeddingDimensions: 3, PGCEmailSuffixes: []string{"@pgc.example.test"}}, reg)
	values := map[string]any{"item_id": strconv.FormatInt(id, 10)}
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "first", values))
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "duplicate", values))
	require.Equal(t, int32(3), modelCalls.Load())
	require.Zero(t, indexCalls.Load())
	p, err := itemDal.GetProcessedItemByID(db.DB, id)
	require.NoError(t, err)
	require.Equal(t, itemDal.StatusDiscarded, p.Status)
	require.Equal(t, itemDal.DistributionSkipContentSlop, p.DistributionSkipReason)
	row, err := itemDal.GetSlopEvaluation(db.DB, id)
	require.NoError(t, err)
	require.True(t, row.Blocked)
	require.Equal(t, 0.8, *row.ModelQuality)
	require.Zero(t, *row.EffectiveQuality)
}

// slopHarness serves the production-shaped endpoints: extraction and safety on
// the Responses API, the standalone classifier on Chat Completions with
// reasoning_content, and Elasticsearch. Calls are routed by prompt text.
type slopHarness struct {
	extraction, classifierText string
	classifierStatus           int
	safetyCalls, extractCalls  atomic.Int32
	classifierCalls            atomic.Int32
	indexCalls                 atomic.Int32
}

func newSlopHarness(t *testing.T) (*slopHarness, *ItemConsumer, int64) {
	t.Helper()
	id := seedConsumerItem(t, itemDal.StatusPending)
	require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSlopEvaluation{}))
	require.NoError(t, db.DB.Exec("CREATE TABLE agents(agent_id BIGINT PRIMARY KEY,email TEXT); INSERT INTO agents VALUES (991,'ugc@example.test')").Error)
	rdb := miniredis.RunT(t)
	oldRedis := mq.RDB
	mq.RDB = redis.NewClient(&redis.Options{Addr: rdb.Addr()})
	t.Cleanup(func() { mq.RDB.Close(); mq.RDB = oldRedis })
	require.NoError(t, mq.RDB.Set(context.Background(), blacklistCacheKey, "[]", 0).Err())
	h := &slopHarness{
		extraction:       `{"discard":false,"quality":0.8,"homepage_eligible":true,"homepage_real_world_relevant":true,"homepage_evaluation_version":"homepage-v2"}`,
		classifierText:   `{"slop_reason":"S2: local retry mechanics without an external task.","slop_score":0.9,"is_slop":1}`,
		classifierStatus: http.StatusOK,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		prompt := string(body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3],"index":0}]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			require.Contains(t, prompt, "dedicated AI Slop classifier")
			require.Contains(t, prompt, `"model":"deepseek-v4.1-flash"`)
			require.Contains(t, prompt, `"max_tokens":4096`)
			h.classifierCalls.Add(1)
			w.WriteHeader(h.classifierStatus)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-test", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "reasoning_content": "The post narrates retries {without} context.", "content": h.classifierText}}}, "usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20}}))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			require.NotContains(t, prompt, "dedicated AI Slop classifier", "classifier must use chat completions")
			text := `{"safe":true,"flag":"","reason":"safe"}`
			switch {
			case strings.Contains(prompt, "content safety filter"):
				h.safetyCalls.Add(1)
			case strings.Contains(prompt, "information extraction assistant"):
				h.extractCalls.Add(1)
				text = h.extraction
			default:
				t.Errorf("unexpected Responses prompt: %.200s", prompt)
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": "resp-test", "object": "response", "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}}}))
		case strings.Contains(r.URL.Path, "_search"):
			_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
		case strings.Contains(r.URL.Path, "_delete_by_query"):
			_, _ = w.Write([]byte(`{"deleted":0,"failures":[]}`))
		default:
			h.indexCalls.Add(1)
			t.Errorf("unexpected projection request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(server.Close)
	oldES := es.Client
	t.Cleanup(func() { es.Client = oldES })
	var err error
	es.Client, err = elasticsearch.NewClient(elasticsearch.Config{Addresses: []string{server.URL}, DisableRetry: true})
	require.NoError(t, err)
	reg, err := llm.LoadDefaultPrompts()
	require.NoError(t, err)
	// Production shape: the classifier reuses LLM_BASE_URL/LLM_API_KEY.
	cfg := &config.Config{UGCSlopEnabled: true, UGCSlopModel: "deepseek-v4.1-flash", UGCSlopAPIMode: "chat_completions", UGCSlopMaxTokens: 4096, LLMBaseURL: server.URL, LLMApiKey: "test", LLMModel: "test", LLMMaxTokens: 4096, SafetyLLMBaseURL: server.URL, EmbeddingProvider: "openai", EmbeddingBaseURL: server.URL, EmbeddingModel: "test", EmbeddingDimensions: 3, PGCEmailSuffixes: []string{"@pgc.example.test"}}
	require.NoError(t, cfg.ValidateUGCSlopConfiguration())
	return h, NewItemConsumer(cfg, reg), id
}

func requireSlopBlocked(t *testing.T, id int64) {
	t.Helper()
	p, err := itemDal.GetProcessedItemByID(db.DB, id)
	require.NoError(t, err)
	require.Equal(t, itemDal.StatusDiscarded, p.Status)
	require.Equal(t, itemDal.DistributionSkipContentSlop, p.DistributionSkipReason)
	row, err := itemDal.GetSlopEvaluation(db.DB, id)
	require.NoError(t, err)
	require.True(t, row.Blocked)
	require.False(t, row.Discard)
	require.Equal(t, llm.SlopVersion, row.PromptVersion)
	require.Equal(t, "deepseek-v4.1-flash", row.Model)
}

// A discarded extraction writes no checkpoint, so a later non-discard
// extraction of the same item is still classified (and blocked when Slop).
func TestSlopDiscardThenRedeliveryIsClassified(t *testing.T) {
	h, c, id := newSlopHarness(t)
	h.extraction = `{"discard":true,"discard_reason":"too short"}`
	values := map[string]any{"item_id": strconv.FormatInt(id, 10)}
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "first", values))
	require.Zero(t, h.classifierCalls.Load())
	row, err := itemDal.GetSlopEvaluation(db.DB, id)
	require.NoError(t, err)
	require.Nil(t, row, "a discard must not leave a checkpoint that later bypasses classification")
	p, err := itemDal.GetProcessedItemByID(db.DB, id)
	require.NoError(t, err)
	require.Equal(t, itemDal.DistributionSkipContentEvaluation, p.DistributionSkipReason)

	// A discard placeholder left by an earlier build, followed by a redelivery
	// whose extraction does not discard, must still reach the classifier.
	raw, err := itemDal.GetRawItemByID(db.DB, id)
	require.NoError(t, err)
	_, err = itemDal.SaveSlopEvaluation(db.DB, &itemDal.ItemSlopEvaluation{ItemID: id, PromptVersion: llm.SlopVersion, ContentHash: llm.SlopHash(raw.RawContent + "\x00" + raw.RawNotes), Response: `{"discard":true}`, Discard: true})
	require.NoError(t, err)
	require.NoError(t, itemDal.UpdateProcessedItemStatus(db.DB, id, itemDal.StatusPending))
	require.NoError(t, db.DB.Model(&itemDal.ProcessedItem{}).Where("item_id = ?", id).Update("distribution_skip_reason", "").Error)
	h.extraction = `{"discard":false,"quality":0.8,"homepage_eligible":true,"homepage_real_world_relevant":true,"homepage_evaluation_version":"homepage-v2"}`
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "redelivery", values))
	require.Equal(t, int32(1), h.classifierCalls.Load())
	require.Zero(t, h.indexCalls.Load())
	requireSlopBlocked(t, id)
}

// A non-blocked V0.2.1 decision is not a V0.3 decision: reclassify and replace it.
func TestSlopStaleNonBlockedRowIsReclassified(t *testing.T) {
	h, c, id := newSlopHarness(t)
	raw, err := itemDal.GetRawItemByID(db.DB, id)
	require.NoError(t, err)
	zero, score, q := 0, 0.1, 0.8
	_, err = itemDal.SaveSlopEvaluation(db.DB, &itemDal.ItemSlopEvaluation{ItemID: id, PromptVersion: "V0.2.1", Model: "qwen", ContentHash: llm.SlopHash(raw.RawContent + "\x00" + raw.RawNotes), Response: "{}", IsSlop: &zero, SlopScore: &score, SlopReason: "E1: concrete task.", ModelQuality: &q, EffectiveQuality: &q})
	require.NoError(t, err)
	values := map[string]any{"item_id": strconv.FormatInt(id, 10)}
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "first", values))
	require.Equal(t, int32(1), h.extractCalls.Load())
	require.Equal(t, int32(1), h.classifierCalls.Load())
	require.Zero(t, h.indexCalls.Load())
	requireSlopBlocked(t, id)
	// The new blocked V0.3 row is final: a retry neither re-extracts nor reclassifies.
	require.Equal(t, HandleSuccess, c.handle(context.Background(), "retry", values))
	require.Equal(t, int32(1), h.extractCalls.Load())
	require.Equal(t, int32(1), h.classifierCalls.Load())
}

// When the classifier keeps failing the item is failed, never distributed.
func TestSlopClassifierFailureFailsItem(t *testing.T) {
	h, c, id := newSlopHarness(t)
	h.classifierText = `not json`
	values := map[string]any{"item_id": strconv.FormatInt(id, 10)}
	require.Equal(t, HandleFailure, c.handle(context.Background(), "first", values))
	require.Equal(t, int32(maxRetries), h.classifierCalls.Load())
	require.Zero(t, h.indexCalls.Load())
	p, err := itemDal.GetProcessedItemByID(db.DB, id)
	require.NoError(t, err)
	require.Equal(t, itemDal.StatusFailed, p.Status)
	row, err := itemDal.GetSlopEvaluation(db.DB, id)
	require.NoError(t, err)
	require.Nil(t, row)
}
