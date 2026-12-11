-- +goose Up
ALTER FUNCTION information_query.audit_is_held(bigint, text, jsonb)
    SET search_path = pg_catalog;
REVOKE ALL ON FUNCTION information_query.audit_is_held(bigint, text, jsonb) FROM PUBLIC;
