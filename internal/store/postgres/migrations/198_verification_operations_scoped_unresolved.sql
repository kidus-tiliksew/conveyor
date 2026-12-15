DROP INDEX IF EXISTS verification_operations_unresolved;
CREATE UNIQUE INDEX IF NOT EXISTS verification_operations_unresolved_unscoped
 ON verification_operations(workspace_id,(body->>'SubjectKey'),(body->>'StepID'),(body->>'Target'))
 WHERE state NOT IN ('applied','not_applied','completed')
   AND jsonb_typeof(body->'TargetResources') IS DISTINCT FROM 'array';
CREATE INDEX IF NOT EXISTS verification_operations_unresolved_identity
 ON verification_operations(workspace_id,(body->>'SubjectKey'),(body->>'StepID'),(body->>'Target'))
 WHERE state NOT IN ('applied','not_applied','completed');
