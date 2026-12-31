-- The demo slice behind BASALGO_DEMO_ENABLED. Every table grants the app role exactly what
-- it needs: there are no default privileges.
CREATE TABLE basalgo.pings (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    message      text NOT NULL CHECK (char_length(message) BETWEEN 1 AND 200),
    created_at   timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz
);

GRANT SELECT, INSERT, UPDATE ON basalgo.pings TO basalgo_app;
