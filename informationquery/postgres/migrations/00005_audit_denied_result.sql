-- +goose Up
-- Keep the original denial evidence and normalize its retired result value.
UPDATE information_query.audit
SET body = jsonb_set(body, '{result}', '"denied"')
WHERE body->>'result' = 'forbidden';
