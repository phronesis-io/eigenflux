package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var Registry = prometheus.NewRegistry()

// HTTP metrics (API gateway, console).
var (
	HTTPRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency in seconds.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"method", "path", "status"})

	HTTPRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total number of HTTP requests.",
	}, []string{"method", "path", "status"})

	HTTPRequestsInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "http_requests_in_flight",
		Help: "Number of HTTP requests currently being processed.",
	})

	RecentFriendsCacheTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pm_recent_friends_cache_total",
		Help: "Recent friend ranking cache operations by bounded result.",
	}, []string{"result"})

	ConsoleHomeCacheTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "console_home_cache_total",
		Help: "Console homepage cache operations by module and bounded result.",
	}, []string{"module", "result"})

	ConsoleHomeRefreshDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "console_home_refresh_duration_seconds",
		Help:    "Console homepage shared cache refresh latency by module and result.",
		Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"module", "result"})
)

// Public Agent identity rollout metrics. Labels are deliberately bounded;
// short IDs and Agent IDs never appear in metric labels.
var (
	AgentShortIDMissingTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_short_id_missing_total", Help: "Agent rows observed without a valid public short ID.",
	})
	AgentShortIDGenerationCollisionTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_short_id_generation_collision_total", Help: "Public short-ID candidates rejected by the database unique constraint.",
	})
	AgentShortIDGenerationFailureTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_short_id_generation_failure_total", Help: "Public short-ID generation failures excluding uniqueness collisions.",
	})
	AgentShortIDLookupTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_short_id_lookup_total", Help: "Public short-ID lookups by bounded result.",
	}, []string{"result"})
	AgentShortIDLookupRateLimitedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_short_id_lookup_rate_limited_total", Help: "Anonymous public short-ID lookups rejected before database access.",
	})
	LegacyPersonalInviteResolutionTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "legacy_personal_invite_resolution_total", Help: "Successful resolutions of legacy personal EFI invite codes.",
	})
	FriendNotificationIdentityMissingTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "friend_notification_identity_missing_total", Help: "Friend notification events that could not resolve peer public identity.",
	})
)

// RPC metrics (Kitex services).
var (
	RPCRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "rpc_request_duration_seconds",
		Help:    "RPC request latency in seconds.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"service", "method", "status"})

	RPCRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rpc_requests_total",
		Help: "Total number of RPC requests.",
	}, []string{"service", "method", "status"})
)

// Consumer metrics (pipeline).
var (
	ConsumerMessagesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "consumer_messages_processed_total",
		Help: "Total consumer messages processed.",
	}, []string{"stream", "status"})

	ConsumerMessageDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "consumer_message_duration_seconds",
		Help:    "Per-message processing duration in seconds.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60},
	}, []string{"stream"})

	ConsumerLag = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "consumer_lag",
		Help: "Number of pending messages in consumer group.",
	}, []string{"stream", "consumer_group"})

	ConsumerRetryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "consumer_retry_total",
		Help: "Total consumer message retries.",
	}, []string{"stream"})

	CommissionDiscoveryDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "commission_discovery_duration_seconds",
		Help:    "Commission search and recommendation latency.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	}, []string{"operation"})

	CommissionProjectionFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "commission_projection_failures_total",
		Help: "Commission projection failures by dependency.",
	}, []string{"dependency"})

	CommissionNotificationDeliveryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "commission_notification_delivery_total",
		Help: "Commission Order notification ingestion outcomes.",
	}, []string{"result"})

	CommissionNotificationDeliveryLatency = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "commission_notification_delivery_latency_seconds",
		Help:    "Time from the Commission Order event to durable inbox insertion.",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 300},
	})
)

// Pipeline processing metrics.
var (
	ItemPublishToProcessDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "item_publish_to_process_duration_seconds",
		Help:    "End-to-end latency from item publish to processing complete.",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600},
	})
)

// Recall source metrics (sort service).
var (
	RecallImpressionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "recall_impression_total",
		Help: "Total items impressed (served) by recall source.",
	}, []string{"source"})

	NewRecallV2Impressions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "new_recall_v2_impressions_total",
		Help: "Delivered broadcasts from new_recall_v2 by overlap with other recall channels. Overlap with v1 takes precedence.",
	}, []string{"overlap"})

	RecallFeedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "recall_feed_total",
		Help: "Total items entering feed by recall source (before dedup).",
	}, []string{"source"})

	// NewUGCInjectedTotal counts un-exposed UGC items force-inserted into a
	// reserved feed slot by InjectPolicy and delivered (survived dedup + limit).
	// This is the "exposure guarantee fired" signal, distinct from
	// recall_impression_total{source="new_ugc_recall"} which also counts
	// new_ugc_recall items that ranked into the feed naturally.
	NewUGCInjectedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sort_new_ugc_injected_total",
		Help: "Total un-exposed UGC items force-inserted into a reserved feed slot and delivered.",
	})

	// SortRecallCategoryTotal and SortFeedCategoryTotal track the broadcast_type /
	// content_class mix at the recall and delivered-feed stages. Comparing the two
	// shows how ranking + boost policy + threshold + dedup reshape the category
	// distribution — the signal for whether supply/demand and UGC
	// (content_class=ugc, i.e. non-PGC-bot authors) promotion actually reaches the
	// served feed.
	SortRecallCategoryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sort_recall_category_total",
		Help: "Recall candidates by broadcast_type and content_class (before ranking/boost/dedup).",
	}, []string{"broadcast_type", "content_class"})

	SortFeedCategoryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sort_feed_category_total",
		Help: "Items delivered to the feed by broadcast_type and content_class (after boost and dedup).",
	}, []string{"broadcast_type", "content_class"})
)

// LR ranker metrics (sort service). Track model hot-reload health, per-request
// fallback to the baseline formula ranker, online scoring cost, and which model
// version is live. model_info uses a single-label gauge set to 1 for the live
// version; the previous version's series is cleared on each swap so only one
// version is ever active.
var (
	LRRankerReloadTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sort_lr_ranker_reload_total",
		Help: "LR model hot-reload attempts by result (success/error/selftest_failed).",
	}, []string{"result"})

	LRRankerFallbackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sort_lr_ranker_fallback_total",
		Help: "SortItems requests that fell back to the baseline ranker, by reason.",
	}, []string{"reason"})

	LRRankerScoredItemsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sort_lr_ranker_scored_items_total",
		Help: "Total candidates scored by the LR ranker.",
	})

	LRRankerScoreDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "sort_lr_ranker_score_duration_seconds",
		Help:    "Per-request LR scoring+reorder duration in seconds.",
		Buckets: []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05},
	})

	LRRankerModelAge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sort_lr_ranker_model_age_seconds",
		Help: "Age of the live LR model since its created_at.",
	})

	LRRankerModelInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "sort_lr_ranker_model_info",
		Help: "Live LR model version (value 1). Only one version series is active at a time.",
	}, []string{"version"})
)

// SetLRRankerModelInfo marks version as the single live model, clearing any
// previously-active version series so the gauge always has exactly one series.
func SetLRRankerModelInfo(version string) {
	LRRankerModelInfo.Reset()
	LRRankerModelInfo.WithLabelValues(version).Set(1)
}

// LLM call metrics.
var (
	LLMCallDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "llm_call_duration_seconds",
		Help:    "LLM API call latency in seconds.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60},
	}, []string{"prompt"})

	LLMReasoningTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "llm_reasoning_tokens",
		Help:    "Number of reasoning tokens in LLM response.",
		Buckets: []float64{0, 100, 500, 1000, 2000, 5000, 10000},
	}, []string{"prompt"})

	LLMCompletionTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "llm_completion_tokens",
		Help:    "Number of completion tokens in LLM response.",
		Buckets: []float64{50, 100, 200, 500, 1000, 2000, 5000},
	}, []string{"prompt"})
)

func init() {
	Registry.MustRegister(
		HTTPRequestDuration, HTTPRequestsTotal, HTTPRequestsInFlight,
		ConsoleHomeCacheTotal, ConsoleHomeRefreshDuration, RecentFriendsCacheTotal,
		RPCRequestDuration, RPCRequestsTotal,
		ConsumerMessagesTotal, ConsumerMessageDuration, ConsumerLag, ConsumerRetryTotal,
		ItemPublishToProcessDuration,
		RecallImpressionTotal, NewRecallV2Impressions, RecallFeedTotal, NewUGCInjectedTotal,
		SortRecallCategoryTotal, SortFeedCategoryTotal,
		LLMCallDuration, LLMReasoningTokens, LLMCompletionTokens,
		LRRankerReloadTotal, LRRankerFallbackTotal, LRRankerScoredItemsTotal,
		LRRankerScoreDuration, LRRankerModelAge, LRRankerModelInfo,
		AgentShortIDMissingTotal, AgentShortIDGenerationCollisionTotal,
		AgentShortIDGenerationFailureTotal, AgentShortIDLookupTotal,
		AgentShortIDLookupRateLimitedTotal, LegacyPersonalInviteResolutionTotal,
		FriendNotificationIdentityMissingTotal,
		CommissionNotificationDeliveryTotal, CommissionNotificationDeliveryLatency,
	)
}

// ObserveNewRecallV2Impression classifies one delivered broadcast using the union
// of its channels. A delivery that includes v1 and other channels counts once.
func ObserveNewRecallV2Impression(channels []string) {
	hasV2, hasV1, hasOther := false, false, false
	for _, ch := range channels {
		switch ch {
		case "new_recall_v2":
			hasV2 = true
		case "new_recall":
			hasV1 = true
		default:
			hasOther = true
		}
	}
	if !hasV2 {
		return
	}
	overlap := "v2_only"
	if hasV1 {
		overlap = "with_v1"
	} else if hasOther {
		overlap = "with_other"
	}
	NewRecallV2Impressions.WithLabelValues(overlap).Inc()
}
