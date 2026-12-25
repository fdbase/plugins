-- Migration: ext-mail-archive/migrations/0001_app_ext_mail_archive.sql
-- Schema: app_ext_mail_archive (provisioned by L2 overlay.ProvisionAppSchemaCredentials for slug "ext-mail-archive").
-- Invariants:
--   1. Zero tables or objects in `public`.
--   2. Zero cross-schema physical foreign keys (all org_id/space_id/user_id UUIDs originate from authenticated extsdk.Principal).
--   3. All 18 tables are idempotent (CREATE TABLE IF NOT EXISTS / CREATE INDEX IF NOT EXISTS).
--   4. Cross-space single-store: mail_threads is unique on (org_id, root_message_id_hash); origin_space_id is provenance only.

-- 1. Managed mailbox accounts (user mailbox, shared team mailbox, passive journal mailbox, offline import source)
CREATE TABLE IF NOT EXISTS mail_accounts (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id              UUID NOT NULL,
    origin_space_id     UUID,
    owner_user_id       UUID,
    email_address       TEXT NOT NULL,
    display_name        TEXT NOT NULL DEFAULT '',
    account_kind        TEXT NOT NULL DEFAULT 'user'
                        CHECK (account_kind IN ('user', 'shared', 'journal', 'import')),
    shared_space_id     UUID,
    driver_type         TEXT NOT NULL
                        CHECK (driver_type IN ('imap', 'm365_graph', 'gmail_api', 'smtp_journal', 'offline_import')),
    provider_preset     TEXT NOT NULL DEFAULT 'generic',
    provider_bucket     TEXT NOT NULL DEFAULT 'default',
    credential_ref      TEXT NOT NULL DEFAULT '',
    config_json         JSONB NOT NULL DEFAULT '{}'::jsonb,
    sync_enabled        BOOLEAN NOT NULL DEFAULT TRUE,
    hot_window_days     INT NOT NULL DEFAULT 30 CHECK (hot_window_days BETWEEN 1 AND 365),
    backfill_enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    status              TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'hot_syncing', 'ready', 'degraded', 'reauth_required', 'paused')),
    last_error          TEXT NOT NULL DEFAULT '',
    last_synced_at      TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, email_address, driver_type)
);
CREATE INDEX IF NOT EXISTS idx_mail_accounts_org_status
    ON mail_accounts (org_id, status) WHERE sync_enabled = TRUE;

-- 2. Folders & protocol cursors (IMAP CONDSTORE/QRESYNC/UIDVALIDITY, Graph Delta, Gmail History, hot/cold watermarks)
CREATE TABLE IF NOT EXISTS mail_folders (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    account_id           UUID NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
    remote_name          TEXT NOT NULL,
    display_name         TEXT NOT NULL,
    special_use          TEXT NOT NULL DEFAULT 'custom'
                         CHECK (special_use IN ('inbox', 'sent', 'archive', 'drafts', 'trash', 'junk', 'journal', 'custom')),
    sync_policy          TEXT NOT NULL DEFAULT 'sync'
                         CHECK (sync_policy IN ('sync', 'skip', 'compliance_only')),
    uidvalidity          BIGINT NOT NULL DEFAULT 0,
    last_uid             BIGINT NOT NULL DEFAULT 0,
    highest_modseq       BIGINT NOT NULL DEFAULT 0,
    hot_synced           BOOLEAN NOT NULL DEFAULT FALSE,
    backfill_oldest_uid  BIGINT NOT NULL DEFAULT 0,
    backfill_cursor      TEXT NOT NULL DEFAULT '',
    backfill_done        BOOLEAN NOT NULL DEFAULT FALSE,
    delta_link           TEXT NOT NULL DEFAULT '',
    history_id           BIGINT NOT NULL DEFAULT 0,
    watch_expires_at     TIMESTAMPTZ,
    reconciling          BOOLEAN NOT NULL DEFAULT FALSE,
    total_messages_est   INT NOT NULL DEFAULT 0,
    synced_messages      INT NOT NULL DEFAULT 0,
    last_synced_at       TIMESTAMPTZ,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (account_id, remote_name)
);
CREATE INDEX IF NOT EXISTS idx_mail_folders_org_acc
    ON mail_folders (org_id, account_id);

-- 3. Conversation threads (org-wide deduplication; never split by space_id across CC participants)
CREATE TABLE IF NOT EXISTS mail_threads (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    origin_space_id      UUID,
    root_message_id_hash TEXT NOT NULL,
    normalized_subject   TEXT NOT NULL DEFAULT '',
    visibility_scope     TEXT NOT NULL DEFAULT 'private_participants'
                         CHECK (visibility_scope IN ('private_participants', 'space_shared', 'vault_isolated')),
    shared_space_id      UUID,
    first_sent_at        TIMESTAMPTZ NOT NULL,
    last_sent_at         TIMESTAMPTZ NOT NULL,
    message_count        INT NOT NULL DEFAULT 1,
    open_commitment_cnt  INT NOT NULL DEFAULT 0,
    has_attachments      BOOLEAN NOT NULL DEFAULT FALSE,
    participants_public  TEXT[] NOT NULL DEFAULT '{}',
    external_domains     TEXT[] NOT NULL DEFAULT '{}',
    primary_customer_id  TEXT NOT NULL DEFAULT '',
    primary_deal_id      TEXT NOT NULL DEFAULT '',
    primary_order_id     TEXT NOT NULL DEFAULT '',
    intent               TEXT NOT NULL DEFAULT 'general',
    sentiment            TEXT NOT NULL DEFAULT 'neutral'
                         CHECK (sentiment IN ('negative', 'neutral', 'positive')),
    summary_zh           TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, root_message_id_hash)
);
CREATE INDEX IF NOT EXISTS idx_mail_threads_org_last
    ON mail_threads (org_id, last_sent_at DESC);
CREATE INDEX IF NOT EXISTS idx_mail_threads_shared_space
    ON mail_threads (org_id, shared_space_id, last_sent_at DESC) WHERE shared_space_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_mail_threads_customer
    ON mail_threads (org_id, primary_customer_id, last_sent_at DESC) WHERE primary_customer_id <> '';
CREATE INDEX IF NOT EXISTS idx_mail_threads_domains_gin
    ON mail_threads USING GIN (external_domains);

-- 4. Unpartitioned global idempotent dedup table (solves cross-month skew & anti-spoof content fingerprint verification)
CREATE TABLE IF NOT EXISTS mail_message_dedup (
    org_id               UUID NOT NULL,
    canonical_dedup_key  CHAR(64) NOT NULL,
    stable_content_fp    CHAR(64) NOT NULL,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    outbound_idemp_key   TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, canonical_dedup_key)
);
CREATE INDEX IF NOT EXISTS idx_mail_dedup_outbound
    ON mail_message_dedup (org_id, outbound_idemp_key) WHERE outbound_idemp_key <> '';

-- 5. Deduplicated email messages (dynamically monthly RANGE partitioned on sent_at; zero BCC columns)
CREATE TABLE IF NOT EXISTS mail_messages (
    id                   UUID NOT NULL DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    origin_space_id      UUID,
    thread_id            UUID NOT NULL,
    canonical_dedup_key  CHAR(64) NOT NULL,
    rfc_message_id       TEXT NOT NULL DEFAULT '',
    in_reply_to          TEXT NOT NULL DEFAULT '',
    references_ids       TEXT[] NOT NULL DEFAULT '{}',
    origin               TEXT NOT NULL DEFAULT 'external_sync'
                         CHECK (origin IN ('external_sync', 'fdbase_outbound', 'offline_import')),
    stable_content_fp    CHAR(64) NOT NULL,
    evidence_grade       TEXT NOT NULL DEFAULT 'sent_only'
                         CHECK (evidence_grade IN ('sent_only', 'full_dkim', 'journal_wrapped')),
    raw_eml_sha256       CHAR(64) NOT NULL DEFAULT '',
    raw_eml_blob_key     TEXT NOT NULL DEFAULT '',
    raw_eml_compressed   BOOLEAN NOT NULL DEFAULT TRUE,
    raw_size_bytes       BIGINT NOT NULL DEFAULT 0,
    sent_at              TIMESTAMPTZ NOT NULL,
    received_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    direction            TEXT NOT NULL DEFAULT 'inbound'
                         CHECK (direction IN ('inbound', 'outbound', 'internal')),
    sender_user_id       UUID,
    from_address         TEXT NOT NULL DEFAULT '',
    from_name            TEXT NOT NULL DEFAULT '',
    to_addresses         TEXT[] NOT NULL DEFAULT '{}',
    cc_addresses         TEXT[] NOT NULL DEFAULT '{}',
    subject              TEXT NOT NULL DEFAULT '',
    snippet              TEXT NOT NULL DEFAULT '',
    clean_body_text      TEXT NOT NULL DEFAULT '',
    line_anchor_map_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    body_html_blob_key   TEXT NOT NULL DEFAULT '',
    headers_safe_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    dkim_spf_status      TEXT NOT NULL DEFAULT 'unknown'
                         CHECK (dkim_spf_status IN ('pass', 'warn', 'fail', 'unknown')),
    has_attachments      BOOLEAN NOT NULL DEFAULT FALSE,
    attachment_count     SMALLINT NOT NULL DEFAULT 0,
    triage_class         TEXT NOT NULL DEFAULT 'business_candidate'
                         CHECK (triage_class IN ('business_candidate', 'transactional_system', 'archive_only_noise', 'security_quarantine')),
    security_state       TEXT NOT NULL DEFAULT 'clean'
                         CHECK (security_state IN ('clean', 'auth_warning', 'quarantined', 'blocked')),
    visibility_scope     TEXT NOT NULL DEFAULT 'private_participants'
                         CHECK (visibility_scope IN ('private_participants', 'space_shared', 'vault_isolated')),
    shared_space_id      UUID,
    ai_indexable         BOOLEAN NOT NULL DEFAULT TRUE,
    parse_status         TEXT NOT NULL DEFAULT 'ok'
                         CHECK (parse_status IN ('ok', 'partial', 'failed')),
    ai_stage             SMALLINT NOT NULL DEFAULT 0,
    search_tsv           TSVECTOR,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (id, sent_at)
) PARTITION BY RANGE (sent_at);

-- Default fallback partition (normal monthly partitions are pre-created dynamically by PartitionManager before insert)
CREATE TABLE IF NOT EXISTS mail_messages_default PARTITION OF mail_messages DEFAULT;

CREATE INDEX IF NOT EXISTS idx_mail_messages_org_sent
    ON mail_messages (org_id, sent_at DESC);
CREATE INDEX IF NOT EXISTS idx_mail_messages_shared_space
    ON mail_messages (org_id, shared_space_id, sent_at DESC) WHERE shared_space_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_mail_messages_thread
    ON mail_messages (org_id, thread_id, sent_at ASC);
CREATE INDEX IF NOT EXISTS idx_mail_messages_from_sent
    ON mail_messages (org_id, from_address, sent_at DESC);
CREATE INDEX IF NOT EXISTS idx_mail_messages_rfc_id
    ON mail_messages (org_id, rfc_message_id) WHERE rfc_message_id <> '';
CREATE INDEX IF NOT EXISTS idx_mail_messages_search_gin
    ON mail_messages USING GIN (search_tsv);
CREATE INDEX IF NOT EXISTS idx_mail_messages_ai_pending
    ON mail_messages (org_id, sent_at DESC)
    WHERE ai_stage = 1 AND triage_class IN ('business_candidate', 'transactional_system') AND ai_indexable = TRUE;

-- 6. Per-mailbox folder references (N mailbox copies -> 1 deduplicated mail_messages row)
CREATE TABLE IF NOT EXISTS mail_message_refs (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    account_id           UUID NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
    folder_id            UUID NOT NULL REFERENCES mail_folders(id) ON DELETE CASCADE,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    remote_uid           BIGINT NOT NULL DEFAULT 0,
    remote_msg_id        TEXT NOT NULL DEFAULT '',
    flags                TEXT[] NOT NULL DEFAULT '{}',
    is_deleted_remote    BOOLEAN NOT NULL DEFAULT FALSE,
    synced_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (folder_id, remote_msg_id)
);
CREATE INDEX IF NOT EXISTS idx_mail_refs_msg
    ON mail_message_refs (org_id, message_id, sent_at);
CREATE INDEX IF NOT EXISTS idx_mail_refs_folder_uid
    ON mail_message_refs (folder_id, remote_uid) WHERE remote_uid > 0;

-- 7. Attachments & inline CID assets (content-addressed pointers into S3 CAS)
CREATE TABLE IF NOT EXISTS mail_attachments (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    part_index           SMALLINT NOT NULL DEFAULT 0,
    filename             TEXT NOT NULL,
    mime_type            TEXT NOT NULL DEFAULT 'application/octet-stream',
    size_bytes           BIGINT NOT NULL,
    blob_sha256          CHAR(64) NOT NULL,
    blob_key             TEXT NOT NULL,
    content_id           TEXT NOT NULL DEFAULT '',
    is_inline            BOOLEAN NOT NULL DEFAULT FALSE,
    has_macro            BOOLEAN NOT NULL DEFAULT FALSE,
    security_flag        TEXT NOT NULL DEFAULT 'clean'
                         CHECK (security_flag IN ('clean', 'blocked_executable', 'macro_warning', 'archive_bomb_suspected', 'injection_quarantined')),
    doc_route            TEXT NOT NULL DEFAULT 'archive_only'
                         CHECK (doc_route IN ('inline_ignored', 'ambient_capture', 'living_kb', 'archive_only', 'security_blocked')),
    downstream_ref       TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (message_id, sent_at, part_index)
);
CREATE INDEX IF NOT EXISTS idx_mail_attachments_msg
    ON mail_attachments (org_id, message_id, sent_at);
CREATE INDEX IF NOT EXISTS idx_mail_attachments_sha
    ON mail_attachments (org_id, blob_sha256);

-- 8. Single-store multi-ACL principals (fail-closed access control)
CREATE TABLE IF NOT EXISTS mail_acl_principals (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    thread_id            UUID NOT NULL,
    principal_type       TEXT NOT NULL CHECK (principal_type IN ('user', 'space_shared', 'compliance_role')),
    principal_id         UUID NOT NULL,
    participant_role     TEXT NOT NULL CHECK (participant_role IN (
                             'from', 'to', 'cc', 'bcc', 'mailbox_owner',
                             'space_shared', 'delegated_reader', 'compliance_auditor'
                         )),
    can_view_bcc         BOOLEAN NOT NULL DEFAULT FALSE,
    grant_id             UUID,
    expires_at           TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (can_view_bcc = FALSE OR participant_role IN ('from', 'compliance_auditor')),
    UNIQUE (org_id, message_id, principal_type, principal_id, participant_role)
);
CREATE INDEX IF NOT EXISTS idx_mail_acl_principal_timeline
    ON mail_acl_principals (org_id, principal_type, principal_id, sent_at DESC, message_id);
CREATE INDEX IF NOT EXISTS idx_mail_acl_msg_check
    ON mail_acl_principals (org_id, message_id, sent_at, principal_type, principal_id);
CREATE INDEX IF NOT EXISTS idx_mail_acl_thread_lookup
    ON mail_acl_principals (org_id, principal_type, principal_id, thread_id);

-- 9. Physically isolated BCC secrets table (never exposed in mail_messages, search_tsv, or LLM prompts)
CREATE TABLE IF NOT EXISTS mail_message_bcc_secrets (
    org_id               UUID NOT NULL,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    bcc_address          TEXT NOT NULL,
    bcc_display_name     TEXT NOT NULL DEFAULT '',
    matched_user_id      UUID,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, message_id, bcc_address)
);

-- 10. Explicit delegated grants (manager scoped penetration, offboarding handover, eDiscovery audit)
CREATE TABLE IF NOT EXISTS mail_delegated_grants (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    grant_kind           TEXT NOT NULL CHECK (grant_kind IN ('manager_scoped', 'offboarding_handover', 'ediscovery_audit')),
    source_user_id       UUID NOT NULL,
    grantee_user_id      UUID NOT NULL,
    scope_type           TEXT NOT NULL CHECK (scope_type IN ('bound_customer_domains', 'bound_entities', 'date_window', 'legal_case')),
    scope_filter_json    JSONB NOT NULL,
    approval_id          UUID NOT NULL,
    handover_plan_id     TEXT NOT NULL DEFAULT '',
    case_ref             TEXT NOT NULL DEFAULT '',
    status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'expired', 'revoked')),
    starts_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at           TIMESTAMPTZ NOT NULL,
    created_by           UUID NOT NULL,
    revoked_by           UUID,
    revoked_at           TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_mail_grants_grantee
    ON mail_delegated_grants (org_id, grantee_user_id, status, expires_at);

-- 11. Tenant exclusion & vault-isolation rules (RE2 linear regex only)
CREATE TABLE IF NOT EXISTS mail_exclusion_rules (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    rule_name            TEXT NOT NULL,
    action               TEXT NOT NULL CHECK (action IN ('drop_before_ingest', 'isolate_vault_space')),
    target_space_id      UUID,
    match_type           TEXT NOT NULL CHECK (match_type IN ('exact_address', 'domain', 'subject_re2', 'header_re2')),
    pattern              TEXT NOT NULL,
    priority             INT NOT NULL DEFAULT 100,
    enabled              BOOLEAN NOT NULL DEFAULT TRUE,
    created_by           UUID NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 12. Business commitment ledger (anchored to fdb:// line ranges)
CREATE TABLE IF NOT EXISTS mail_commitments (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    thread_id            UUID NOT NULL,
    message_id           UUID NOT NULL,
    sent_at              TIMESTAMPTZ NOT NULL,
    customer_id          TEXT NOT NULL DEFAULT '',
    direction            TEXT NOT NULL CHECK (direction IN ('ours', 'theirs')),
    actor_email          TEXT NOT NULL DEFAULT '',
    description          TEXT NOT NULL,
    due_date             DATE,
    severity             TEXT NOT NULL DEFAULT 'medium' CHECK (severity IN ('critical', 'high', 'medium', 'low')),
    status               TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'fulfilled', 'overdue', 'cancelled')),
    source_anchor        TEXT NOT NULL,
    excerpt              TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_mail_commitments_due
    ON mail_commitments (org_id, status, due_date) WHERE status IN ('open', 'in_progress', 'overdue');

-- 13. Ontology cross-entity links (Customer / Contact / Deal / Order)
CREATE TABLE IF NOT EXISTS mail_entity_links (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    thread_id            UUID NOT NULL,
    entity_type          TEXT NOT NULL CHECK (entity_type IN ('customer', 'contact', 'deal', 'order')),
    entity_id            TEXT NOT NULL,
    entity_uri           TEXT NOT NULL,
    match_tier           TEXT NOT NULL CHECK (match_tier IN ('p1_doc_no', 'p2_exact_email', 'p3_corp_domain', 'p4_suggested', 'manual')),
    confidence           REAL NOT NULL DEFAULT 1.0,
    status               TEXT NOT NULL DEFAULT 'confirmed' CHECK (status IN ('confirmed', 'suggested', 'rejected')),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, thread_id, entity_type, entity_id)
);
CREATE INDEX IF NOT EXISTS idx_mail_entity_links_entity
    ON mail_entity_links (org_id, entity_type, entity_id, status);

-- 14. Public/private domain governance & corporate alias directory
CREATE TABLE IF NOT EXISTS mail_domain_directory (
    org_id               UUID NOT NULL,
    domain               TEXT NOT NULL,
    domain_kind          TEXT NOT NULL CHECK (domain_kind IN ('freemail_denylist', 'internal_domain', 'corporate_alias')),
    canonical_domain     TEXT NOT NULL DEFAULT '',
    linked_customer_id   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (org_id, domain)
);

-- 15. S3 CAS reference-count, 24h GC cooldown state machine & legal hold ledger
CREATE TABLE IF NOT EXISTS mail_blob_ledger (
    org_id               UUID NOT NULL,
    blob_sha256          CHAR(64) NOT NULL,
    blob_key             TEXT NOT NULL,
    blob_kind            TEXT NOT NULL CHECK (blob_kind IN ('raw_eml', 'attachment', 'html_body')),
    size_bytes           BIGINT NOT NULL,
    ref_count            INT NOT NULL DEFAULT 1 CHECK (ref_count >= 0),
    gc_state             TEXT NOT NULL DEFAULT 'active' CHECK (gc_state IN ('active', 'deleting')),
    zero_ref_since       TIMESTAMPTZ,
    retain_until         TIMESTAMPTZ,
    legal_hold_count     INT NOT NULL DEFAULT 0 CHECK (legal_hold_count >= 0),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, blob_sha256)
);
CREATE INDEX IF NOT EXISTS idx_mail_blob_gc
    ON mail_blob_ledger (org_id, zero_ref_since)
    WHERE ref_count = 0 AND legal_hold_count = 0 AND gc_state = 'active' AND zero_ref_since IS NOT NULL;

-- 16. WORM chained legal evidence receipts
CREATE TABLE IF NOT EXISTS mail_evidence_receipts (
    seq                  BIGSERIAL PRIMARY KEY,
    org_id               UUID NOT NULL,
    message_id           UUID NOT NULL,
    raw_eml_sha256       CHAR(64) NOT NULL,
    raw_eml_bytes        BIGINT NOT NULL,
    dkim_verified        BOOLEAN NOT NULL DEFAULT FALSE,
    chain_hash           CHAR(64) NOT NULL,
    ingested_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, message_id)
);

-- 17. Legal hold rules (highest priority, blocks retention purge & GDPR hard delete with 409)
CREATE TABLE IF NOT EXISTS mail_legal_holds (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id               UUID NOT NULL,
    case_ref             TEXT NOT NULL,
    scope_filter_json    JSONB NOT NULL,
    status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'released')),
    created_by           UUID NOT NULL,
    released_by          UUID,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    released_at          TIMESTAMPTZ
);

-- 18. Pure PG17 dual-track async job queue (FOR UPDATE SKIP LOCKED; zero Redis/Kafka)
CREATE TABLE IF NOT EXISTS mail_sync_jobs (
    id                   BIGSERIAL PRIMARY KEY,
    org_id               UUID NOT NULL,
    account_id           UUID REFERENCES mail_accounts(id) ON DELETE CASCADE,
    folder_id            UUID REFERENCES mail_folders(id) ON DELETE CASCADE,
    provider_bucket      TEXT NOT NULL DEFAULT 'default',
    job_type             TEXT NOT NULL CHECK (job_type IN (
                             'incremental', 'hot_backfill', 'cold_backfill',
                             'reconcile_uidvalidity', 'watch_renew', 'offline_import',
                             'ai_stage2_extract', 'gc_blobs'
                         )),
    priority             SMALLINT NOT NULL DEFAULT 50,
    payload_json         JSONB NOT NULL DEFAULT '{}'::jsonb,
    dedupe_key           TEXT,
    status               TEXT NOT NULL DEFAULT 'queued'
                         CHECK (status IN ('queued', 'running', 'completed', 'dead_letter')),
    run_after            TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_by            TEXT NOT NULL DEFAULT '',
    locked_until         TIMESTAMPTZ,
    attempt              SMALLINT NOT NULL DEFAULT 0,
    max_attempts         SMALLINT NOT NULL DEFAULT 8,
    last_error           TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_mail_sync_jobs_dedupe
    ON mail_sync_jobs (org_id, dedupe_key) WHERE dedupe_key IS NOT NULL AND status IN ('queued', 'running');
CREATE INDEX IF NOT EXISTS idx_mail_sync_jobs_dequeue
    ON mail_sync_jobs (priority DESC, run_after ASC, id ASC) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS idx_mail_sync_jobs_running_lease
    ON mail_sync_jobs (folder_id, locked_until) WHERE status = 'running';
