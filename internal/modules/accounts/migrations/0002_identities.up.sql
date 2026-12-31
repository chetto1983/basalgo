-- Accounts at other providers (Google, Microsoft, a company's own) that sign a person in.
-- The key is what the provider promises never to change. An email address is not that.
CREATE TABLE accounts.identities (
    issuer     text NOT NULL,
    subject    text NOT NULL,
    user_id    uuid NOT NULL REFERENCES accounts.users ON DELETE CASCADE,
    provider   text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    id         uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    PRIMARY KEY (issuer, subject)
);
CREATE INDEX ON accounts.identities (user_id);

ALTER TABLE accounts.identities ENABLE ROW LEVEL SECURITY;
CREATE POLICY identities_scope ON accounts.identities
    USING (user_id = (SELECT nullif(current_setting('basalgo.user_id', true), '')::uuid));
GRANT SELECT, INSERT, DELETE ON accounts.identities TO basalgo_app;

-- Set when a code confirms the address of an outside account, which is linked if it is right.
ALTER TABLE accounts.sign_ins
    ADD COLUMN issuer text, ADD COLUMN subject text, ADD COLUMN provider text,
    ADD CHECK (num_nulls(issuer, subject, provider) IN (0, 3));

-- Runs before anyone is known, like accounts.person_for.
CREATE FUNCTION accounts.person_with(p_issuer text, p_subject text) RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT user_id FROM accounts.identities WHERE issuer = p_issuer AND subject = p_subject
$$;
REVOKE ALL ON FUNCTION accounts.person_with(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION accounts.person_with(text, text) TO basalgo_app;
