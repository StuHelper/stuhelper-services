CREATE SCHEMA IF NOT EXISTS information_query;
CREATE TABLE IF NOT EXISTS information_query.audit (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 school text NOT NULL,
 group_id text NOT NULL,
 module text NOT NULL,
 body jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS audit_scope ON information_query.audit(school,group_id,module,id);
CREATE INDEX IF NOT EXISTS audit_retention ON information_query.audit(created_at,id);
REVOKE ALL ON SCHEMA information_query FROM PUBLIC;
REVOKE ALL ON information_query.audit FROM PUBLIC;
CREATE TABLE IF NOT EXISTS information_query.audit_holds (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 audit_id bigint,
 request_id text NOT NULL DEFAULT '',
 target_account text NOT NULL DEFAULT '',
 reason text NOT NULL,
 created_by text NOT NULL,
 review_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
 released_at timestamptz,
 released_by text NOT NULL DEFAULT '',
 release_reason text NOT NULL DEFAULT '',
 CONSTRAINT audit_holds_selector_check CHECK (
  audit_id IS NOT NULL OR request_id <> '' OR target_account <> ''
 )
);
CREATE INDEX IF NOT EXISTS audit_holds_active_audit_id
 ON information_query.audit_holds(audit_id)
 WHERE released_at IS NULL AND audit_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS audit_holds_active_request_id
 ON information_query.audit_holds(request_id)
 WHERE released_at IS NULL AND request_id <> '';
CREATE INDEX IF NOT EXISTS audit_holds_active_target_account
 ON information_query.audit_holds(target_account)
 WHERE released_at IS NULL AND target_account <> '';
CREATE INDEX IF NOT EXISTS audit_holds_active_review
 ON information_query.audit_holds(review_at,id)
 WHERE released_at IS NULL;
REVOKE ALL ON information_query.audit_holds FROM PUBLIC;
REVOKE ALL ON SEQUENCE information_query.audit_holds_id_seq FROM PUBLIC;

CREATE OR REPLACE FUNCTION information_query.audit_is_held(
 p_audit_id bigint,
 p_request_id text,
 p_targets jsonb
) RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = information_query, pg_catalog
AS $$
 SELECT EXISTS (
  SELECT 1
  FROM information_query.audit_holds h
  WHERE h.released_at IS NULL
    AND (
     (h.audit_id IS NOT NULL AND h.audit_id = p_audit_id)
     OR (h.request_id <> '' AND h.request_id = p_request_id)
     OR (h.target_account <> '' AND p_targets @> jsonb_build_array(h.target_account))
    )
 );
$$;
ALTER TABLE information_query.audit ADD COLUMN IF NOT EXISTS target_scopes jsonb NOT NULL DEFAULT '{}';

-- The original request scope stays on audit, including rows written by older hosts.
CREATE TABLE IF NOT EXISTS information_query.audit_scopes (
    id bigint NOT NULL REFERENCES information_query.audit(id) ON DELETE CASCADE,
    school text NOT NULL,
    group_id text NOT NULL,
    module text NOT NULL,
    PRIMARY KEY (id, school, group_id, module)
);
CREATE INDEX IF NOT EXISTS audit_school_page ON information_query.audit(school,id DESC);
CREATE INDEX IF NOT EXISTS audit_group_page ON information_query.audit(group_id,id DESC);
CREATE INDEX IF NOT EXISTS audit_module_page ON information_query.audit(module,id DESC);
CREATE INDEX IF NOT EXISTS audit_scopes_school_page ON information_query.audit_scopes(school,id DESC);
CREATE INDEX IF NOT EXISTS audit_scopes_group_page ON information_query.audit_scopes(group_id,id DESC);
CREATE INDEX IF NOT EXISTS audit_scopes_module_page ON information_query.audit_scopes(module,id DESC);
CREATE INDEX IF NOT EXISTS audit_actor_id_desc ON information_query.audit((body->>'actor'),id DESC);
CREATE INDEX IF NOT EXISTS audit_action_id_desc ON information_query.audit((body->>'action'),id DESC);
CREATE INDEX IF NOT EXISTS audit_result_id_desc ON information_query.audit((body->>'result'),id DESC);
CREATE INDEX IF NOT EXISTS audit_channel_id_desc ON information_query.audit((body->>'channel'),id DESC);
CREATE INDEX IF NOT EXISTS audit_targets_gin ON information_query.audit USING gin ((body->'targets') jsonb_path_ops);
-- Keep the original denial evidence and normalize its retired result value.
UPDATE information_query.audit
SET body = jsonb_set(body, '{result}', '"denied"')
WHERE body->>'result' = 'forbidden';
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
