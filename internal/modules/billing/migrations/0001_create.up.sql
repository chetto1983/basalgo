-- What Stripe last said about each company. The product reads this and never asks Stripe
-- while a person waits, except on the billing page.
CREATE TABLE billing.companies (
    tenant_id   uuid PRIMARY KEY,
    -- Empty until the company first goes to pay.
    customer_id text UNIQUE,
    plan        text NOT NULL DEFAULT 'free',
    status      text NOT NULL DEFAULT '',
    -- The end of the period that is paid, or of the trial.
    period_end  timestamptz,
    -- Set when the subscription will not renew.
    ends_at     timestamptz,
    trial_used  boolean NOT NULL DEFAULT false
);
CREATE INDEX ON billing.companies (period_end) WHERE status <> '';
ALTER TABLE billing.companies ENABLE ROW LEVEL SECURITY;
CREATE POLICY companies_scope ON billing.companies
    USING (tenant_id = (SELECT nullif(current_setting('basalgo.tenant_id', true), '')::uuid));
GRANT SELECT, INSERT (tenant_id), UPDATE (customer_id, plan, status, period_end, ends_at, trial_used)
    ON billing.companies TO basalgo_app;

-- A webhook names Stripe's customer, before any company is in scope.
CREATE FUNCTION billing.company_of(p_customer_id text) RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT tenant_id FROM billing.companies WHERE customer_id = p_customer_id
$$;
REVOKE ALL ON FUNCTION billing.company_of(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing.company_of(text) TO basalgo_app;

-- Companies whose period ended a day ago without news: their webhook was lost.
CREATE FUNCTION billing.overdue() RETURNS SETOF text
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = '' AS $$
    SELECT customer_id FROM billing.companies
    WHERE status <> '' AND period_end < now() - interval '1 day' AND customer_id IS NOT NULL
$$;
REVOKE ALL ON FUNCTION billing.overdue() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing.overdue() TO basalgo_app;
