-- +goose Up
-- Operational metrics (GET /metrics, docs/runbooks). The metrics collector runs without a tenant;
-- these functions return counts only, never tenant data (same pattern as
-- core.outbox_pending_tenants in 0010).

-- Outbox lag: events not yet published, those that ran out of attempts, and the age of the oldest
-- event still waiting.
-- +goose StatementBegin
CREATE FUNCTION core.outbox_stats(max_attempts int)
RETURNS TABLE (pending bigint, dead bigint, oldest_pending_seconds double precision)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT count(*) FILTER (WHERE attempts < max_attempts),
          count(*) FILTER (WHERE attempts >= max_attempts),
          coalesce(extract(epoch FROM now() - min(occurred_at) FILTER (WHERE attempts < max_attempts)), 0)::double precision
   FROM core.outbox WHERE published_at IS NULL $$;
-- +goose StatementEnd

-- Job runs by job and status since a moment (tenant jobs and platform jobs together).
-- +goose StatementBegin
CREATE FUNCTION core.job_run_stats(since timestamptz)
RETURNS TABLE (job text, status text, runs bigint)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT job, status, count(*) FROM (
     SELECT job, status FROM core.job_runs WHERE started_at >= since
     UNION ALL
     SELECT job, status FROM platform.job_runs WHERE started_at >= since
   ) r GROUP BY job, status ORDER BY job, status $$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION core.outbox_stats(int) FROM PUBLIC;
REVOKE ALL ON FUNCTION core.job_run_stats(timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION core.outbox_stats(int) TO erp_app;
GRANT EXECUTE ON FUNCTION core.job_run_stats(timestamptz) TO erp_app;

-- +goose Down
DROP FUNCTION IF EXISTS core.job_run_stats(timestamptz);
DROP FUNCTION IF EXISTS core.outbox_stats(int);
