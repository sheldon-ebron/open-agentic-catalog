CREATE INDEX federation_source_revisions_egress_approval_idx
  ON federation_source_revisions ((configuration ->> 'egressApproval'), retrieval_mode, recorded_at, tenant_id, source_id, revision)
  WHERE configuration ->> 'egressApproval' IS NOT NULL;
