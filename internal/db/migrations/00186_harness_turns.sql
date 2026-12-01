-- +goose Up
ALTER TABLE harness_inputs RENAME TO harness_turns;
ALTER TABLE harness_turns RENAME COLUMN input_uuid TO turn_uuid;
ALTER TABLE harness_turns ADD COLUMN thread_uuid uuid;
UPDATE harness_turns SET thread_uuid = session_uuid WHERE thread_uuid IS NULL;
ALTER TABLE harness_turns ALTER COLUMN thread_uuid SET NOT NULL;

DELETE FROM harness_turns t
WHERE t.state = 'cancelled'
   OR (t.state = 'claimed' AND NOT EXISTS (
       SELECT 1 FROM harness_thread_state st
       WHERE st.session_uuid = t.session_uuid
         AND st.thread_uuid = t.thread_uuid
         AND st.execution_input_uuid = t.turn_uuid
         AND st.execution->>'state' IN ('pending', 'running', 'waiting_choice', 'waiting_tool')
   ));

ALTER TABLE harness_turns DROP CONSTRAINT IF EXISTS harness_inputs_state_check;
ALTER TABLE harness_turns ADD CONSTRAINT harness_turns_state_check CHECK (state IN ('queued', 'claimed'));

DROP INDEX IF EXISTS harness_inputs_queue_idx;
DROP INDEX IF EXISTS harness_inputs_unpublished_idx;
CREATE INDEX harness_turns_queue_idx ON harness_turns (session_uuid, thread_uuid, id) WHERE state = 'queued';
CREATE INDEX harness_turns_unpublished_idx ON harness_turns (id) WHERE state = 'queued' AND published_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS harness_turns_queue_idx;
DROP INDEX IF EXISTS harness_turns_unpublished_idx;

ALTER TABLE harness_turns DROP CONSTRAINT IF EXISTS harness_turns_state_check;
ALTER TABLE harness_turns ADD CONSTRAINT harness_inputs_state_check CHECK (state IN ('queued', 'claimed', 'cancelled'));

ALTER TABLE harness_turns DROP COLUMN thread_uuid;
ALTER TABLE harness_turns RENAME COLUMN turn_uuid TO input_uuid;
ALTER TABLE harness_turns RENAME TO harness_inputs;

CREATE INDEX harness_inputs_queue_idx ON harness_inputs (session_uuid, id) WHERE state = 'queued';
CREATE INDEX harness_inputs_unpublished_idx ON harness_inputs (id) WHERE state = 'queued' AND published_at IS NULL;
