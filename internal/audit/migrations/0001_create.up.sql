-- What happened in each company. The app role may add and read, never change or delete, and
-- cannot choose the time.
CREATE TABLE audit.events (
    tenant_id uuid NOT NULL,
    id        bigint GENERATED ALWAYS AS IDENTITY,
    at        timestamptz NOT NULL DEFAULT now(),
    -- The address as it was then: the person may leave, and the record must still say who.
    actor_id  uuid,
    actor     text NOT NULL,
    action    text NOT NULL,
    summary   text NOT NULL,
    PRIMARY KEY (tenant_id, id)
);
ALTER TABLE audit.events ENABLE ROW LEVEL SECURITY;
CREATE POLICY events_scope ON audit.events
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT (tenant_id, actor_id, actor, action, summary) ON audit.events TO basalgo_app;
