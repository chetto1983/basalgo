-- Keys that let a program act for a company. Only a hash is kept, as with sessions.
CREATE TABLE accounts.api_keys (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES accounts.tenants ON DELETE CASCADE,
    name       text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    role       text NOT NULL CHECK (role IN ('admin', 'member')),
    -- The first characters, so that people can tell their keys apart.
    start      text NOT NULL,
    key_hash   bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    used_at    timestamptz
);
CREATE INDEX ON accounts.api_keys (tenant_id);
ALTER TABLE accounts.api_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY api_keys_scope ON accounts.api_keys
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT (tenant_id, name, role, start, key_hash), DELETE ON accounts.api_keys TO basalgo_app;

-- Runs before anyone is known, like accounts.authenticate. The time of use is exact to the
-- hour: writing it at each request would cost more than the request.
CREATE FUNCTION accounts.authenticate_key(p_key_hash bytea, p_slug text)
RETURNS TABLE (key_id uuid, name text, tenant_id uuid, tenant_slug text, tenant_name text, role text)
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    UPDATE accounts.api_keys SET used_at = now()
    WHERE key_hash = p_key_hash AND (used_at IS NULL OR used_at < now() - interval '1 hour');
    SELECT k.id, k.name, t.id, t.slug, t.name, k.role
    FROM accounts.api_keys k LEFT JOIN accounts.tenants t ON t.id = k.tenant_id AND t.slug = p_slug
    WHERE k.key_hash = p_key_hash;
$$;
REVOKE ALL ON FUNCTION accounts.authenticate_key(bytea, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION accounts.authenticate_key(bytea, text) TO basalgo_app;
