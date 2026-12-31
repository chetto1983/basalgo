-- Export, deletion and the operator's area.

-- When the company's data goes. Until then an owner can change their mind.
ALTER TABLE accounts.tenants ADD COLUMN delete_after timestamptz;
CREATE INDEX ON accounts.tenants (delete_after) WHERE delete_after IS NOT NULL;
GRANT UPDATE (delete_after) ON accounts.tenants TO basalgo_app;

-- What an export needs and no table says by company. security_invoker keeps the caller's
-- row-level security: without it a view reads everyone's rows.
CREATE VIEW accounts.company WITH (security_invoker = true) AS
    SELECT id AS tenant_id, slug, name, created_at FROM accounts.tenants;
CREATE VIEW accounts.people WITH (security_invoker = true) AS
    SELECT m.tenant_id, u.email, u.name, m.role, m.created_at AS member_since
    FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id;
GRANT SELECT ON accounts.company, accounts.people TO basalgo_app;

-- Deletes every row of a company, in every module: whatever table has a tenant_id. It runs as
-- the owner, because the application may not delete the record of activity. It refuses a
-- company whose time has not come, so a mistake in the application cannot destroy one.
CREATE FUNCTION accounts.erase(p_tenant uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE target record;
BEGIN
    PERFORM FROM accounts.tenants WHERE id = p_tenant AND delete_after <= now() FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'company % is not to be deleted now', p_tenant;
    END IF;
    FOR target IN
        SELECT n.nspname, c.relname
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
        WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition
          AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
    LOOP
        EXECUTE pg_catalog.format('DELETE FROM %I.%I WHERE tenant_id = $1', target.nspname, target.relname) USING p_tenant;
    END LOOP;
    DELETE FROM accounts.tenants WHERE id = p_tenant;
END $$;

CREATE FUNCTION accounts.due_for_erasure() RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT id FROM accounts.tenants WHERE delete_after <= now()
$$;

-- People delete themselves, and nobody else: users_scope also shows colleagues.
CREATE POLICY users_delete ON accounts.users AS RESTRICTIVE FOR DELETE
    USING (id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid));
GRANT DELETE ON accounts.users TO basalgo_app;

-- An operator looking into a company, for a short time and with a reason.
CREATE TABLE accounts.support (
    tenant_id  uuid NOT NULL REFERENCES accounts.tenants ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES accounts.users ON DELETE CASCADE,
    reason     text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 200),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, user_id)
);
CREATE INDEX ON accounts.support (user_id);
ALTER TABLE accounts.support ENABLE ROW LEVEL SECURITY;
CREATE POLICY support_scope ON accounts.support
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT, UPDATE (reason, expires_at), DELETE ON accounts.support TO basalgo_app;

-- The operator's list, across all companies. p_search is a part of a name, or a whole email address.
CREATE FUNCTION accounts.find_companies(p_search text, p_operator uuid)
RETURNS TABLE (id uuid, slug text, name text, created_at timestamptz, delete_after timestamptz, members bigint, support_until timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT t.id, t.slug, t.name, t.created_at, t.delete_after,
           (SELECT count(*) FROM accounts.members m WHERE m.tenant_id = t.id),
           (SELECT s.expires_at FROM accounts.support s WHERE s.tenant_id = t.id AND s.user_id = p_operator AND s.expires_at > now())
    FROM accounts.tenants t
    WHERE strpos(lower(t.name), lower(p_search)) > 0 OR strpos(t.slug, lower(p_search)) > 0
       OR t.id IN (SELECT m.tenant_id FROM accounts.users u JOIN accounts.members m ON m.user_id = u.id WHERE u.email = lower(p_search))
    ORDER BY t.created_at DESC, t.id LIMIT 50
$$;

-- As before, and an operator with support access gets the role "support". The previous
-- release gives that role nothing.
CREATE OR REPLACE FUNCTION accounts.authenticate(p_token_hash bytea, p_slug text)
RETURNS TABLE (session_id uuid, user_id uuid, email text, name text,
               tenant_id uuid, tenant_slug text, tenant_name text, role text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT s.id, u.id, u.email, u.name, c.id, c.slug, c.name, c.role
    FROM accounts.sessions s
    JOIN accounts.users u ON u.id = s.user_id
    LEFT JOIN LATERAL (
        SELECT t.id, t.slug, t.name, coalesce(
            (SELECT m.role FROM accounts.members m WHERE m.tenant_id = t.id AND m.user_id = u.id),
            (SELECT 'support' FROM accounts.support g WHERE g.tenant_id = t.id AND g.user_id = u.id AND g.expires_at > now())) AS role
        FROM accounts.tenants t WHERE t.slug = p_slug) c ON c.role IS NOT NULL
    WHERE s.token_hash = p_token_hash AND s.expires_at > now()
$$;

CREATE OR REPLACE FUNCTION accounts.delete_expired() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    DELETE FROM accounts.sign_ins WHERE expires_at < now();
    DELETE FROM accounts.challenges WHERE expires_at < now();
    DELETE FROM accounts.sessions WHERE expires_at < now();
    DELETE FROM accounts.invitations WHERE expires_at < now();
    DELETE FROM accounts.support WHERE expires_at < now();
$$;

REVOKE ALL ON FUNCTION accounts.erase(uuid), accounts.due_for_erasure(), accounts.find_companies(text, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION accounts.erase(uuid), accounts.due_for_erasure(), accounts.find_companies(text, uuid) TO basalgo_app;
