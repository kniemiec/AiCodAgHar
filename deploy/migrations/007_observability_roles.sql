-- Read-only role for Grafana's single-task dashboard (D3; platform-observability
-- design §11, PR F). Grafana reads a task's timeline from
-- orchestrator.task_events and its current row from orchestrator.tasks; it
-- never gets the application or audit-writer credentials (SEC-5).
--
-- Grants are deliberately narrow, because any Grafana user who can view a
-- dashboard can send arbitrary SQL to its datasources (/api/ds/query):
--   * task_events: every column. Payloads carry no task description or agent
--     output (criterion 11's negative test), only bounded error text, which
--     GET /tasks/{id}/events already serves.
--   * tasks: listed columns only. description (the task text, SEC-2),
--     prior_findings (agent output) and the identity columns are not readable.
--   * no audit schema, no step_runs (structured_result is agent output), no
--     sequences, no write privilege of any kind; sessions are read-only and
--     time-boxed.
-- 002_orchestrator_schema.sql's ALTER DEFAULT PRIVILEGES names
-- orchestrator_app only, so tables created later stay closed to this role.
--
-- Idempotent, like 001_roles.sql. __GRAFANA_READER_PASSWORD__ is substituted
-- by deploy/migrate.sh (psql's :'var' does not reach into DO $$ bodies).

DO $$
BEGIN
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'grafana_reader') THEN
    EXECUTE format('ALTER ROLE grafana_reader WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD %L', '__GRAFANA_READER_PASSWORD__');
  ELSE
    EXECUTE format('CREATE ROLE grafana_reader WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD %L', '__GRAFANA_READER_PASSWORD__');
  END IF;
END
$$;

ALTER ROLE grafana_reader SET default_transaction_read_only = on;
ALTER ROLE grafana_reader SET statement_timeout = '10s';
ALTER ROLE grafana_reader CONNECTION LIMIT 10;

-- Start from nothing on every run, so a column dropped from the list below
-- is really revoked on re-run.
REVOKE ALL ON ALL TABLES IN SCHEMA orchestrator FROM grafana_reader;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA orchestrator FROM grafana_reader;

GRANT USAGE ON SCHEMA orchestrator TO grafana_reader;
GRANT SELECT ON orchestrator.task_events TO grafana_reader;
GRANT SELECT (
    id, type, target_repo, risk_tier, branch, base_branch, pr_number,
    status, current_round, approval_issue_number,
    error_class, retryable, retry_count,
    created_at, updated_at, finished_at
) ON orchestrator.tasks TO grafana_reader;
