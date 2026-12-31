-- Passkeys: a key pair on the person's device. Only the public half is here.
CREATE TABLE accounts.passkeys (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    credential_id bytea NOT NULL UNIQUE,
    user_id       uuid NOT NULL REFERENCES accounts.users ON DELETE CASCADE,
    device        text NOT NULL,
    -- As the library wants it back: public key, counter, flags.
    credential    jsonb NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    used_at       timestamptz
);
CREATE INDEX ON accounts.passkeys (user_id);

ALTER TABLE accounts.passkeys ENABLE ROW LEVEL SECURITY;
CREATE POLICY passkeys_scope ON accounts.passkeys
    USING (user_id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid));
GRANT SELECT, INSERT, UPDATE (credential, used_at), DELETE ON accounts.passkeys TO basalgo_app;

-- What the browser was asked to sign. The key is the hash of a token it holds, and reading a
-- row deletes it, so an answer works once.
CREATE TABLE accounts.challenges (
    token_hash bytea PRIMARY KEY,
    challenge  jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX ON accounts.challenges (expires_at);
GRANT SELECT, INSERT, DELETE ON accounts.challenges TO basalgo_app;

-- Runs before anyone is known, like accounts.person_for. The public key it returns opens nothing.
CREATE FUNCTION accounts.passkey(p_credential_id bytea) RETURNS TABLE (user_id uuid, credential jsonb)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT p.user_id, p.credential FROM accounts.passkeys p WHERE p.credential_id = p_credential_id
$$;
REVOKE ALL ON FUNCTION accounts.passkey(bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION accounts.passkey(bytea) TO basalgo_app;

CREATE OR REPLACE FUNCTION accounts.delete_expired() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
    DELETE FROM accounts.sign_ins WHERE expires_at < now();
    DELETE FROM accounts.challenges WHERE expires_at < now();
    DELETE FROM accounts.sessions WHERE expires_at < now();
    DELETE FROM accounts.invitations WHERE expires_at < now();
$$;
