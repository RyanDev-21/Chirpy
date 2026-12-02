-- +goose Up
-- which of a story's files is its photo: a story can now also carry GIF
-- stickers, each its own file attached to the story
ALTER TABLE stories ADD COLUMN photo_id UUID;
UPDATE stories s SET photo_id = (
    SELECT m.id FROM media m WHERE m.message_id = s.id AND m.chat_type = 'story' ORDER BY m.created_at LIMIT 1);

-- +goose Down
ALTER TABLE stories DROP COLUMN photo_id;
