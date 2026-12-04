-- Archive closes open System Design drift with outcome document_archived.
-- No recorded row changes. SingleStore declares this column with no CHECK.
ALTER TABLE repository_drift DROP CONSTRAINT repository_drift_check;
ALTER TABLE repository_drift ADD CONSTRAINT repository_drift_check CHECK (
    (resolved_at IS NULL AND outcome = '') OR
    (resolved_at IS NOT NULL AND outcome IN (
        'requirements_amended','design_document_updated','conflict_resolved','change_reverted','document_archived'
    ))
);
