-- +goose Up
CREATE TABLE IF NOT EXISTS information_query.admin_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    revision bigint NOT NULL CHECK (revision > 0),
    bot_enabled boolean NOT NULL,
    retention_months integer NOT NULL CHECK (retention_months BETWEEN 12 AND 120),
    prune_paused boolean NOT NULL
);

CREATE TABLE IF NOT EXISTS information_query.admin_settings_requests (
    actor text NOT NULL,
    idempotency_key text NOT NULL,
    audit_id bigint NOT NULL REFERENCES information_query.audit(id) ON DELETE CASCADE,
    expected_revision bigint NOT NULL CHECK (expected_revision >= 0),
    bot_enabled boolean NOT NULL,
    retention_months integer NOT NULL CHECK (retention_months BETWEEN 12 AND 120),
    prune_paused boolean NOT NULL,
    PRIMARY KEY (actor, idempotency_key)
);

CREATE INDEX IF NOT EXISTS info_query_settings_request_audit ON information_query.admin_settings_requests(audit_id);
REVOKE ALL ON information_query.admin_settings, information_query.admin_settings_requests FROM PUBLIC;
