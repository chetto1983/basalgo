-- The answers to writes that carried an Idempotency-Key, kept for a day.
CREATE TABLE idempotency.answers (
    tenant_id  uuid NOT NULL,
    key        text NOT NULL CHECK (char_length(key) BETWEEN 1 AND 255),
    -- Of the method, path and body: the same key on another request is a mistake.
    request    bytea NOT NULL,
    status     int NOT NULL DEFAULT 0,
    location   text NOT NULL DEFAULT '',
    body       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, key)
);
CREATE INDEX ON idempotency.answers (created_at);
ALTER TABLE idempotency.answers ENABLE ROW LEVEL SECURITY;
CREATE POLICY answers_scope ON idempotency.answers
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT (tenant_id, key, request), UPDATE (status, location, body) ON idempotency.answers TO basalgo_app;

CREATE FUNCTION idempotency.delete_old() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    DELETE FROM idempotency.answers WHERE created_at < now() - interval '1 day'
$$;
REVOKE ALL ON FUNCTION idempotency.delete_old() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION idempotency.delete_old() TO basalgo_app;
