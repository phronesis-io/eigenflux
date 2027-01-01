-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE hq_event_keys, hq_events, hq_events_archive IN ACCESS EXCLUSIVE MODE;

CREATE TABLE dwd_hq_event_di (
    dt DATE NOT NULL,
    event_id VARCHAR(68) NOT NULL REFERENCES hq_event_keys(event_id),
    agent_id BIGINT REFERENCES agents(agent_id) ON DELETE SET NULL,
    event_type VARCHAR(64) NOT NULL,
    actor_id VARCHAR(64) NOT NULL,
    session_id UUID NOT NULL,
    purpose VARCHAR(16) NOT NULL CHECK (purpose IN ('analytics', 'recommendation')),
    app_version VARCHAR(32),
    properties JSONB NOT NULL CHECK (jsonb_typeof(properties) = 'object'),
    event_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (dt, event_id),
    CHECK (dt = (to_timestamp(event_at / 1000.0) AT TIME ZONE 'UTC')::date)
) PARTITION BY RANGE (dt);
CREATE INDEX dwd_hq_event_di_ingestion ON dwd_hq_event_di (created_at, event_id);
CREATE INDEX dwd_hq_event_di_viewer ON dwd_hq_event_di (agent_id, event_at) WHERE agent_id IS NOT NULL;
CREATE TABLE dwd_hq_event_di_default PARTITION OF dwd_hq_event_di DEFAULT;

-- Keep the API DML-only. An outage of the scheduler cannot reject writes.
-- Repair one additional missed day per run, oldest first. An insert racing
-- the attach either lands in the new partition or forces a safe retry.
-- +goose StatementBegin
CREATE FUNCTION hq_prepare_event_partitions() RETURNS integer
LANGUAGE plpgsql SET search_path FROM CURRENT SET lock_timeout = '1s' AS $$
DECLARE
    today date := (now() AT TIME ZONE 'UTC')::date;
    day_key date;
    child text;
    prepared integer := 0;
BEGIN
    FOR day_key IN
        SELECT today + n FROM generate_series(-1, 7) n
        UNION
        (SELECT dt FROM dwd_hq_event_di_default ORDER BY dt LIMIT 1)
        ORDER BY 1
    LOOP
        child := 'dwd_hq_event_di_' || to_char(day_key, 'YYYYMMDD');
        IF EXISTS (SELECT FROM pg_inherits
                   WHERE inhparent = 'dwd_hq_event_di'::regclass
                     AND inhrelid = to_regclass(child)) THEN
            CONTINUE;
        END IF;
        EXECUTE format('CREATE TABLE %I (LIKE dwd_hq_event_di INCLUDING ALL, CHECK (dt = %L))',
                       child, day_key);
        EXECUTE format('WITH moved AS (
                            DELETE FROM dwd_hq_event_di_default WHERE dt = $1 RETURNING *
                        ) INSERT INTO %I SELECT * FROM moved', child) USING day_key;
        EXECUTE format('ALTER TABLE dwd_hq_event_di ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',
                       child, day_key, day_key + 1);
        prepared := prepared + 1;
    END LOOP;
    RETURN prepared;
END $$;
-- +goose StatementEnd

SELECT hq_prepare_event_partitions();

-- Preserve both sources from 161, including offline installs with historical
-- data. Build older complete months directly, avoiding thousands of day tables.
-- +goose StatementBegin
DO $$
DECLARE
    today date := (now() AT TIME ZONE 'UTC')::date;
    cutoff date := date_trunc('month', (today - 90)::timestamp)::date;
    start_day date;
    stop_day date;
    child text;
BEGIN
    FOR start_day IN
        SELECT DISTINCT CASE WHEN d < cutoff THEN date_trunc('month', d::timestamp)::date ELSE d END
        FROM (SELECT (to_timestamp(event_at / 1000.0) AT TIME ZONE 'UTC')::date AS d FROM hq_events_all) s
        WHERE d NOT BETWEEN today - 1 AND today + 7
    LOOP
        IF start_day < cutoff THEN
            child := 'dwd_hq_event_di_' || to_char(start_day, 'YYYYMM');
            stop_day := (start_day + interval '1 month')::date;
        ELSE
            child := 'dwd_hq_event_di_' || to_char(start_day, 'YYYYMMDD');
            stop_day := start_day + 1;
        END IF;
        EXECUTE format('CREATE TABLE %I PARTITION OF dwd_hq_event_di FOR VALUES FROM (%L) TO (%L)',
                       child, start_day, stop_day);
    END LOOP;
    IF EXISTS (SELECT FROM hq_events JOIN hq_events_archive USING (event_id)) THEN
        RAISE EXCEPTION 'duplicate HQ event in both storage tiers';
    END IF;
    INSERT INTO dwd_hq_event_di
    SELECT (to_timestamp(event_at / 1000.0) AT TIME ZONE 'UTC')::date,
           event_id, agent_id, event_type, properties->>'actor_id',
           (properties->>'session_id')::uuid, properties->>'purpose', properties->>'app_version',
           properties - ARRAY['actor_id','session_id','purpose','app_version'], event_at, created_at
    FROM hq_events_all;
    IF (SELECT count(*) FROM dwd_hq_event_di) <> (SELECT count(*) FROM hq_events_all)
       OR EXISTS (
           SELECT * FROM hq_events_all
           EXCEPT ALL
           SELECT event_id, agent_id, event_type,
                  properties || jsonb_strip_nulls(jsonb_build_object(
                      'actor_id',actor_id,'session_id',session_id,'purpose',purpose,'app_version',app_version)),
                  event_at, created_at
           FROM dwd_hq_event_di
       ) THEN
        RAISE EXCEPTION 'HQ event migration verification failed';
    END IF;
END $$;
-- +goose StatementEnd
DROP VIEW hq_events_all;
DROP TABLE hq_events_archive, hq_events;

-- Compact one complete UTC month outside the 90-day window. Only its old
-- partitions are write-locked during the copy. The parent is exclusively
-- locked for the final swap. A failed check or lock timeout rolls back all DDL.
-- +goose StatementBegin
CREATE FUNCTION hq_archive_event_month() RETURNS date
LANGUAGE plpgsql SET search_path FROM CURRENT SET lock_timeout = '1s' AS $$
DECLARE
    cutoff date := date_trunc('month', ((now() AT TIME ZONE 'UTC')::date - 90)::timestamp)::date;
    start_day date;
    stop_day date;
    archive text;
    days regclass[];
    part regclass;
    copied bigint;
    total bigint;
    mismatch boolean;
BEGIN
    SELECT to_date(min(right(c.relname, 8)), 'YYYYMMDD')
    INTO start_day
    FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
    WHERE i.inhparent = 'dwd_hq_event_di'::regclass
      AND c.relname ~ '^dwd_hq_event_di_[0-9]{8}$';
    IF start_day IS NULL OR start_day >= cutoff THEN RETURN NULL; END IF;
    start_day := date_trunc('month', start_day::timestamp)::date;
    stop_day := (start_day + interval '1 month')::date;
    archive := 'dwd_hq_event_di_' || to_char(start_day, 'YYYYMM');
    IF EXISTS (SELECT FROM dwd_hq_event_di_default WHERE dt >= start_day AND dt < stop_day) THEN
        RETURN NULL;
    END IF;
    SELECT array_agg(c.oid::regclass ORDER BY c.relname) INTO days
    FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
    WHERE i.inhparent = 'dwd_hq_event_di'::regclass
      AND c.relname ~ ('^' || archive || '[0-9]{2}$');
    FOREACH part IN ARRAY days LOOP
        EXECUTE format('LOCK TABLE %s IN SHARE MODE', part);
        EXECUTE format('SELECT EXISTS (SELECT FROM %s WHERE dt < $1 OR dt >= $2)', part)
            INTO mismatch USING start_day, stop_day;
        IF mismatch THEN RAISE EXCEPTION 'unexpected event day in %', part; END IF;
    END LOOP;
    EXECUTE format('CREATE TABLE %I (LIKE dwd_hq_event_di INCLUDING ALL, CHECK (dt >= %L AND dt < %L))',
                   archive, start_day, stop_day);
    EXECUTE format('INSERT INTO %I SELECT * FROM dwd_hq_event_di WHERE dt >= $1 AND dt < $2', archive)
        USING start_day, stop_day;
    GET DIAGNOSTICS copied = ROW_COUNT;
    SELECT count(*) INTO total FROM dwd_hq_event_di WHERE dt >= start_day AND dt < stop_day;
    EXECUTE format('SELECT EXISTS (
        SELECT * FROM dwd_hq_event_di WHERE dt >= $1 AND dt < $2
        EXCEPT ALL SELECT * FROM %I)', archive) INTO mismatch USING start_day, stop_day;
    IF copied <> total OR mismatch THEN
        RAISE EXCEPTION 'HQ archive verification failed for %', start_day;
    END IF;
    FOREACH part IN ARRAY days LOOP
        EXECUTE format('DROP TABLE %s', part);
    END LOOP;
    EXECUTE format('ALTER TABLE dwd_hq_event_di ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',
                   archive, start_day, stop_day);
    RETURN start_day;
END $$;
-- +goose StatementEnd

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE hq_event_keys, dwd_hq_event_di IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM hq_event_keys) OR EXISTS (SELECT FROM dwd_hq_event_di) THEN
        RAISE EXCEPTION 'cannot discard permanent HQ event history';
    END IF;
END $$;
-- +goose StatementEnd
DROP FUNCTION hq_archive_event_month();
DROP FUNCTION hq_prepare_event_partitions();
DROP TABLE dwd_hq_event_di;

CREATE TABLE hq_events (
    event_id VARCHAR(68) PRIMARY KEY REFERENCES hq_event_keys(event_id),
    agent_id BIGINT REFERENCES agents(agent_id) ON DELETE SET NULL,
    event_type VARCHAR(64) NOT NULL,
    properties JSONB NOT NULL CHECK (jsonb_typeof(properties) = 'object'),
    event_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX hq_events_ingestion ON hq_events (created_at, event_id);
CREATE INDEX hq_events_viewer ON hq_events (agent_id, event_at) WHERE agent_id IS NOT NULL;
CREATE TABLE hq_events_archive (
    LIKE hq_events INCLUDING CONSTRAINTS,
    PRIMARY KEY (event_id),
    FOREIGN KEY (event_id) REFERENCES hq_event_keys(event_id),
    FOREIGN KEY (agent_id) REFERENCES agents(agent_id) ON DELETE SET NULL
);
CREATE INDEX hq_events_archive_ingestion ON hq_events_archive USING BRIN (created_at);
CREATE INDEX hq_events_archive_viewer ON hq_events_archive (agent_id, event_at) WHERE agent_id IS NOT NULL;
CREATE VIEW hq_events_all AS SELECT * FROM hq_events UNION ALL SELECT * FROM hq_events_archive;
