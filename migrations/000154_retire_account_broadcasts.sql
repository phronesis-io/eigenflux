-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Limit access to per-account counts. Operators need no general broadcast write grant.
-- +goose StatementBegin
CREATE FUNCTION account_broadcast_impact(owner_id bigint, OUT pending bigint, OUT missing bigint)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NOT public.eigenflux_can_soft_delete_account() THEN
        RAISE EXCEPTION 'account erasure operator membership required' USING ERRCODE = '42501';
    END IF;
    SELECT count(*) FILTER (WHERE p.status <> 5), count(*) FILTER (WHERE p.item_id IS NULL)
    INTO pending, missing
    FROM public.raw_items r LEFT JOIN public.processed_items p USING (item_id)
    WHERE r.author_agent_id = owner_id;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION retire_account_broadcasts() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_RELID <> 'public.agents'::regclass OR NOT public.eigenflux_can_soft_delete_account() THEN
        RAISE EXCEPTION 'invalid retirement context' USING ERRCODE = '42501';
    END IF;
    UPDATE public.processed_items p
    SET status = 5, updated_at = (extract(epoch FROM transaction_timestamp()) * 1000)::bigint
    FROM public.raw_items r
    WHERE r.author_agent_id = NEW.agent_id AND p.item_id = r.item_id AND p.status <> 5;
    IF EXISTS (SELECT FROM public.account_broadcast_impact(NEW.agent_id) WHERE pending <> 0 OR missing <> 0) THEN
        RAISE EXCEPTION 'incomplete account broadcast retirement';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION retire_account_broadcasts() FROM PUBLIC;
CREATE TRIGGER retire_account_broadcasts AFTER UPDATE OF identity_state ON agents
    FOR EACH ROW WHEN (NEW.identity_state = 'deleted' AND OLD.identity_state <> 'deleted')
    EXECUTE FUNCTION retire_account_broadcasts();

-- +goose Down
DROP TRIGGER retire_account_broadcasts ON agents;
DROP FUNCTION retire_account_broadcasts();
DROP FUNCTION account_broadcast_impact(bigint);
