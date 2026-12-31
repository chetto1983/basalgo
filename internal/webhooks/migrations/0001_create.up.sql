-- Addresses of customers that hear about events, and what was sent to each.
CREATE TABLE webhooks.endpoints (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL,
    url         text NOT NULL CHECK (char_length(url) <= 500),
    -- In clear, because each message is signed with it. It opens nothing here: whoever has it
    -- can only forge messages to this one address.
    secret      text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    disabled_at timestamptz
);
CREATE INDEX ON webhooks.endpoints (tenant_id);

CREATE TABLE webhooks.deliveries (
    -- Also the message's own ID, by which the receiver recognises a repetition.
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL,
    endpoint_id uuid NOT NULL REFERENCES webhooks.endpoints ON DELETE CASCADE,
    type        text NOT NULL,
    body        text NOT NULL,
    state       text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'delivered', 'failed')),
    attempts    int NOT NULL DEFAULT 0,
    -- What the last attempt got, in words.
    result      text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz
);
CREATE INDEX ON webhooks.deliveries (tenant_id, created_at DESC);
CREATE INDEX ON webhooks.deliveries (endpoint_id, finished_at) WHERE state = 'delivered';
CREATE INDEX ON webhooks.deliveries (created_at);

ALTER TABLE webhooks.endpoints ENABLE ROW LEVEL SECURITY;
ALTER TABLE webhooks.deliveries ENABLE ROW LEVEL SECURITY;
CREATE POLICY endpoints_scope ON webhooks.endpoints
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
CREATE POLICY deliveries_scope ON webhooks.deliveries
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT (tenant_id, url, secret), UPDATE (disabled_at), DELETE ON webhooks.endpoints TO basalgo_app;
GRANT SELECT, INSERT (tenant_id, endpoint_id, type, body), UPDATE (state, attempts, result, finished_at) ON webhooks.deliveries TO basalgo_app;

CREATE FUNCTION webhooks.delete_old() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    DELETE FROM webhooks.deliveries WHERE created_at < now() - interval '30 days'
$$;
REVOKE ALL ON FUNCTION webhooks.delete_old() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION webhooks.delete_old() TO basalgo_app;
