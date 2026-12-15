-- +goose Up
ALTER TABLE channel_registrations ADD COLUMN menu_setup_message text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE channel_registrations DROP COLUMN menu_setup_message;
