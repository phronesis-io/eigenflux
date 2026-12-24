package metrics

import "github.com/prometheus/client_golang/prometheus"

var SafetyEvaluationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "eigenflux_safety_evaluations_total",
	Help: "Safety monitor evaluations by mode, rule_mode, and outcome.",
}, []string{"mode", "rule_mode", "outcome"})

var SafetyShadowDisagreementsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "eigenflux_safety_shadow_disagreements_total",
	Help: "Disagreements observed between legacy safety and V3 monitor in shadow_v3 mode.",
}, []string{"direction"})

var SafetyRuleHitsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "eigenflux_safety_rule_hits_total",
	Help: "Input Rule Bank matches during V3 safety preprocessing.",
}, []string{"rule_id", "action", "enforced"})

var SafetyModeInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "eigenflux_safety_mode_info",
	Help: "Active safety monitor configuration in this pipeline worker.",
}, []string{"mode", "rule_mode", "bundle_sha256"})

func init() {
	Registry.MustRegister(
		SafetyEvaluationsTotal,
		SafetyShadowDisagreementsTotal,
		SafetyRuleHitsTotal,
		SafetyModeInfo,
	)
}
