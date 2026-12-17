DROP INDEX verification_operations_unresolved_unscoped;
CREATE UNIQUE INDEX verification_operations_unresolved_unscoped
 ON verification_operations(workspace_id,task_id,(body->>'SubjectKey'),(body->>'StepID'),(body->>'Target'))
 WHERE state NOT IN ('applied','not_applied','completed')
   AND jsonb_typeof(body->'TargetResources') IS DISTINCT FROM 'array';
