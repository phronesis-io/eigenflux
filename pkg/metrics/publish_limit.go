package metrics

import "github.com/prometheus/client_golang/prometheus"

// BroadcastDailyLimitFailOpenTotal counts UGC publishes admitted without a
// daily-cap check because the limiter store failed. Reason labels are fixed.
var BroadcastDailyLimitFailOpenTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "broadcast_daily_publish_limit_fail_open_total",
	Help: "UGC broadcast publishes admitted without the daily cap because the limiter failed open.",
}, []string{"reason"})

func init() { Registry.MustRegister(BroadcastDailyLimitFailOpenTotal) }
