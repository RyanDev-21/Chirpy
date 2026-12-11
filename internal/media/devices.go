package media

// Files on your other devices. Text syncs to every device forever, but the
// server keeps a file only for a while. Once its copy is gone, a second
// device (a tablet, a new phone) can't download it any more, though another
// of the user's devices may still have it. So the server records which
// device (app install, X-Chirpy-Device) has which file, says on each
// expired file whether one of your other devices still has it
// (on_my_devices), and passes "send me this file" between your own
// devices. The copy one of them uploads again is only for that user's
// devices, never the rest of the chat: a changed picture can't be passed
// off as what someone else sent.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"RyanDev-21.com/Chirpy/internal/database"
	"RyanDev-21.com/Chirpy/internal/platform/reqctx"
	"RyanDev-21.com/Chirpy/internal/platform/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	// RestoreOpen is how long a request waits for one of the user's devices
	// to upload (it may wait for Wi-Fi); RestoreKeep how long the uploaded
	// copy stays.
	RestoreOpen = 24 * time.Hour
	RestoreKeep = 24 * time.Hour
	// a claim with no upload after this may be taken by another device
	restoreClaimStale = time.Hour
	// MaxRestoresPerDay caps "get it from my other device" per user.
	MaxRestoresPerDay = 100
	// UnusedDevice: a device not seen this long loses its records.
	UnusedDevice = 60 * 24 * time.Hour
	// MaxAppDevices per user; the least recently seen go first.
	MaxAppDevices = 10
	// MaxForget is the most ids per POST /api/media/forget.
	MaxForget  = 500
	touchEvery = time.Hour
)

// WebSocket events.
const (
	EvMediaRequest     = "MediaRequest"     // app -> server {"media_id"}
	EvMediaMissing     = "MediaMissing"     // app -> server {"media_id","request_id"}
	EvMediaWanted      = "MediaWanted"      // server -> devices that have it {"media_id","request_id"}
	EvMediaRequestDone = "MediaRequestDone" // server -> the other asked devices {"request_id"}
	EvMediaRestored    = "MediaRestored"    // server -> the asking device {"media_id"}
	EvMediaUnavailable = "MediaUnavailable" // server -> the asking device {"media_id","reason"}

	ReasonNoDevice = "no_device_online"
	ReasonGone     = "gone"
	ReasonLimit    = "limit"
)

var (
	ErrNoDevice       = errors.New("send the X-Chirpy-Device header of this app install")
	ErrNoRestore      = errors.New("no open request for this file from your other device")
	ErrRestoreTaken   = errors.New("another of your devices is already sending this file")
	ErrNotUploaded    = errors.New("upload the file first")
	ErrTooManyForget  = errors.New("at most 500 ids per call")
	ErrNotRestoreable = errors.New("this file can't be restored")
)

// Online is one of a user's live connections.
type Online struct {
	Device uuid.UUID
	Web    bool
}

// Devices is what the restore flow needs from the websocket hub.
type Devices interface {
	// OnlineDevices lists the user's connected devices.
	OnlineDevices(user uuid.UUID) []Online
	// SendToDevice sends an event to every connection of one device.
	SendToDevice(user, device uuid.UUID, event string, payload any)
}

// SetDevices installs the hub; until then nobody is online.
func (s *Service) SetDevices(d Devices) { s.devices = d }

type deviceState struct {
	mu      sync.Mutex
	touched map[[32]byte]time.Time
}

// recordCopy notes that the calling device has the file (it downloaded or
// sent it). The web app keeps no files, so it never has one.
func (s *Service) recordCopy(ctx context.Context, user, id uuid.UUID) {
	d, ok := reqctx.DeviceOf(ctx)
	if !ok || d.Web {
		return
	}
	if err := s.q.RecordMediaCopy(ctx, database.RecordMediaCopyParams{MediaID: id, UserID: user, DeviceID: d.ID, Now: ts(s.now())}); err != nil {
		s.logger.WarnContext(ctx, "failed to record media copy", "error", err)
		return
	}
	if err := s.q.TrimAppDevices(ctx, database.TrimAppDevicesParams{UserID: user, Keep: MaxAppDevices}); err != nil {
		s.logger.WarnContext(ctx, "failed to trim app devices", "error", err)
	}
}

// Touch marks a device as in use (at most once an hour per device), so
// devices that stop coming lose their records after UnusedDevice.
func (s *Service) Touch(ctx context.Context, user uuid.UUID, d reqctx.Device) {
	if d.Web || d.ID == uuid.Nil {
		return
	}
	var k [32]byte
	copy(k[:16], user[:])
	copy(k[16:], d.ID[:])
	now := s.now()
	s.dev.mu.Lock()
	if s.dev.touched == nil || len(s.dev.touched) > 100_000 {
		s.dev.touched = map[[32]byte]time.Time{}
	}
	last, seen := s.dev.touched[k]
	if seen && now.Sub(last) < touchEvery {
		s.dev.mu.Unlock()
		return
	}
	s.dev.touched[k] = now
	s.dev.mu.Unlock()
	if err := s.q.TouchAppDevice(ctx, database.TouchAppDeviceParams{UserID: user, DeviceID: d.ID, Now: ts(now)}); err != nil {
		s.logger.WarnContext(ctx, "failed to touch app device", "error", err)
	}
}

// Forget handles POST /api/media/forget: this device deleted these files
// from its storage.
func (s *Service) Forget(ctx context.Context, user uuid.UUID, ids []uuid.UUID) error {
	d, ok := reqctx.DeviceOf(ctx)
	if !ok {
		return ErrNoDevice
	}
	if len(ids) > MaxForget {
		return ErrTooManyForget
	}
	if len(ids) == 0 {
		return nil
	}
	return s.q.ForgetMediaCopies(ctx, database.ForgetMediaCopiesParams{UserID: user, DeviceID: d.ID, Ids: ids})
}

// SignedOut forgets every file of the calling device (signing out on it).
func (s *Service) SignedOut(ctx context.Context, user uuid.UUID) {
	d, ok := reqctx.DeviceOf(ctx)
	if !ok {
		return
	}
	if err := s.q.ForgetAppDevice(ctx, database.ForgetAppDeviceParams{UserID: user, DeviceID: d.ID}); err != nil {
		s.logger.WarnContext(ctx, "failed to forget signed-out device", "error", err)
	}
}

// ForgetAllDevices forgets every file record of a user (signed out
// everywhere).
func (s *Service) ForgetAllDevices(ctx context.Context, user uuid.UUID) error {
	return s.q.ForgetAppDevices(ctx, user)
}

// markOnMyDevices fills in OnMyDevices on expired files for the user and
// device of the request (chat history). Without a user it does nothing.
func (s *Service) markOnMyDevices(ctx context.Context, out map[uuid.UUID][]Attachment, restorable map[uuid.UUID]bool) error {
	user, err := reqctx.User(ctx)
	if err != nil {
		return nil
	}
	var ids []uuid.UUID
	for _, list := range out {
		for _, a := range list {
			if a.Expired && restorable[a.ID] {
				ids = append(ids, a.ID)
			}
		}
	}
	has := map[uuid.UUID]bool{}
	if len(ids) > 0 {
		d, _ := reqctx.DeviceOf(ctx) // none: any device counts
		tracked, err := s.q.CopiesOnOtherDevices(ctx, database.CopiesOnOtherDevicesParams{UserID: user, Ids: ids, Device: d.ID})
		if err != nil {
			return err
		}
		old, err := s.q.UntrackedCopies(ctx, database.UntrackedCopiesParams{UserID: pu(user), Ids: ids})
		if err != nil {
			return err
		}
		for _, id := range append(tracked, old...) {
			has[id] = true
		}
	}
	for k, list := range out {
		for i := range list {
			if list[i].Expired {
				v := has[list[i].ID]
				out[k][i].OnMyDevices = &v
			}
		}
	}
	return nil
}

// --- "get it from my other device" ---

type wantedPayload struct {
	MediaID   uuid.UUID `json:"media_id"`
	RequestID uuid.UUID `json:"request_id"`
}

type mediaPayload struct {
	MediaID uuid.UUID `json:"media_id"`
	Reason  string    `json:"reason,omitempty"`
}

type requestPayload struct {
	RequestID uuid.UUID `json:"request_id"`
}

func (s *Service) tell(user, device uuid.UUID, event string, payload any) {
	if s.devices != nil {
		s.devices.SendToDevice(user, device, event, payload)
	}
}

// restorable loads a chat file the user may see and whose copy could come
// from one of their devices: the server copy is gone, the message wasn't
// deleted and the sender still has an account.
func (s *Service) restorable(ctx context.Context, user, id uuid.UUID) (database.Medium, error) {
	m, _, _, err := s.accessAny(ctx, user, id)
	if err != nil {
		return m, err
	}
	if m.ChatType.String != "private" && m.ChatType.String != "public" {
		return m, ErrNotFound
	}
	if m.Withdrawn || !m.OwnerID.Valid {
		return m, ErrNotRestoreable
	}
	return m, nil
}

// RequestCopy handles the MediaRequest event from one of the user's
// devices: it asks their other online devices that have the file to upload
// it again. Answers go to the asking device as events.
func (s *Service) RequestCopy(ctx context.Context, user uuid.UUID, asker reqctx.Device, id uuid.UUID) {
	unavailable := func(reason string) {
		s.tell(user, asker.ID, EvMediaUnavailable, mediaPayload{MediaID: id, Reason: reason})
	}
	m, err := s.restorable(ctx, user, id)
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrDisabled):
		return // not theirs to ask about: say nothing
	case err != nil && !errors.Is(err, ErrNotRestoreable):
		s.logger.WarnContext(ctx, "media request failed", "error", err)
		return
	case err != nil:
		unavailable(ReasonGone)
		return
	}
	now := s.now()
	if !m.DeletedAt.Valid {
		s.tell(user, asker.ID, EvMediaRestored, mediaPayload{MediaID: id}) // still on the server
		return
	}
	if _, err := s.q.LiveRestoredCopy(ctx, database.LiveRestoredCopyParams{UserID: user, MediaID: id, Since: ts(now.Add(-RestoreKeep))}); err == nil {
		s.tell(user, asker.ID, EvMediaRestored, mediaPayload{MediaID: id})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		s.logger.WarnContext(ctx, "media request failed", "error", err)
		return
	}
	// which of the user's devices may have it
	var holders []uuid.UUID
	if m.CopiesTracked {
		if holders, err = s.q.DevicesWithCopy(ctx, database.DevicesWithCopyParams{MediaID: id, UserID: user}); err != nil {
			s.logger.WarnContext(ctx, "media request failed", "error", err)
			return
		}
		holders = slices.DeleteFunc(holders, func(d uuid.UUID) bool { return d == asker.ID })
		if len(holders) == 0 {
			unavailable(ReasonGone)
			return
		}
	}
	var ask []uuid.UUID
	if s.devices != nil {
		for _, o := range s.devices.OnlineDevices(user) {
			if o.Web || o.Device == asker.ID || slices.Contains(ask, o.Device) {
				continue
			}
			if m.CopiesTracked && !slices.Contains(holders, o.Device) {
				continue
			}
			ask = append(ask, o.Device)
		}
	}
	if len(ask) == 0 {
		unavailable(ReasonNoDevice)
		return
	}
	open, err := s.q.OpenMediaRestore(ctx, database.OpenMediaRestoreParams{UserID: user, MediaID: id, Since: ts(now.Add(-RestoreOpen))})
	reqID := open.ID
	switch {
	case err == nil:
		if err := s.q.AskMoreDevices(ctx, database.AskMoreDevicesParams{ID: open.ID, Devices: ask}); err != nil {
			s.logger.WarnContext(ctx, "media request failed", "error", err)
			return
		}
	case errors.Is(err, pgx.ErrNoRows):
		n, err := s.q.RestoresSince(ctx, database.RestoresSinceParams{UserID: user, Since: ts(now.Add(-24 * time.Hour))})
		if err != nil {
			s.logger.WarnContext(ctx, "media request failed", "error", err)
			return
		}
		if n >= MaxRestoresPerDay {
			unavailable(ReasonLimit)
			return
		}
		if reqID, err = uuid.NewV7(); err != nil {
			return
		}
		if err := s.q.CreateMediaRestore(ctx, database.CreateMediaRestoreParams{ID: reqID, MediaID: id, UserID: user, AskerDevice: asker.ID, Asked: ask, Now: ts(now)}); err != nil {
			s.logger.WarnContext(ctx, "media request failed", "error", err)
			return
		}
	default:
		s.logger.WarnContext(ctx, "media request failed", "error", err)
		return
	}
	for _, d := range ask {
		s.tell(user, d, EvMediaWanted, wantedPayload{MediaID: id, RequestID: reqID})
	}
	telemetry.Media(ctx, "restore_request", m.Kind)
}

// CopyMissing handles the MediaMissing event: the asked device doesn't
// have the file any more. Its record goes; when every asked device has
// said so, the asking device hears that nobody can send it.
func (s *Service) CopyMissing(ctx context.Context, user uuid.UUID, dev reqctx.Device, id, reqID uuid.UUID) {
	if err := s.q.ForgetMediaCopies(ctx, database.ForgetMediaCopiesParams{UserID: user, DeviceID: dev.ID, Ids: []uuid.UUID{id}}); err != nil {
		s.logger.WarnContext(ctx, "failed to forget missing copy", "error", err)
	}
	r, err := s.q.MarkRestoreMissing(ctx, database.MarkRestoreMissingParams{ID: reqID, UserID: user, Device: dev.ID})
	if err != nil || r.MediaID != id || r.ClaimedDevice.Valid || r.UploadedAt.Valid || r.DeletedAt.Valid {
		return
	}
	for _, d := range r.Asked {
		if !slices.Contains(r.Missing, d) {
			return // someone may still answer
		}
	}
	reason := ReasonGone
	if left, err := s.q.DevicesWithCopy(ctx, database.DevicesWithCopyParams{MediaID: id, UserID: user}); err == nil &&
		slices.ContainsFunc(left, func(d uuid.UUID) bool { return d != r.AskerDevice }) {
		reason = ReasonNoDevice // another device has it, but it's offline
	}
	s.tell(user, r.AskerDevice, EvMediaUnavailable, mediaPayload{MediaID: id, Reason: reason})
}

func restoreKey(reqID uuid.UUID) string { return "r/" + reqID.String() }

// Restore handles POST /api/media/{id}/restore from a device that was
// asked for the file: the first one gets an upload link, the others hear
// the request is done.
func (s *Service) Restore(ctx context.Context, user, id uuid.UUID) (Upload, error) {
	d, ok := reqctx.DeviceOf(ctx)
	if !ok || d.Web {
		return Upload{}, ErrNoDevice
	}
	m, err := s.restorable(ctx, user, id)
	if errors.Is(err, ErrNotRestoreable) {
		return Upload{}, ErrNoRestore
	}
	if err != nil {
		return Upload{}, err
	}
	now := s.now()
	open, err := s.q.OpenMediaRestore(ctx, database.OpenMediaRestoreParams{UserID: user, MediaID: id, Since: ts(now.Add(-RestoreOpen))})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !slices.Contains(open.Asked, d.ID)) {
		return Upload{}, ErrNoRestore
	}
	if err != nil {
		return Upload{}, err
	}
	if open.ClaimedDevice != pu(d.ID) { // a new upload (not a retry): limits
		if over, err := s.overQuota(ctx, user, m.Size, now); err != nil {
			return Upload{}, err
		} else if over {
			return Upload{}, ErrDailyQuota
		}
		stored, err := s.q.MediaStoredBytes(ctx)
		if err != nil {
			return Upload{}, err
		}
		if stored+m.Size > s.limit*95/100 {
			return Upload{}, ErrStorageFull
		}
	}
	r, err := s.q.ClaimMediaRestore(ctx, database.ClaimMediaRestoreParams{
		Device: d.ID, Now: ts(now), UserID: user, MediaID: id,
		Since: ts(now.Add(-RestoreOpen)), StaleBefore: ts(now.Add(-restoreClaimStale)),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if open.ClaimedDevice.Valid {
			return Upload{}, ErrRestoreTaken
		}
		return Upload{}, ErrNoRestore
	}
	if err != nil {
		return Upload{}, err
	}
	for _, other := range r.Asked {
		if other != d.ID {
			s.tell(user, other, EvMediaRequestDone, requestPayload{RequestID: r.ID})
		}
	}
	u, err := s.store.PresignPut(restoreKey(r.ID), m.ContentType, m.Size, uploadTTL)
	if err != nil {
		return Upload{}, err
	}
	return Upload{ID: id, URL: u, Method: "PUT", ExpiresIn: int(uploadTTL.Seconds()),
		Headers: map[string]string{"Content-Type": m.ContentType, "If-None-Match": "*"}}, nil
}

// Restored handles POST /api/media/{id}/restored: the uploading device
// finished; the asking device can download the copy now.
func (s *Service) Restored(ctx context.Context, user, id uuid.UUID) error {
	d, ok := reqctx.DeviceOf(ctx)
	if !ok || d.Web {
		return ErrNoDevice
	}
	m, err := s.restorable(ctx, user, id)
	if errors.Is(err, ErrNotRestoreable) {
		return ErrNoRestore
	}
	if err != nil {
		return err
	}
	now := s.now()
	open, err := s.q.OpenMediaRestore(ctx, database.OpenMediaRestoreParams{UserID: user, MediaID: id, Since: ts(now.Add(-RestoreOpen))})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && open.ClaimedDevice != pu(d.ID)) {
		return ErrNoRestore
	}
	if err != nil {
		return err
	}
	size, err := s.store.Size(ctx, restoreKey(open.ID))
	if errors.Is(err, ErrNoObject) || (err == nil && size != m.Size) {
		if err == nil { // a different file: it isn't kept
			_ = s.store.Delete(ctx, restoreKey(open.ID))
		}
		return ErrNotUploaded
	}
	if err != nil {
		return err
	}
	r, err := s.q.FinishMediaRestore(ctx, database.FinishMediaRestoreParams{Now: ts(now), UserID: user, MediaID: id, Device: d.ID, Since: ts(now.Add(-RestoreOpen))})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoRestore
	}
	if err != nil {
		return err
	}
	// the sending device still has it
	s.recordCopy(ctx, user, id)
	s.tell(user, r.AskerDevice, EvMediaRestored, mediaPayload{MediaID: id})
	telemetry.Media(ctx, "restore", m.Kind)
	return nil
}

// restoredDownload is a link to the copy restored for the user, if any.
func (s *Service) restoredDownload(ctx context.Context, user uuid.UUID, m database.Medium) (Download, error) {
	if m.Withdrawn || !m.OwnerID.Valid || (m.ChatType.String != "private" && m.ChatType.String != "public") {
		return Download{}, ErrExpired
	}
	r, err := s.q.LiveRestoredCopy(ctx, database.LiveRestoredCopyParams{UserID: user, MediaID: m.ID, Since: ts(s.now().Add(-RestoreKeep))})
	if errors.Is(err, pgx.ErrNoRows) {
		return Download{}, ErrExpired
	}
	if err != nil {
		return Download{}, err
	}
	u, err := s.store.PresignGet(restoreKey(r.ID), m.ContentType, m.FileName.String, downloadTTL)
	if err != nil {
		return Download{}, err
	}
	s.recordCopy(ctx, user, m.ID)
	return Download{URL: u, FileName: m.FileName.String, ContentType: m.ContentType, Size: m.Size, ExpiresIn: int(downloadTTL.Seconds())}, nil
}

// cleanupDevices deletes restored copies after RestoreKeep (and requests
// nobody answered), and records of devices unused for UnusedDevice.
func (s *Service) cleanupDevices(ctx context.Context) {
	now := s.now()
	ids, err := s.q.RestoresToDelete(ctx, database.RestoresToDeleteParams{
		UploadedBefore: ts(now.Add(-RestoreKeep)), CreatedBefore: ts(now.Add(-RestoreOpen)),
	})
	if err != nil {
		s.logger.WarnContext(ctx, "failed to list restored copies", "error", err)
	}
	var done []uuid.UUID
	for _, id := range ids {
		if err := s.store.Delete(ctx, restoreKey(id)); err != nil {
			s.logger.WarnContext(ctx, "failed to delete restored copy", "error", err)
			continue
		}
		done = append(done, id)
	}
	if len(done) > 0 {
		if err := s.q.MarkRestoresDeleted(ctx, database.MarkRestoresDeletedParams{Ids: done, Now: ts(now)}); err != nil {
			s.logger.WarnContext(ctx, "failed to mark restored copies deleted", "error", err)
		}
	}
	if err := s.q.PurgeOldRestores(ctx, ts(now.Add(-30*24*time.Hour))); err != nil {
		s.logger.WarnContext(ctx, "failed to purge old restore requests", "error", err)
	}
	if n, err := s.q.ForgetUnusedAppDevices(ctx, ts(now.Add(-UnusedDevice))); err != nil {
		s.logger.WarnContext(ctx, "failed to forget unused devices", "error", err)
	} else if n > 0 {
		s.logger.InfoContext(ctx, "forgot unused devices", "devices", n)
	}
}
