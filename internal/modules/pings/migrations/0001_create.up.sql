-- Every table grants the app role exactly what it needs: there are no default privileges.
CREATE TABLE pings.pings (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    message      text NOT NULL CHECK (char_length(message) BETWEEN 1 AND 200),
    created_at   timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz
);

GRANT SELECT, INSERT, UPDATE ON pings.pings TO basalgo_app;
