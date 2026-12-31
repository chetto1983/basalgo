-- People, companies (tenants) and who belongs to which.
--
-- Row-level security reads two settings that auth.Scope puts on each transaction:
-- basalgo.user_id and basalgo.tenant_id. Unset means nobody, so a forgotten scope shows no
-- rows instead of everyone's.
--
-- Policies look at each other's tables in one direction only, or Postgres reports infinite
-- recursion: tenants -> invitations -> users -> members.

CREATE TABLE accounts.users (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email      text NOT NULL UNIQUE CHECK (email = lower(email) AND char_length(email) <= 254),
    name       text NOT NULL DEFAULT '' CHECK (char_length(name) <= 100),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE accounts.tenants (
    id         uuid PRIMARY KEY,
    slug       text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 60),
    name       text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE accounts.members (
    tenant_id  uuid NOT NULL REFERENCES accounts.tenants ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES accounts.users ON DELETE CASCADE,
    role       text NOT NULL CHECK (role IN ('owner', 'admin', 'member')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id)
);
CREATE INDEX ON accounts.members (user_id);

CREATE TABLE accounts.invitations (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES accounts.tenants ON DELETE CASCADE,
    email      text NOT NULL CHECK (email = lower(email) AND char_length(email) <= 254),
    role       text NOT NULL CHECK (role IN ('admin', 'member')),
    expires_at timestamptz NOT NULL,
    UNIQUE (tenant_id, email)
);
CREATE INDEX ON accounts.invitations (email);

-- Only a hash of the token is kept, so a copy of the database opens no session.
CREATE TABLE accounts.sessions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash bytea NOT NULL UNIQUE,
    user_id    uuid NOT NULL REFERENCES accounts.users ON DELETE CASCADE,
    device     text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);
CREATE INDEX ON accounts.sessions (user_id);
CREATE INDEX ON accounts.sessions (expires_at);

-- One row for each code sent. The key is the hash of a token held by the browser that asked,
-- so a guess needs that browser's cookie, and the row allows five.
CREATE TABLE accounts.sign_ins (
    token_hash bytea PRIMARY KEY,
    email      text NOT NULL,
    code_hash  bytea NOT NULL,
    attempts   int NOT NULL DEFAULT 0,
    expires_at timestamptz NOT NULL
);
CREATE INDEX ON accounts.sign_ins (expires_at);

ALTER TABLE accounts.users ENABLE ROW LEVEL SECURITY;
ALTER TABLE accounts.tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE accounts.members ENABLE ROW LEVEL SECURITY;
ALTER TABLE accounts.invitations ENABLE ROW LEVEL SECURITY;
ALTER TABLE accounts.sessions ENABLE ROW LEVEL SECURITY;

CREATE POLICY members_scope ON accounts.members
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid)
        OR user_id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));

CREATE POLICY users_scope ON accounts.users
    USING (id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid)
        OR EXISTS (SELECT FROM accounts.members m WHERE m.user_id = users.id))
    WITH CHECK (id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid));

CREATE POLICY invitations_scope ON accounts.invitations
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid)
        OR email = (SELECT u.email FROM accounts.users u
                    WHERE u.id = nullif(current_setting('basalgo.user_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));

CREATE POLICY tenants_scope ON accounts.tenants
    USING (id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid)
        OR EXISTS (SELECT FROM accounts.members m WHERE m.tenant_id = tenants.id
                   AND m.user_id = nullif(current_setting('basalgo.user_id', true), '')::uuid)
        OR EXISTS (SELECT FROM accounts.invitations i WHERE i.tenant_id = tenants.id))
    WITH CHECK (id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));

CREATE POLICY sessions_scope ON accounts.sessions
    USING (user_id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid));

GRANT SELECT, UPDATE (name) ON accounts.users TO basalgo_app;
GRANT SELECT, INSERT, UPDATE (name) ON accounts.tenants TO basalgo_app;
GRANT SELECT, INSERT, UPDATE (role), DELETE ON accounts.members TO basalgo_app;
GRANT SELECT, INSERT, UPDATE (role, expires_at), DELETE ON accounts.invitations TO basalgo_app;
GRANT SELECT (id, user_id, device, created_at, expires_at), INSERT, DELETE ON accounts.sessions TO basalgo_app;
GRANT SELECT, INSERT, UPDATE (attempts), DELETE ON accounts.sign_ins TO basalgo_app;

-- The three steps that happen before anyone is known run as the owner, which row-level
-- security does not limit. Each does one thing, and only the application may call them.

-- One round trip for every request: the session, its person and their place in the company.
CREATE FUNCTION accounts.authenticate(p_token_hash bytea, p_slug text)
RETURNS TABLE (session_id uuid, user_id uuid, email text, name text,
               tenant_id uuid, tenant_slug text, tenant_name text, role text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT s.id, u.id, u.email, u.name, t.id, t.slug, t.name, m.role
    FROM accounts.sessions s
    JOIN accounts.users u ON u.id = s.user_id
    LEFT JOIN (accounts.tenants t JOIN accounts.members m ON m.tenant_id = t.id)
        ON t.slug = p_slug AND m.user_id = u.id
    WHERE s.token_hash = p_token_hash AND s.expires_at > now()
$$;

-- Called only after the code proved the address. The first sign-in creates the person.
CREATE FUNCTION accounts.person_for(p_email text) RETURNS uuid
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    INSERT INTO accounts.users (email) VALUES (p_email)
    ON CONFLICT (email) DO UPDATE SET email = excluded.email
    RETURNING id
$$;

CREATE FUNCTION accounts.delete_expired() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    DELETE FROM accounts.sign_ins WHERE expires_at < now();
    DELETE FROM accounts.sessions WHERE expires_at < now();
    DELETE FROM accounts.invitations WHERE expires_at < now();
$$;

REVOKE ALL ON FUNCTION accounts.authenticate(bytea, text), accounts.person_for(text), accounts.delete_expired() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION accounts.authenticate(bytea, text), accounts.person_for(text), accounts.delete_expired() TO basalgo_app;
