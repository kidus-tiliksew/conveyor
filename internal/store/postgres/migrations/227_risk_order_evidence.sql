-- What a head's submission or refresh recorded with its risk order: the kit
-- selection pins, the requirement version changes since the previous head
-- risk order, and the decisions that the submission recorded. NULL means a
-- plan subject, or an order stored before this file, and a reader states
-- those facts as not recorded. No stored row changes.
ALTER TABLE risk_orders ADD COLUMN IF NOT EXISTS evidence jsonb NULL;
