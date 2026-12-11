-- +goose Up
-- Which of a user's devices (app installs) still have which files, so a
-- second device can tell "no longer available" from "on your other
-- device" once the server copy is gone, and ask that device for it. A
-- device id is a random UUID the app makes once per installation
-- (X-Chirpy-Device), not a hardware id.
CREATE TABLE app_devices (
    user_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id    UUID NOT NULL,
    last_seen_at TIMESTAMP NOT NULL,
    PRIMARY KEY (user_id, device_id)
);
CREATE INDEX idx_app_devices_seen ON app_devices (last_seen_at);

CREATE TABLE media_copies (
    media_id  UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    user_id   UUID NOT NULL,
    device_id UUID NOT NULL,
    PRIMARY KEY (media_id, user_id, device_id),
    FOREIGN KEY (user_id, device_id) REFERENCES app_devices (user_id, device_id) ON DELETE CASCADE
);
CREATE INDEX idx_media_copies_device ON media_copies (user_id, device_id);

-- files from before this have no copy records: who downloaded or sent them
-- is the best guess
ALTER TABLE media ADD COLUMN copies_tracked BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE media ALTER COLUMN copies_tracked SET DEFAULT true;
-- the message (or group) was deleted: never restored
ALTER TABLE media ADD COLUMN withdrawn BOOLEAN NOT NULL DEFAULT false;

-- the push token's app install: a token Google reports gone (uninstalled)
-- also forgets that device's files
ALTER TABLE user_devices ADD COLUMN device_id UUID;

-- "get it from my other device": a copy uploaded again by one of the
-- user's devices, only for that user's devices, kept 24 hours
CREATE TABLE media_restores (
    id             UUID PRIMARY KEY,
    media_id       UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    asker_device   UUID NOT NULL,
    asked          UUID[] NOT NULL DEFAULT '{}',
    missing        UUID[] NOT NULL DEFAULT '{}',
    created_at     TIMESTAMP NOT NULL,
    claimed_device UUID,
    claimed_at     TIMESTAMP,
    uploaded_at    TIMESTAMP,
    deleted_at     TIMESTAMP
);
CREATE INDEX idx_media_restores_user_media ON media_restores (user_id, media_id);
CREATE INDEX idx_media_restores_live ON media_restores (created_at) WHERE deleted_at IS NULL;

-- +goose Down
DROP TABLE media_restores;
ALTER TABLE user_devices DROP COLUMN device_id;
ALTER TABLE media DROP COLUMN withdrawn;
ALTER TABLE media DROP COLUMN copies_tracked;
DROP TABLE media_copies;
DROP TABLE app_devices;
