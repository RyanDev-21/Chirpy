-- name: RecordMediaCopy :exec
-- this device of the user has the file (downloaded or sent it)
WITH d AS (
    INSERT INTO app_devices (user_id, device_id, last_seen_at) VALUES (@user_id, @device_id, @now::timestamp)
    ON CONFLICT (user_id, device_id) DO UPDATE SET last_seen_at = EXCLUDED.last_seen_at
)
INSERT INTO media_copies (media_id, user_id, device_id) VALUES (@media_id, @user_id, @device_id)
ON CONFLICT DO NOTHING;

-- name: TrimAppDevices :exec
-- at most @keep devices per user: the least recently seen go
DELETE FROM app_devices a WHERE a.user_id = sqlc.arg(user_id)::uuid AND a.device_id IN (
    SELECT b.device_id FROM app_devices b WHERE b.user_id = sqlc.arg(user_id)::uuid ORDER BY b.last_seen_at DESC OFFSET sqlc.arg(keep)::int);

-- name: TouchAppDevice :exec
UPDATE app_devices SET last_seen_at = @now::timestamp WHERE user_id = @user_id AND device_id = @device_id;

-- name: ForgetMediaCopies :exec
DELETE FROM media_copies WHERE user_id = @user_id AND device_id = @device_id AND media_id = ANY(@ids::uuid[]);

-- name: ForgetAppDevice :exec
-- signed out on this device: it keeps no record of files
DELETE FROM app_devices WHERE user_id = @user_id AND device_id = @device_id;

-- name: ForgetAppDevices :exec
DELETE FROM app_devices WHERE user_id = $1;

-- name: ForgetUnusedAppDevices :execrows
DELETE FROM app_devices WHERE last_seen_at < @before::timestamp;

-- name: CopiesOnOtherDevices :many
-- expired files (of @ids) that one of the user's devices other than
-- @device still has
SELECT DISTINCT media_id FROM media_copies
WHERE user_id = @user_id AND media_id = ANY(@ids::uuid[]) AND device_id <> @device::uuid;

-- name: UntrackedCopies :many
-- files from before copy records: the user sent or downloaded them
SELECT m.id FROM media m
WHERE m.id = ANY(@ids::uuid[]) AND NOT m.copies_tracked
  AND (m.owner_id = @user_id OR EXISTS (SELECT 1 FROM media_downloads d WHERE d.media_id = m.id AND d.user_id = @user_id));

-- name: DevicesWithCopy :many
SELECT device_id FROM media_copies WHERE media_id = @media_id AND user_id = @user_id;

-- name: ForgetCopiesOfMessage :exec
DELETE FROM media_copies WHERE media_id IN (SELECT id FROM media WHERE message_id = @message_id);

-- name: SetPushDevice :exec
UPDATE user_devices SET device_id = sqlc.narg(device_id) WHERE token = @token AND user_id = @user_id;

-- name: ForgetDevicesOfDeadTokens :exec
-- an uninstalled app's push token is gone: so are its files
DELETE FROM app_devices a USING user_devices u
WHERE u.token = ANY(@tokens::text[]) AND a.user_id = u.user_id AND a.device_id = u.device_id;

-- name: CreateMediaRestore :exec
INSERT INTO media_restores (id, media_id, user_id, asker_device, asked, created_at)
VALUES (@id, @media_id, @user_id, @asker_device, @asked::uuid[], @now::timestamp);

-- name: OpenMediaRestore :one
-- the user's request for this file that's still waiting for an upload
SELECT * FROM media_restores
WHERE user_id = @user_id AND media_id = @media_id AND deleted_at IS NULL AND uploaded_at IS NULL
  AND created_at > @since::timestamp
ORDER BY created_at DESC LIMIT 1;

-- name: LiveRestoredCopy :one
-- an uploaded copy for the user's devices, still kept
SELECT * FROM media_restores
WHERE user_id = @user_id AND media_id = @media_id AND deleted_at IS NULL AND uploaded_at > @since::timestamp
ORDER BY uploaded_at DESC LIMIT 1;

-- name: AskMoreDevices :exec
UPDATE media_restores SET asked = ARRAY(SELECT DISTINCT unnest(asked || @devices::uuid[])) WHERE id = @id;

-- name: MarkRestoreMissing :one
UPDATE media_restores SET missing = ARRAY(SELECT DISTINCT unnest(missing || ARRAY[@device::uuid]))
WHERE id = @id AND user_id = @user_id AND @device::uuid = ANY(asked)
RETURNING *;

-- name: ClaimMediaRestore :one
-- the first device to upload wins; the same device may ask again (a failed
-- upload), and a claim with no upload after @stale_before can be taken
UPDATE media_restores SET claimed_device = @device::uuid, claimed_at = @now::timestamp
WHERE id = (
    SELECT id FROM media_restores r
    WHERE r.user_id = @user_id AND r.media_id = @media_id AND r.deleted_at IS NULL AND r.uploaded_at IS NULL
      AND r.created_at > @since::timestamp AND @device::uuid = ANY(r.asked)
    ORDER BY r.created_at DESC LIMIT 1)
  AND (claimed_device IS NULL OR claimed_device = @device::uuid OR claimed_at < @stale_before::timestamp)
RETURNING *;

-- name: FinishMediaRestore :one
UPDATE media_restores SET uploaded_at = @now::timestamp
WHERE user_id = @user_id AND media_id = @media_id AND claimed_device = @device::uuid
  AND deleted_at IS NULL AND uploaded_at IS NULL AND created_at > @since::timestamp
RETURNING *;

-- name: RestoresSince :one
SELECT count(*)::bigint FROM media_restores WHERE user_id = @user_id AND created_at > @since::timestamp;

-- name: RestoresToDelete :many
-- copies kept 24 hours, requests that never got an upload
SELECT id FROM media_restores
WHERE deleted_at IS NULL AND (uploaded_at < @uploaded_before::timestamp OR (uploaded_at IS NULL AND created_at < @created_before::timestamp))
LIMIT 500;

-- name: MarkRestoresDeleted :exec
UPDATE media_restores SET deleted_at = @now::timestamp WHERE id = ANY(@ids::uuid[]);

-- name: PurgeOldRestores :exec
DELETE FROM media_restores WHERE deleted_at < @before::timestamp;

-- name: RestoredBytesSince :one
-- bytes of copies the user's devices started uploading again since @since
-- (they count towards the daily upload limit)
SELECT COALESCE(sum(m.size), 0)::bigint FROM media_restores r JOIN media m ON m.id = r.media_id
WHERE r.user_id = @user_id AND r.claimed_at > @since::timestamp;
