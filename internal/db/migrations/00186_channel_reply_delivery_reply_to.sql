-- +goose Up
ALTER TABLE channel_reply_deliveries ADD COLUMN IF NOT EXISTS reply_to text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE channel_reply_deliveries DROP COLUMN IF EXISTS reply_to;
