-- The same answers with less work for Postgres: this runs at every request. For a company the
-- caller has no place in, the role is empty.
CREATE OR REPLACE FUNCTION accounts.authenticate(p_token_hash bytea, p_slug text)
RETURNS TABLE (session_id uuid, user_id uuid, email text, name text,
               tenant_id uuid, tenant_slug text, tenant_name text, role text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT s.id, u.id, u.email, u.name, t.id, t.slug, t.name, coalesce(m.role, CASE WHEN t.id IS NOT NULL THEN
        (SELECT 'support' FROM accounts.support g WHERE g.tenant_id = t.id AND g.user_id = u.id AND g.expires_at > now()) END, '')
    FROM accounts.sessions s
    JOIN accounts.users u ON u.id = s.user_id
    LEFT JOIN accounts.tenants t ON t.slug = p_slug
    LEFT JOIN accounts.members m ON m.tenant_id = t.id AND m.user_id = u.id
    WHERE s.token_hash = p_token_hash AND s.expires_at > now()
$$;
