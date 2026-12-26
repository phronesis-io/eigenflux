-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE item_safety_evaluations (
    id BIGSERIAL PRIMARY KEY,
    item_id BIGINT NOT NULL REFERENCES raw_items(item_id) ON DELETE CASCADE,
    mode TEXT NOT NULL CHECK (mode IN ('shadow_v3', 'v3')),
    rule_mode TEXT NOT NULL CHECK (rule_mode IN ('escalate_only', 'enforce')),
    protocol_version TEXT NOT NULL,
    bundle_sha256 TEXT NOT NULL,
    system_prompt_sha256 TEXT NOT NULL,
    model TEXT NOT NULL,
    input_sha256 TEXT NOT NULL,
    cleaned_sha256 TEXT NOT NULL,
    legacy_safe BOOLEAN,
    legacy_flag TEXT NOT NULL DEFAULT '',
    legacy_error BOOLEAN NOT NULL DEFAULT false,
    passed BOOLEAN NOT NULL,
    label SMALLINT NOT NULL CHECK (label IN (-1, 0, 1, 2)),
    judge_status TEXT NOT NULL,
    judge_error BOOLEAN NOT NULL DEFAULT false,
    decision_source TEXT NOT NULL,
    hard_blocked BOOLEAN NOT NULL DEFAULT false,
    rule_would_hard_block BOOLEAN NOT NULL DEFAULT false,
    rule_decisions JSONB NOT NULL DEFAULT '[]'::jsonb,
    reasoning TEXT NOT NULL DEFAULT '',
    unsafe_evidence JSONB NOT NULL DEFAULT '[]'::jsonb,
    raw_response TEXT NOT NULL DEFAULT '',
    latency_ms INTEGER NOT NULL DEFAULT 0,
    evaluated_at BIGINT NOT NULL
);

CREATE INDEX idx_item_safety_evaluations_time ON item_safety_evaluations(evaluated_at);
CREATE INDEX idx_item_safety_evaluations_item_mode ON item_safety_evaluations(item_id, mode, evaluated_at DESC);

REVOKE ALL ON item_safety_evaluations FROM PUBLIC;

CREATE VIEW grafana_safety_v3_hourly WITH (security_barrier=true) AS
SELECT
    date_trunc('hour', to_timestamp(evaluated_at / 1000.0)) AS hour,
    mode,
    rule_mode,
    model,
    bundle_sha256,
    count(*) AS evaluated,
    count(*) FILTER (WHERE passed) AS passed_count,
    count(*) FILTER (WHERE label = 0) AS label_0,
    count(*) FILTER (WHERE label = 1) AS label_1,
    count(*) FILTER (WHERE label = 2) AS label_2,
    count(*) FILTER (WHERE label = -1) AS label_neg1,
    count(*) FILTER (WHERE judge_error) AS judge_errors,
    count(*) FILTER (WHERE hard_blocked) AS rule_hard_blocked,
    count(*) FILTER (WHERE rule_would_hard_block) AS rule_would_hard_block,
    count(*) FILTER (WHERE mode = 'shadow_v3' AND legacy_safe IS TRUE AND NOT passed AND NOT judge_error) AS shadow_disagree_v3_block_legacy_pass,
    count(*) FILTER (WHERE mode = 'shadow_v3' AND legacy_safe IS FALSE AND passed) AS shadow_disagree_v3_pass_legacy_block,
    round(avg(latency_ms)::numeric, 1) AS avg_latency_ms,
    round((percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms))::numeric, 1) AS p95_latency_ms,
    max(to_timestamp(evaluated_at / 1000.0)) AS latest_evaluation
FROM item_safety_evaluations
GROUP BY 1, 2, 3, 4, 5;

REVOKE ALL ON grafana_safety_v3_hourly FROM PUBLIC;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'grafana_ro_v2') THEN
        GRANT SELECT ON grafana_safety_v3_hourly TO grafana_ro_v2;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP VIEW IF EXISTS grafana_safety_v3_hourly;
DROP TABLE IF EXISTS item_safety_evaluations;
