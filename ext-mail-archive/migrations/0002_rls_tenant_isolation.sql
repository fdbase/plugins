-- Migration: ext-mail-archive/migrations/0002_rls_tenant_isolation.sql
-- Ensures schema app_ext_mail_archive, adds space_id tenant column across all 18 primary tables,
-- and enables PostgreSQL 17 FORCE ROW LEVEL SECURITY keyed on fdbase.org_id and fdbase.space_id.

CREATE SCHEMA IF NOT EXISTS app_ext_mail_archive;

ALTER TABLE mail_accounts ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_folders ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_threads ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_message_dedup ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_messages ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_message_refs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_attachments ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_acl_principals ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_message_bcc_secrets ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_delegated_grants ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_exclusion_rules ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_commitments ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_entity_links ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_domain_directory ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_blob_ledger ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_evidence_receipts ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_legal_holds ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mail_sync_jobs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE mail_accounts ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_accounts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_accounts_tenant_isolation ON mail_accounts;
CREATE POLICY mail_accounts_tenant_isolation ON mail_accounts
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_folders ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_folders FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_folders_tenant_isolation ON mail_folders;
CREATE POLICY mail_folders_tenant_isolation ON mail_folders
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_threads ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_threads FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_threads_tenant_isolation ON mail_threads;
CREATE POLICY mail_threads_tenant_isolation ON mail_threads
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_message_dedup ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_message_dedup FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_message_dedup_tenant_isolation ON mail_message_dedup;
CREATE POLICY mail_message_dedup_tenant_isolation ON mail_message_dedup
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_messages FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_messages_tenant_isolation ON mail_messages;
CREATE POLICY mail_messages_tenant_isolation ON mail_messages
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_messages_default ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_messages_default FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_messages_default_tenant_isolation ON mail_messages_default;
CREATE POLICY mail_messages_default_tenant_isolation ON mail_messages_default
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_message_refs ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_message_refs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_message_refs_tenant_isolation ON mail_message_refs;
CREATE POLICY mail_message_refs_tenant_isolation ON mail_message_refs
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_attachments ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_attachments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_attachments_tenant_isolation ON mail_attachments;
CREATE POLICY mail_attachments_tenant_isolation ON mail_attachments
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_acl_principals ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_acl_principals FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_acl_principals_tenant_isolation ON mail_acl_principals;
CREATE POLICY mail_acl_principals_tenant_isolation ON mail_acl_principals
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_message_bcc_secrets ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_message_bcc_secrets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_message_bcc_secrets_tenant_isolation ON mail_message_bcc_secrets;
CREATE POLICY mail_message_bcc_secrets_tenant_isolation ON mail_message_bcc_secrets
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_delegated_grants ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_delegated_grants FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_delegated_grants_tenant_isolation ON mail_delegated_grants;
CREATE POLICY mail_delegated_grants_tenant_isolation ON mail_delegated_grants
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_exclusion_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_exclusion_rules FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_exclusion_rules_tenant_isolation ON mail_exclusion_rules;
CREATE POLICY mail_exclusion_rules_tenant_isolation ON mail_exclusion_rules
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_commitments ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_commitments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_commitments_tenant_isolation ON mail_commitments;
CREATE POLICY mail_commitments_tenant_isolation ON mail_commitments
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_entity_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_entity_links FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_entity_links_tenant_isolation ON mail_entity_links;
CREATE POLICY mail_entity_links_tenant_isolation ON mail_entity_links
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_domain_directory ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_domain_directory FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_domain_directory_tenant_isolation ON mail_domain_directory;
CREATE POLICY mail_domain_directory_tenant_isolation ON mail_domain_directory
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_blob_ledger ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_blob_ledger FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_blob_ledger_tenant_isolation ON mail_blob_ledger;
CREATE POLICY mail_blob_ledger_tenant_isolation ON mail_blob_ledger
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_evidence_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_evidence_receipts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_evidence_receipts_tenant_isolation ON mail_evidence_receipts;
CREATE POLICY mail_evidence_receipts_tenant_isolation ON mail_evidence_receipts
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_legal_holds ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_legal_holds FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_legal_holds_tenant_isolation ON mail_legal_holds;
CREATE POLICY mail_legal_holds_tenant_isolation ON mail_legal_holds
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE mail_sync_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE mail_sync_jobs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS mail_sync_jobs_tenant_isolation ON mail_sync_jobs;
CREATE POLICY mail_sync_jobs_tenant_isolation ON mail_sync_jobs
    USING (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND (space_id = NULLIF(current_setting('fdbase.space_id', true), '') OR (space_id = '' AND NULLIF(current_setting('fdbase.space_id', true), '') IS NOT NULL))
    )
    WITH CHECK (
        org_id::text = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id <> '' AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
