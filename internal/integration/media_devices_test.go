//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// doDev is do with the app install's device id (and "web" for the web app).
func (e *env) doDev(method, path, token, device string, web bool, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Chirpy-Device", device)
	if web {
		req.Header.Set("X-Chirpy-Device-Type", "web")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: raw, header: res.Header}
}

func (e *env) dialDev(token, device string) *websocket.Conn {
	e.t.Helper()
	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/api/chats/ws"
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer " + token}, "X-Chirpy-Device": {device}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	time.Sleep(50 * time.Millisecond)
	return conn
}

// waitEvent reads until an event with this name arrives (skipping others).
func waitEvent(t *testing.T, conn *websocket.Conn, name string) json.RawMessage {
	t.Helper()
	for range 50 {
		if ev := readEvent(t, conn); ev.Event == name {
			return ev.Payload
		}
	}
	t.Fatalf("no %s event", name)
	return nil
}

// noEvent checks that nothing named name arrives within a short while.
func noEvent(t *testing.T, conn *websocket.Conn, name string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if bytes.Contains(frame, []byte(`"`+name+`"`)) {
			t.Fatalf("unexpected %s: %s", name, frame)
		}
	}
}

func send(t *testing.T, conn *websocket.Conn, event string, payload any) {
	t.Helper()
	if err := conn.WriteJSON(map[string]any{"event": event, "payload": payload}); err != nil {
		t.Fatal(err)
	}
}

type devPage struct {
	MsgList []struct {
		Media []struct {
			ID          string `json:"id"`
			Expired     bool   `json:"expired"`
			OnMyDevices *bool  `json:"on_my_devices"`
		} `json:"media"`
	} `json:"msgList"`
}

func TestFilesOnOtherDevices(t *testing.T) {
	e := newEnv(t)
	alice, bob, mallory := e.signup("alice"), e.signup("bobby"), e.signup("mallory")
	e.befriend(alice, bob)
	phone, phone2, tablet, alicePhone, aliceTablet := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()

	// alice sends from her phone; bob downloads on two phones
	sendFile := func(body []byte, downloaders ...string) string {
		t.Helper()
		id := e.uploadFile(alice, "image", "image/jpeg", body)
		e.expect(e.doDev("POST", "/api/chats/message", alice.Token, alicePhone, false, map[string]any{"to_id": bob.ID, "type": "private", "media": []string{id}}), 200)
		for _, d := range downloaders {
			e.expect(e.doDev("GET", "/api/media/"+id, bob.Token, d, false, nil), 200)
		}
		return id
	}
	expire := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			if _, err := e.db.Exec(`UPDATE media SET expires_at = NOW() - interval '1 minute' WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.app.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	onMine := func(u, other user, device string, id string) *bool {
		t.Helper()
		var page devPage
		e.expect(e.doDev("GET", "/api/chat/"+other.ID+"/messages", u.Token, device, false, nil), 200).json(t, &page)
		for _, m := range page.MsgList {
			for _, a := range m.Media {
				if a.ID == id {
					if !a.Expired {
						t.Fatalf("%s not expired", id)
					}
					return a.OnMyDevices
				}
			}
		}
		t.Fatalf("%s not in history", id)
		return nil
	}
	want := func(name string, got *bool, v bool) {
		t.Helper()
		if got == nil || *got != v {
			t.Fatalf("%s: on_my_devices = %v, want %v", name, got, v)
		}
	}

	photo := bytes.Repeat([]byte{0xFF, 0xD8, 0xFF}, 200)
	id := sendFile(photo, phone, phone2)
	gone := sendFile([]byte("downloaded on the phone, deleted later"), phone)
	offline := sendFile([]byte("phone is off"), phone)
	never := sendFile([]byte("bob never downloaded this"))
	expire(id, gone, offline, never)

	// --- which message to show ---
	want("tablet, downloaded on phones", onMine(bob, alice, tablet, id), true)
	want("never downloaded", onMine(bob, alice, tablet, never), false)
	want("the only phone with it asks", onMine(bob, alice, phone, gone), false)
	want("sender's other device", onMine(alice, bob, aliceTablet, id), true)
	want("sender's own sending device", onMine(alice, bob, alicePhone, never), false)

	// --- get it from my other device ---
	tabConn, phoneConn, phone2Conn := e.dialDev(bob.Token, tablet), e.dialDev(bob.Token, phone), e.dialDev(bob.Token, phone2)
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": id})
	var wanted struct {
		MediaID   string `json:"media_id"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(waitEvent(t, phoneConn, "MediaWanted"), &wanted); err != nil || wanted.MediaID != id || wanted.RequestID == "" {
		t.Fatalf("wanted %+v %v", wanted, err)
	}
	waitEvent(t, phone2Conn, "MediaWanted")

	// strangers, the sender and the web app can't answer; the tablet itself wasn't asked
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", mallory.Token, phone, false, nil), 404)
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", alice.Token, alicePhone, false, nil), 404)
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", bob.Token, tablet, false, nil), 404)
	e.expect(e.do("POST", "/api/media/"+id+"/restore", bob.Token, nil), 400) // no device header
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", bob.Token, uuid.NewString(), true, nil), 400)

	// the first phone wins, the second hears it's done and gets 409
	var up upload
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", bob.Token, phone, false, nil), 200).json(t, &up)
	var done struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(waitEvent(t, phone2Conn, "MediaRequestDone"), &done)
	if done.RequestID != wanted.RequestID {
		t.Fatalf("done %+v", done)
	}
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", bob.Token, phone2, false, nil), 409)

	// "restored" before uploading is refused
	e.expect(e.doDev("POST", "/api/media/"+id+"/restored", bob.Token, phone, false, nil), 400)
	req, _ := http.NewRequest("PUT", up.URL, bytes.NewReader(photo))
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("upload %v %v", err, res)
	}
	res.Body.Close()
	e.expect(e.doDev("POST", "/api/media/"+id+"/restored", bob.Token, phone2, false, nil), 404) // not the claimer
	e.expect(e.doDev("POST", "/api/media/"+id+"/restored", bob.Token, phone, false, nil), 204)
	var restored struct {
		MediaID string `json:"media_id"`
	}
	_ = json.Unmarshal(waitEvent(t, tabConn, "MediaRestored"), &restored)
	if restored.MediaID != id {
		t.Fatalf("restored %+v", restored)
	}

	// the tablet downloads it; the copy is only for bob's devices
	var dl struct {
		URL string `json:"url"`
	}
	e.expect(e.doDev("GET", "/api/media/"+id, bob.Token, tablet, false, nil), 200).json(t, &dl)
	res, err = http.Get(dl.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(got, photo) {
		t.Fatal("restored bytes differ")
	}
	e.expect(e.doDev("GET", "/api/media/"+id, alice.Token, aliceTablet, false, nil), 410)
	e.expect(e.do("GET", "/api/media/"+id, mallory.Token, nil), 404)
	// asking again: it's already there
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": id})
	waitEvent(t, tabConn, "MediaRestored")

	// --- the phone doesn't have it any more ---
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": gone})
	_ = json.Unmarshal(waitEvent(t, phoneConn, "MediaWanted"), &wanted)
	noEvent(t, phone2Conn, "MediaWanted") // phone2 never had it
	send(t, phoneConn, "MediaMissing", map[string]string{"media_id": gone, "request_id": wanted.RequestID})
	var unavailable struct {
		MediaID string `json:"media_id"`
		Reason  string `json:"reason"`
	}
	_ = json.Unmarshal(waitEvent(t, tabConn, "MediaUnavailable"), &unavailable)
	if unavailable.MediaID != gone || unavailable.Reason != "gone" {
		t.Fatalf("unavailable %+v", unavailable)
	}
	want("after MediaMissing", onMine(bob, alice, tablet, gone), false)

	// never downloaded anywhere: gone straight away
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": never})
	_ = json.Unmarshal(waitEvent(t, tabConn, "MediaUnavailable"), &unavailable)
	if unavailable.Reason != "gone" {
		t.Fatalf("never: %+v", unavailable)
	}

	// --- the phone that has it is offline ---
	_ = phoneConn.Close()
	time.Sleep(100 * time.Millisecond)
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": offline})
	_ = json.Unmarshal(waitEvent(t, tabConn, "MediaUnavailable"), &unavailable)
	if unavailable.MediaID != offline || unavailable.Reason != "no_device_online" {
		t.Fatalf("offline: %+v", unavailable)
	}

	// --- deleted on the phone (storage screen) ---
	want("before forget", onMine(bob, alice, tablet, offline), true)
	e.expect(e.do("POST", "/api/media/forget", bob.Token, map[string]any{"ids": []string{offline}}), 400) // which device?
	e.expect(e.doDev("POST", "/api/media/forget", bob.Token, phone, false, map[string]any{"ids": []string{offline}}), 204)
	want("after forget", onMine(bob, alice, tablet, offline), false)

	// --- the web app keeps no files ---
	web := uuid.NewString()
	fresh := sendFile([]byte("seen on the web"))
	e.expect(e.doDev("GET", "/api/media/"+fresh, bob.Token, web, true, nil), 200)
	e.now(`SELECT count(*)::text FROM media_copies WHERE device_id = $1`, "0", web)

	// --- uninstalled: the push token dies, the device's records go ---
	_ = tabConn.Close() // pushes only go to people who are offline
	_ = phone2Conn.Close()
	time.Sleep(100 * time.Millisecond)
	e.expect(e.doDev("POST", "/api/devices", bob.Token, phone2, false, map[string]string{"token": "tok-phone2"}), 204)
	e.now(`SELECT count(*)::text FROM media_copies WHERE device_id = $1`, "1", phone2)
	e.push.mu.Lock()
	e.push.dead["tok-phone2"] = true
	e.push.mu.Unlock()
	e.expect(e.doDev("POST", "/api/chats/message", alice.Token, alicePhone, false, map[string]any{"to_id": bob.ID, "type": "private", "msg": "hi"}), 200)
	e.eventually(`SELECT count(*)::text FROM app_devices WHERE device_id = $1`, "0", phone2)
	want("phone2 uninstalled, the phone still has it", onMine(bob, alice, tablet, id), true)

	// --- signing out on a device forgets it ---
	e.now(`SELECT count(*)::text FROM app_devices WHERE device_id = $1`, "1", phone)
	e.expect(e.doDev("POST", "/api/revoke", bob.RefreshToken, phone, false, nil), 204)
	e.now(`SELECT count(*)::text FROM app_devices WHERE device_id = $1`, "0", phone)
	want("every other device gone", onMine(bob, alice, tablet, id), false)
	e.expect(e.doDev("POST", "/api/revoke", "not-a-token", phone, false, nil), 204) // as before

	// --- a deleted message's file is never restored ---
	var sent struct {
		MsgID string `json:"msg_id"`
	}
	del := e.uploadFile(alice, "image", "image/jpeg", []byte("regret"))
	e.expect(e.doDev("POST", "/api/chats/message", alice.Token, alicePhone, false, map[string]any{"to_id": bob.ID, "type": "private", "media": []string{del}}), 200).json(t, &sent)
	e.now(`SELECT count(*)::text FROM media_copies WHERE media_id = $1`, "1", del) // alice's phone
	e.expect(e.do("DELETE", "/api/chat/messages/"+sent.MsgID, alice.Token, nil), 204)
	e.now(`SELECT count(*)::text FROM media_copies WHERE media_id = $1`, "0", del)
	e.now(`SELECT withdrawn::text FROM media WHERE id = $1`, "true", del)

	// --- the restored copy goes after a day ---
	if _, err := e.db.Exec(`UPDATE media_restores SET uploaded_at = uploaded_at - interval '25 hours' WHERE media_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.r2.hasKey("r/" + wanted.RequestID) {
		t.Fatal("restored copy kept")
	}
	e.expect(e.doDev("GET", "/api/media/"+id, bob.Token, tablet, false, nil), 410)
}

// TestFilesFromBeforeDeviceRecords: files sent before device records
// existed fall back to "you sent or downloaded it".
func TestFilesFromBeforeDeviceRecords(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.signup("alice"), e.signup("bobby")
	e.befriend(alice, bob)
	id := e.uploadFile(alice, "image", "image/jpeg", []byte("old"))
	e.expect(e.do("POST", "/api/chats/message", alice.Token, map[string]any{"to_id": bob.ID, "type": "private", "media": []string{id}}), 200)
	e.expect(e.do("GET", "/api/media/"+id, bob.Token, nil), 200)
	if _, err := e.db.Exec(`UPDATE media SET copies_tracked = false, expires_at = NOW() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	var page devPage
	e.expect(e.doDev("GET", "/api/chat/"+alice.ID+"/messages", bob.Token, uuid.NewString(), false, nil), 200).json(t, &page)
	if v := page.MsgList[0].Media[0].OnMyDevices; v == nil || !*v {
		t.Fatalf("old downloaded file: %v", v)
	}
	// any online device of bob's may be asked
	tablet, phone := uuid.NewString(), uuid.NewString()
	tabConn, phoneConn := e.dialDev(bob.Token, tablet), e.dialDev(bob.Token, phone)
	send(t, tabConn, "MediaRequest", map[string]string{"media_id": id})
	waitEvent(t, phoneConn, "MediaWanted")

	// a restored copy counts towards the daily upload limit (300 MB)
	if _, err := e.db.Exec(`INSERT INTO media (id, owner_id, kind, content_type, size, created_at, expires_at, last_access_at)
		VALUES (gen_random_uuid(), $1, 'video', 'video/mp4', 300 * 1024 * 1024, NOW(), NOW() + interval '1 day', NOW())`, bob.ID); err != nil {
		t.Fatal(err)
	}
	e.expect(e.doDev("POST", "/api/media/"+id+"/restore", bob.Token, phone, false, nil), 429)
}
