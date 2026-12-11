package app

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"RyanDev-21.com/Chirpy/internal/media"
	"RyanDev-21.com/Chirpy/internal/platform/reqctx"
	"RyanDev-21.com/Chirpy/internal/ws"
	"github.com/google/uuid"
)

// mediaDevices lets the media service reach a user's devices through the
// websocket hub ("get it from my other device").
type mediaDevices struct{ hub *ws.Hub }

func (d mediaDevices) OnlineDevices(user uuid.UUID) []media.Online {
	list := d.hub.OnlineDevices(user)
	out := make([]media.Online, len(list))
	for i, o := range list {
		out[i] = media.Online{Device: o.ID, Web: o.Web}
	}
	return out
}

func (d mediaDevices) SendToDevice(user, device uuid.UUID, event string, payload any) {
	d.hub.SendToDevice(user, device, ws.Event{Event: event, Payload: payload})
}

// mediaEvents handles the Media* events devices send over the websocket.
type mediaEvents struct{ svc *media.Service }

func (m mediaEvents) HandleMedia(ctx context.Context, user uuid.UUID, device reqctx.Device, event string, payload json.RawMessage) {
	var p struct {
		MediaID   uuid.UUID `json:"media_id"`
		RequestID uuid.UUID `json:"request_id"`
	}
	if json.Unmarshal(payload, &p) != nil || p.MediaID == uuid.Nil {
		return
	}
	switch event {
	case media.EvMediaRequest:
		m.svc.RequestCopy(ctx, user, device, p.MediaID)
	case media.EvMediaMissing:
		if p.RequestID != uuid.Nil && !device.Web {
			m.svc.CopyMissing(ctx, user, device, p.MediaID, p.RequestID)
		}
	}
}

// touchDevice marks the calling device as in use after each authenticated
// request (throttled inside), so unused devices lose their file records.
func (a *App) touchDevice(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		d, ok := reqctx.DeviceOf(r.Context())
		if !ok || d.Web || a.media == nil {
			return
		}
		user, err := reqctx.User(r.Context())
		if err != nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a.media.Touch(ctx, user, d)
		}()
	})
}
