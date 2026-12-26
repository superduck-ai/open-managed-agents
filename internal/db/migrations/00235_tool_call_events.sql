-- +goose Up
ALTER TABLE harness_conversation_history
 DROP CONSTRAINT harness_history_event_kind_check,
 ADD CONSTRAINT harness_history_event_kind_check CHECK (entry_kind IN (
 'request/header','extension','system/message','developer/message','assistant/message',
 'tool/call','turn_discarded','image_offload','compaction/start','compaction/summary',
 'user/message','compaction/end','compaction/prune','tool/result')) NOT VALID;

-- +goose Down
ALTER TABLE harness_conversation_history
 DROP CONSTRAINT harness_history_event_kind_check,
 ADD CONSTRAINT harness_history_event_kind_check CHECK (entry_kind IN (
 'request/header','extension','system/message','developer/message','assistant/message',
 'turn_discarded','image_offload','compaction/start','compaction/summary',
 'user/message','compaction/end','compaction/prune','tool/result')) NOT VALID;
