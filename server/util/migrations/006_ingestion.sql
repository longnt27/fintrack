ALTER TABLE transactions ADD CONSTRAINT transactions_owner_id UNIQUE (creator,id);
ALTER TABLE categories ADD CONSTRAINT categories_owner_id UNIQUE (owner,id);
ALTER TABLE transactions ADD COLUMN detail text NOT NULL DEFAULT '' CHECK (octet_length(detail) <= 120);

CREATE TABLE ingestion_devices (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    token_hash text NOT NULL UNIQUE CHECK (token_hash ~ '^[0-9a-f]{64}$'),
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner,id)
);

CREATE TABLE email_connections (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    credentials bytea,
    oauth_state_hash text UNIQUE,
    oauth_expires_at timestamptz,
    mailbox text NOT NULL DEFAULT '',
    history_id text NOT NULL DEFAULT '',
    page_token text NOT NULL DEFAULT '',
    recovery_history_id text NOT NULL DEFAULT '',
    watermark timestamptz NOT NULL DEFAULT now(),
    next_poll_at timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','connected','error','disabled')),
    error_code text NOT NULL DEFAULT '',
    UNIQUE (owner,id)
);

CREATE TABLE account_ingestion_channels (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    account_id text NOT NULL,
    currency text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('notification','email')),
    provider text NOT NULL CHECK (provider IN ('techcombank','cake','vpbank')),
    account_suffix text NOT NULL CHECK (account_suffix ~ '^[0-9]{4}$'),
    device_id uuid,
    email_id uuid,
    sender text,
    enabled boolean NOT NULL DEFAULT true,
    verified_at timestamptz,
    last_event_at timestamptz,
    error_code text NOT NULL DEFAULT '',
    UNIQUE (owner,id),
    UNIQUE (owner,account_id,kind,provider),
    UNIQUE (owner,kind,provider,account_suffix),
    FOREIGN KEY (owner,account_id,currency) REFERENCES financial_accounts(owner,id,currency),
    FOREIGN KEY (owner,device_id) REFERENCES ingestion_devices(owner,id),
    FOREIGN KEY (owner,email_id) REFERENCES email_connections(owner,id),
    CHECK ((kind='notification' AND device_id IS NOT NULL AND email_id IS NULL AND sender IS NULL)
        OR (kind='email' AND device_id IS NULL AND email_id IS NOT NULL AND sender IS NOT NULL AND length(sender) <= 254))
);

CREATE TABLE ingestion_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    channel_id uuid NOT NULL,
    delivery_key text NOT NULL CHECK (length(delivery_key) BETWEEN 1 AND 128),
    payload jsonb CHECK (payload IS NULL OR (jsonb_typeof(payload)='object' AND octet_length(payload::text) <= 18432)),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','review','completed','test','discarded')),
    reason text NOT NULL DEFAULT '',
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at timestamptz NOT NULL DEFAULT now(),
    received_at timestamptz NOT NULL DEFAULT now(),
    transaction_id text,
    UNIQUE (channel_id,delivery_key),
    FOREIGN KEY (owner,channel_id) REFERENCES account_ingestion_channels(owner,id),
    FOREIGN KEY (owner,transaction_id) REFERENCES transactions(creator,id)
);
CREATE INDEX ingestion_pending ON ingestion_events(available_at,id) WHERE status='pending';
CREATE INDEX ingestion_owner_inbox ON ingestion_events(owner,received_at DESC);
CREATE INDEX ingestion_retention ON ingestion_events(received_at);
CREATE INDEX ingestion_email_poll ON email_connections(next_poll_at) WHERE status='connected';

CREATE TABLE counterparties (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 160),
    UNIQUE (owner,id),
    UNIQUE (owner,name)
);
CREATE TABLE counterparty_aliases (
    owner text NOT NULL,
    alias text NOT NULL CHECK (length(alias) BETWEEN 1 AND 160),
    counterparty_id uuid NOT NULL,
    PRIMARY KEY (owner,alias),
    FOREIGN KEY (owner,counterparty_id) REFERENCES counterparties(owner,id)
);
CREATE TABLE transaction_enrichments (
    owner text NOT NULL,
    transaction_id text PRIMARY KEY,
    channel_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type IN ('TECH_IN','TECH_OUT','TECH_PAY_CARD','CARD_1_OUT','CARD_2_OUT')),
    counterparty_id uuid,
    features jsonb NOT NULL,
    predicted_category_id text,
    predicted_detail text NOT NULL DEFAULT '',
    category_confidence double precision NOT NULL CHECK (category_confidence BETWEEN 0 AND 1),
    detail_confidence double precision NOT NULL CHECK (detail_confidence BETWEEN 0 AND 1),
    needs_review boolean NOT NULL,
    original_amount bigint NOT NULL,
    UNIQUE (owner,transaction_id),
    FOREIGN KEY (owner,transaction_id) REFERENCES transactions(creator,id),
    FOREIGN KEY (owner,channel_id) REFERENCES account_ingestion_channels(owner,id),
    FOREIGN KEY (owner,counterparty_id) REFERENCES counterparties(owner,id),
    FOREIGN KEY (owner,predicted_category_id) REFERENCES categories(owner,id)
);
CREATE TABLE classification_feedback (
    owner text NOT NULL,
    transaction_id text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('income','expense')),
    category_id text,
    detail text,
    confirmed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner,transaction_id),
    FOREIGN KEY (owner,transaction_id) REFERENCES transactions(creator,id),
    FOREIGN KEY (owner,category_id) REFERENCES categories(owner,id)
);
CREATE INDEX classification_feedback_history ON classification_feedback(owner,kind,confirmed_at DESC);

CREATE TABLE classification_rules (
    owner text NOT NULL,
    counterparty_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('income','expense')),
    category_id text,
    detail text CHECK (octet_length(detail) <= 120),
    PRIMARY KEY (owner,counterparty_id,kind),
    FOREIGN KEY (owner,counterparty_id) REFERENCES counterparties(owner,id),
    FOREIGN KEY (owner,category_id) REFERENCES categories(owner,id),
    CHECK (category_id IS NOT NULL OR detail IS NOT NULL)
);

DO $$
DECLARE relation text; role_name text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['ingestion_devices','email_connections','account_ingestion_channels','ingestion_events',
        'counterparties','counterparty_aliases','transaction_enrichments','classification_feedback','classification_rules'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', relation);
        EXECUTE format('REVOKE ALL ON TABLE %I FROM PUBLIC', relation);
        FOREACH role_name IN ARRAY ARRAY['anon','authenticated','service_role'] LOOP
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
                EXECUTE format('REVOKE ALL ON TABLE %I FROM %I', relation,role_name);
            END IF;
        END LOOP;
    END LOOP;
END $$;

-- The Edge Function can enqueue only. Authentication, revocation, and insertion
-- share a database transaction with channel verification.
CREATE FUNCTION enqueue_bank_notification(p_hash text,p_channel uuid,p_delivery text,p_payload jsonb,p_test boolean)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE channel_owner text;
BEGIN
    SELECT c.owner INTO channel_owner
    FROM public.account_ingestion_channels c
    JOIN public.ingestion_devices d ON d.owner=c.owner AND d.id=c.device_id
    JOIN public.financial_accounts a ON a.owner=c.owner AND a.id=c.account_id AND a.currency=c.currency
    WHERE c.id=p_channel AND c.kind='notification' AND c.enabled AND NOT a.is_deleted
      AND d.token_hash=p_hash AND d.revoked_at IS NULL
    FOR UPDATE OF c,d;
    IF NOT FOUND THEN RETURN false; END IF;

    INSERT INTO public.ingestion_events(owner,channel_id,delivery_key,payload,status)
    VALUES (channel_owner,p_channel,p_delivery,p_payload,CASE WHEN p_test THEN 'test' ELSE 'pending' END)
    ON CONFLICT (channel_id,delivery_key) DO NOTHING;
    IF FOUND THEN
        UPDATE public.account_ingestion_channels SET last_event_at=now(),
            verified_at=CASE WHEN p_test THEN now() ELSE verified_at END
        WHERE id=p_channel AND owner=channel_owner;
    END IF;
    RETURN true;
END $$;
REVOKE ALL ON FUNCTION enqueue_bank_notification(text,uuid,text,jsonb,boolean) FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['anon','authenticated'] LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON FUNCTION enqueue_bank_notification(text,uuid,text,jsonb,boolean) FROM %I',role_name);
        END IF;
    END LOOP;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='service_role') THEN
        REVOKE ALL ON TABLE financial_accounts,categories,subscriptions,transactions,notifications,ledger_settings,schema_migrations FROM service_role;
        GRANT EXECUTE ON FUNCTION enqueue_bank_notification(text,uuid,text,jsonb,boolean) TO service_role;
    END IF;
END $$;
