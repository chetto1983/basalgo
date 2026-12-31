-- Every table grants the app role exactly what it needs: there are no default privileges.
-- tenant_id has no foreign key, because a module does not know another module's tables.
CREATE TABLE pings.pings (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    uuid NOT NULL,
    message      text NOT NULL CHECK (char_length(message) BETWEEN 1 AND 200),
    created_at   timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz
);
CREATE INDEX ON pings.pings (tenant_id);

ALTER TABLE pings.pings ENABLE ROW LEVEL SECURITY;
CREATE POLICY pings_scope ON pings.pings
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));

GRANT SELECT, INSERT, UPDATE ON pings.pings TO basalgo_app;
