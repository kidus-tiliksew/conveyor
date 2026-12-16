-- component-verification-service invariant 59; req-verification-kits AC-11.6.
-- The paged selections read lists a receipt's fallback after its kit rows, so
-- a context whose only subject is the fallback still returns a selection row.
-- Kit rows gain kind 'kit'. The fallback row has kind 'fallback', an empty
-- kit_id, the fallback state as eligibility, and the selection's
-- fallback_not_frozen reason, under the same 2048-character caps. Its ordinal
-- follows the last kit, so receipt order stays the row order. Selection
-- bodies are unchanged; old rows without a fallback list as before.
CREATE OR REPLACE VIEW verification_read_selections AS
SELECT r.workspace_id,r.task_id,CONCAT(r.id,':',LPAD((k.ordinality-1)::text,10,'0')) AS id,r.context_id,r.run_id,r.state,c.read_at,jsonb_build_object('kit_id',LEFT(COALESCE(k.value #>> '{kit_id}',''),2048),
  'digest',LEFT(COALESCE(k.value #>> '{digest}',''),2048),
  'eligibility',LEFT(COALESCE(k.value #>> '{eligibility}',''),2048),
  'reasons',LEFT(COALESCE((k.value->'reasons')::text,'[]'),2048),
  'truncated',CASE WHEN CHAR_LENGTH(COALESCE(k.value #>> '{kit_id}',''))>2048 OR CHAR_LENGTH(COALESCE(k.value #>> '{digest}',''))>2048 OR CHAR_LENGTH(COALESCE(k.value #>> '{eligibility}',''))>2048 OR CHAR_LENGTH(COALESCE((k.value->'reasons')::text,'[]'))>2048 THEN TRUE::text ELSE FALSE::text END,
  'kind','kit') AS metadata
 FROM verification_selections r JOIN verification_contexts c ON c.workspace_id=r.workspace_id AND c.task_id=r.task_id AND c.id=r.context_id CROSS JOIN LATERAL jsonb_array_elements(r.body #> '{Receipt,kits}') WITH ORDINALITY k(value,ordinality)
UNION ALL
SELECT r.workspace_id,r.task_id,CONCAT(r.id,':',LPAD(COALESCE(jsonb_array_length(r.body #> '{Receipt,kits}'),0)::text,10,'0')) AS id,r.context_id,r.run_id,r.state,c.read_at,jsonb_build_object('kit_id','',
  'digest',LEFT(COALESCE(f.value #>> '{digest}',''),2048),
  'eligibility',LEFT(COALESCE(f.value #>> '{state}',''),2048),
  'reasons',LEFT(COALESCE((f.value->'reasons')::text,'[]'),2048),
  'truncated',CASE WHEN CHAR_LENGTH(COALESCE(f.value #>> '{digest}',''))>2048 OR CHAR_LENGTH(COALESCE(f.value #>> '{state}',''))>2048 OR CHAR_LENGTH(COALESCE((f.value->'reasons')::text,'[]'))>2048 OR CHAR_LENGTH(COALESCE(r.body #>> '{fallback_not_frozen}',''))>2048 THEN TRUE::text ELSE FALSE::text END,
  'kind','fallback',
  'fallback_not_frozen',LEFT(COALESCE(r.body #>> '{fallback_not_frozen}',''),2048)) AS metadata
 FROM verification_selections r JOIN verification_contexts c ON c.workspace_id=r.workspace_id AND c.task_id=r.task_id AND c.id=r.context_id CROSS JOIN LATERAL (SELECT r.body #> '{Receipt,fallback}' AS value) f
 WHERE jsonb_typeof(f.value)='object';
