-- +goose Up
ALTER TABLE channel_reply_deliveries ADD COLUMN reply_to text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE channel_reply_deliveries DROP COLUMN reply_to;
