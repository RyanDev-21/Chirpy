-- name: CreateMedia :exec
INSERT INTO media (id, owner_id, kind, content_type, size, created_at, expires_at, last_access_at, duration_ms, width, height, file_name, waveform)
VALUES (@id, @owner_id, @kind, @content_type, @size, @now::timestamp, @expires_at::timestamp, @now::timestamp,
        sqlc.narg(duration_ms), sqlc.narg(width), sqlc.narg(height), sqlc.narg(file_name), sqlc.narg(waveform));

-- name: MediaUploadedSince :one
-- bytes a user started uploading since @since (daily quota)
SELECT COALESCE(sum(size), 0)::bigint FROM media WHERE owner_id = @owner_id AND created_at >= @since::timestamp;

-- name: MediaStoredBytes :one
-- bytes currently in R2 (or about to be): the global cap. Copies restored
-- from a user's device count too.
SELECT ((SELECT COALESCE(sum(size), 0) FROM media WHERE deleted_at IS NULL)
      + (SELECT COALESCE(sum(m.size), 0) FROM media_restores r JOIN media m ON m.id = r.media_id
         WHERE r.deleted_at IS NULL AND r.claimed_at IS NOT NULL))::bigint;

-- name: GetMedia :one
SELECT * FROM media WHERE id = $1;

-- name: AttachMedia :execrows
-- only the owner's own pending upload, once
UPDATE media SET status = 'ready', chat_type = @chat_type, chat_id = @chat_id, message_id = @message_id
WHERE id = @id AND owner_id = @owner_id AND status = 'pending' AND deleted_at IS NULL;

-- name: MediaForMessages :many
SELECT id, message_id, kind, content_type, size, expires_at, deleted_at, duration_ms, width, height, has_thumbnail, file_name, waveform, withdrawn, owner_id FROM media
WHERE message_id = ANY(@ids::uuid[]) ORDER BY created_at, id;

-- name: RecordMediaDownload :exec
WITH d AS (
    INSERT INTO media_downloads (media_id, user_id) VALUES (@media_id, @user_id) ON CONFLICT DO NOTHING
)
UPDATE media SET last_access_at = @now::timestamp WHERE id = @media_id;

-- name: CountMediaDownloads :one
SELECT count(*)::int FROM media_downloads WHERE media_id = $1;

-- name: MarkMediaDelivered :exec
UPDATE media SET delivered_at = @now::timestamp WHERE id = @id AND delivered_at IS NULL;

-- name: ExpireMediaOfMessage :exec
-- deleting a message deletes its media at the next cleanup
-- (and it's never restored from someone's device)
UPDATE media SET expires_at = CASE WHEN deleted_at IS NULL THEN @now::timestamp ELSE expires_at END, withdrawn = true
WHERE message_id = @message_id;

-- name: ExpireMediaOfGroup :exec
-- a deleted group's media goes at the next cleanup
UPDATE media SET expires_at = CASE WHEN deleted_at IS NULL THEN @now::timestamp ELSE expires_at END, withdrawn = true
WHERE chat_type = 'public' AND chat_id = @group_id;

-- name: MediaToDelete :many
-- delivered 24 h ago, past the 7-day limit, or uploads never attached
SELECT id FROM media
WHERE deleted_at IS NULL
  AND (delivered_at < @delivered_before::timestamp
       OR expires_at < @now::timestamp
       OR owner_id IS NULL -- the uploader deleted their account
       OR (status = 'pending' AND created_at < @pending_before::timestamp))
LIMIT 500;

-- name: LeastRecentlyUsedMedia :many
SELECT id, size FROM media WHERE deleted_at IS NULL ORDER BY last_access_at, created_at LIMIT 500;

-- name: MarkMediaDeleted :exec
UPDATE media SET deleted_at = @now::timestamp WHERE id = ANY(@ids::uuid[]);

-- name: SetThumbnail :execrows
-- only the uploader's own, live video
UPDATE media SET has_thumbnail = true
WHERE id = @id AND owner_id = @owner_id AND kind = 'video' AND deleted_at IS NULL AND NOT has_thumbnail;

-- name: ThumbnailsOf :many
SELECT id FROM media WHERE id = ANY(@ids::uuid[]) AND has_thumbnail;

-- name: GroupMediaVisible :one
-- a member sees a group's media if its message was sent since they joined
SELECT EXISTS (
  SELECT 1 FROM member_table mt
  LEFT JOIN GroupMessage gm ON gm.id = sqlc.narg(message_id)::uuid
  WHERE mt.group_id = @group_id AND mt.member_id = @viewer
    AND COALESCE(gm.created_at, @uploaded_at::timestamp) >= mt.joined_at
)::bool;

-- name: MediaCreatedSince :one
-- uploads and forward copies a user started since @since (count quota:
-- every one is a paid storage write, however small)
SELECT count(*)::bigint FROM media WHERE owner_id = @owner_id AND created_at > @since::timestamp;

-- name: AttachStoryMedia :execrows
-- the owner's own pending photo becomes a story's; it expires with it
UPDATE media SET status = 'ready', chat_type = 'story', chat_id = @owner_id, message_id = @story_id, expires_at = @expires_at::timestamp
WHERE id = @id AND owner_id = @owner_id AND status = 'pending' AND deleted_at IS NULL AND kind = 'image';

-- name: ClaimExpiringBigMedia :many
-- big files in chats that expire before @until and haven't been reminded
-- about: marked as reminded now, so the reminder goes out once
UPDATE media SET reminded_at = @now::timestamp
WHERE id IN (
    SELECT id FROM media
    WHERE deleted_at IS NULL AND status = 'ready' AND reminded_at IS NULL AND owner_id IS NOT NULL
      AND size > @large::bigint AND chat_type IN ('private', 'public')
      AND expires_at > @now::timestamp AND expires_at <= @until::timestamp
    ORDER BY expires_at
    LIMIT 200)
RETURNING id, owner_id, kind, chat_type, chat_id, message_id, created_at, expires_at;

-- name: MediaDownloaders :many
SELECT media_id, user_id FROM media_downloads WHERE media_id = ANY(@ids::uuid[]);

-- name: GroupMembersJoinedBy :many
-- members of @group_id who had joined by @at (so they can see a message from then)
SELECT member_id FROM member_table WHERE group_id = @group_id AND joined_at <= @at::timestamp;

-- name: BlockedWith :many
-- which of @users blocked @owner or were blocked by them
SELECT CASE WHEN blocker_id = @owner::uuid THEN blocked_id ELSE blocker_id END::uuid AS user_id
FROM user_blocks
WHERE (blocker_id = @owner::uuid AND blocked_id = ANY(@users::uuid[]))
   OR (blocked_id = @owner::uuid AND blocker_id = ANY(@users::uuid[]));
