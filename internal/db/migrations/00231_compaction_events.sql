-- +goose Up
ALTER TABLE harness_conversation_history
 DROP CONSTRAINT harness_conversation_history_entry_kind_check,
 ADD CONSTRAINT harness_history_event_kind_check CHECK (entry_kind IN (
 'message','turn_discarded','image_offload','compaction/start','compaction/summary',
 'user/message','compaction/end','compaction/prune','tool/result')) NOT VALID;
DROP INDEX harness_history_checkpoint_idx;
CREATE INDEX harness_history_checkpoint_idx ON harness_conversation_history (session_uuid,thread_uuid,entry_seq DESC)
 WHERE entry_kind = 'user/message';

-- +goose Down
ALTER TABLE harness_conversation_history
 DROP CONSTRAINT harness_history_event_kind_check,
 ADD CONSTRAINT harness_conversation_history_entry_kind_check CHECK (entry_kind IN (
 'message','turn_discarded','image_offload','compaction_checkpoint','tool_prune')) NOT VALID;
DROP INDEX harness_history_checkpoint_idx;
CREATE INDEX harness_history_checkpoint_idx ON harness_conversation_history (session_uuid,thread_uuid,entry_seq DESC)
 WHERE entry_kind = 'compaction_checkpoint';
