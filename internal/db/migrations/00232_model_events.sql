-- +goose Up
ALTER TABLE harness_conversation_history
 ADD COLUMN is_replacement boolean NOT NULL DEFAULT false,
 ALTER COLUMN entry_kind DROP DEFAULT,
 DROP CONSTRAINT harness_history_event_kind_check,
 ADD CONSTRAINT harness_history_event_kind_check CHECK (entry_kind IN (
 'request/header','extension','system/message','developer/message','assistant/message',
 'turn_discarded','image_offload','compaction/start','compaction/summary',
 'user/message','compaction/end','compaction/prune','tool/result')) NOT VALID;
DROP INDEX harness_history_checkpoint_idx;
CREATE INDEX harness_history_checkpoint_idx ON harness_conversation_history (session_uuid,thread_uuid,entry_seq DESC)
 WHERE entry_kind = 'user/message' AND is_replacement;

-- +goose Down
DROP INDEX harness_history_checkpoint_idx;
ALTER TABLE harness_conversation_history
 DROP COLUMN is_replacement,
 ALTER COLUMN entry_kind SET DEFAULT 'message',
 DROP CONSTRAINT harness_history_event_kind_check,
 ADD CONSTRAINT harness_history_event_kind_check CHECK (entry_kind IN (
 'message','turn_discarded','image_offload','compaction/start','compaction/summary',
 'user/message','compaction/end','compaction/prune','tool/result')) NOT VALID;
CREATE INDEX harness_history_checkpoint_idx ON harness_conversation_history (session_uuid,thread_uuid,entry_seq DESC)
 WHERE entry_kind = 'user/message';
