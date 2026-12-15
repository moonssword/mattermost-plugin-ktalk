package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin/plugintest"
	"github.com/stretchr/testify/mock"

	"github.com/moonssword/mattermost-plugin-ktalk/server/talk"
)

const testClient = "com.example.client"

// watchWorld is a server with a fake Talk, a KV store that honours
// compare-and-set, and a record of everything sent to other plugins. The
// plugin API has no posts, statuses or emoji: a call to any of them panics.
type watchWorld struct {
	t *testing.T
	p *Plugin

	lock        sync.Mutex
	kv          map[string][]byte
	rooms       map[string]string // Room name to JSON; a missing room is a 404.
	broken      bool
	conferences string
	details     string
	talkCalls   []string
	sent        chan sentNotification
	answer      int
}

type sentNotification struct {
	path  string
	state map[string]any
}

const (
	ivanOnline  = `{"userInfo":{"key":"k-ivan","firstname":"Иван","surname":"Иванов","email":"ivan@example.com"},"isAnonymous":false}`
	petrOnline  = `{"userInfo":{"key":"k-petr","firstname":"Пётр","surname":"Сидоров","email":"petr@example.org"},"isAnonymous":false}`
	guestOnline = `{"anonymousName":"Гость","anonymousId":"a1","isAnonymous":true}`
)

func roomWith(people ...string) string {
	return fmt.Sprintf(`{"usersOnline":%d,"onlineUsers":[%s]}`, len(people), strings.Join(people, ","))
}

func newWatchWorld(t *testing.T) *watchWorld {
	t.Helper()
	w := &watchWorld{t: t, kv: map[string][]byte{}, rooms: map[string]string{}, conferences: `{"conferences":[]}`, sent: make(chan sentNotification, 50), answer: http.StatusOK}
	talkAPI := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.lock.Lock()
		defer w.lock.Unlock()
		w.talkCalls = append(w.talkCalls, r.Method+" "+r.URL.Path)
		if w.broken {
			http.Error(rw, "down", http.StatusServiceUnavailable)
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/Rooms/"):
			body, ok := w.rooms[strings.TrimPrefix(r.URL.Path, "/api/Rooms/")]
			if !ok {
				http.Error(rw, "no room", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(rw, body)
		case r.URL.Path == "/api/domain/conferencesHistory":
			_, _ = io.WriteString(rw, w.conferences)
		case strings.HasPrefix(r.URL.Path, "/api/ConferencesHistory/v2/"):
			_, _ = io.WriteString(rw, w.details)
		default:
			http.Error(rw, "unknown", http.StatusNotFound)
		}
	}))
	t.Cleanup(talkAPI.Close)

	api := &plugintest.API{}
	api.On("KVGet", mock.Anything).Return(func(key string) []byte {
		w.lock.Lock()
		defer w.lock.Unlock()
		return w.kv[key]
	}, nil)
	api.On("KVSetWithOptions", mock.Anything, mock.Anything, mock.Anything).Return(
		func(key string, value []byte, options model.PluginKVSetOptions) bool {
			w.lock.Lock()
			defer w.lock.Unlock()
			if options.Atomic && string(w.kv[key]) != string(options.OldValue) {
				return false
			}
			w.kv[key] = value
			return true
		}, nil)
	api.On("KVDelete", mock.Anything).Return(func(key string) *model.AppError {
		w.lock.Lock()
		defer w.lock.Unlock()
		delete(w.kv, key)
		return nil
	})
	api.On("GetUserByEmail", "ivan@example.com").Return(&model.User{Id: "u-ivan", Username: "ivanov", Email: "ivan@example.com", EmailVerified: true}, nil)
	// This account has not confirmed the address, so it proves nothing.
	api.On("GetUserByEmail", "petr@example.org").Return(&model.User{Id: "u-petr", Username: "petr", Email: "petr@example.org"}, nil)
	api.On("PluginHTTP", mock.Anything).Return(func(r *http.Request) *http.Response {
		var state map[string]any
		if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
			t.Errorf("notification body: %v", err)
		}
		w.sent <- sentNotification{path: r.Method + " " + r.URL.Path, state: state}
		return &http.Response{StatusCode: w.answer, Body: io.NopCloser(strings.NewReader(""))}
	})
	for _, level := range []string{"LogDebug", "LogWarn", "LogError"} {
		for args := 1; args <= 9; args += 2 {
			api.On(level, repeatAnything(args)...).Maybe()
		}
	}
	cfg := &configuration{SpaceURL: talkAPI.URL, APIKey: "key", RequireVerifiedEmail: true, PluginAPIClients: testClient + ", com.example.second", SetMeetingStatus: true}
	cfg.applyDefaults()
	w.p = &Plugin{config: cfg, debounced: map[string]*time.Timer{}}
	w.p.SetAPI(api)
	w.p.router = w.p.initRouter()
	t.Cleanup(func() { _ = w.p.OnDeactivate() })
	return w
}

func repeatAnything(n int) []any {
	args := make([]any, n)
	for i := range args {
		args[i] = mock.Anything
	}
	return args
}

func (w *watchWorld) setRoom(room, body string) {
	w.lock.Lock()
	defer w.lock.Unlock()
	w.rooms[room] = body
}

// call makes a request as the given plugin; "" is a request from outside.
func (w *watchWorld) call(client, method, path, body string) (int, map[string]any) {
	w.t.Helper()
	r := httptest.NewRequest(method, "/plugin-api/v1"+path, strings.NewReader(body))
	if client != "" {
		r.Header.Set(pluginIDHeader, client)
	}
	rec := httptest.NewRecorder()
	w.p.ServeHTTP(nil, rec, r)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			w.t.Fatalf("%s %s: %q", method, path, rec.Body.String())
		}
	}
	return rec.Code, out
}

func (w *watchWorld) watch(client, room string) {
	w.t.Helper()
	if status, out := w.call(client, "PUT", "/watches/"+room, `{"callback":"/hook"}`); status != http.StatusOK {
		w.t.Fatalf("watch: %d %v", status, out)
	}
}

// refresh reads the room "teamsync" as if the given time had passed since the last look.
func (w *watchWorld) refresh(passed time.Duration) {
	w.t.Helper()
	w.age("teamsync", passed)
	if err := w.p.refreshRoom("teamsync"); err != nil {
		w.t.Fatal(err)
	}
}

// age moves everything the plugin remembers about a room into the past.
func (w *watchWorld) age(room string, by time.Duration) {
	w.t.Helper()
	if _, _, err := w.p.updateRoomState(room, func(s *roomState) bool {
		for _, at := range []*time.Time{&s.UpdatedAt, &s.PolledAt, &s.EmptyAt, &s.ResultsAt, &s.SentAt, s.StartedAt, s.EndedAt} {
			if at != nil {
				*at = at.Add(-by)
			}
		}
		// The start is part of what watchers are told; ageing is not news.
		if s.Sent != "" {
			s.Sent = s.fingerprint()
		}
		return true
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *watchWorld) nextNotification() sentNotification {
	w.t.Helper()
	select {
	case n := <-w.sent:
		return n
	case <-time.After(3 * time.Second):
		w.t.Fatal("no notification")
		return sentNotification{}
	}
}

func (w *watchWorld) noNotification() {
	w.t.Helper()
	select {
	case n := <-w.sent:
		w.t.Fatalf("unexpected notification: %v", n)
	case <-time.After(100 * time.Millisecond):
	}
}

func names(people any) []string {
	out := []string{}
	list, _ := people.([]any)
	for _, item := range list {
		person, _ := item.(map[string]any)
		out = append(out, fmt.Sprintf("%v/%v/%v", person["name"], person["user_id"], person["username"]))
	}
	return out
}

func TestPluginAPIAccess(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	for client, want := range map[string]int{"": 403, "com.example.other": 403, "COM.EXAMPLE.CLIENT": 403, "com.mattermost.server": 403, testClient: 200, "com.example.second": 200} {
		if got, out := w.call(client, "GET", "/rooms/teamsync", ""); got != want {
			t.Errorf("%q: %d %v", client, got, out)
		}
	}
	for _, path := range []string{"/watches/teamsync"} {
		for _, method := range []string{"PUT", "DELETE"} {
			if got, _ := w.call("", method, path, `{"callback":"/hook"}`); got != 403 {
				t.Errorf("%s from outside: %d", method, got)
			}
		}
	}
	// A signed-in user gains nothing, an administrator included.
	r := httptest.NewRequest("GET", "/plugin-api/v1/rooms/teamsync", nil)
	r.Header.Set("Mattermost-User-Id", "admin")
	rec := httptest.NewRecorder()
	w.p.ServeHTTP(nil, rec, r)
	if rec.Code != 403 {
		t.Errorf("user: %d", rec.Code)
	}

	w.p.config.PluginAPIClients = ""
	w.p.config.applyDefaults()
	if got, _ := w.call(testClient, "GET", "/rooms/teamsync", ""); got != 403 {
		t.Errorf("empty list: %d", got)
	}
}

func TestPluginAPIRoom(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith(petrOnline, ivanOnline, guestOnline))
	status, out := w.call(testClient, "GET", "/rooms/teamsync", "")
	if status != 200 || out["status"] != "live" || out["exists"] != true || out["users_online"] != 3.0 || out["room"] != "teamsync" {
		t.Fatalf("%d %v", status, out)
	}
	if out["url"] != w.p.config.spaceURL()+"/teamsync" || out["started_at"] != nil || out["ended_at"] != nil || out["updated_at"] == nil {
		t.Errorf("url or times: %v", out)
	}
	// The unconfirmed address gives a name without an account; the guest is only counted.
	want := []string{"Иван Иванов/u-ivan/ivanov", "Пётр Сидоров//"}
	if got := names(out["online"]); !reflect.DeepEqual(got, want) {
		t.Errorf("online %v", got)
	}
	if got := names(out["attended"]); len(got) != 2 {
		t.Errorf("attended %v", got)
	}
	if text := mustJSON(t, out); strings.Contains(text, "@") || strings.Contains(text, "k-ivan") {
		t.Errorf("address or Talk key in the answer: %s", text)
	}

	// Talk's history knows when the conference began.
	w.conferences = `{"conferences":[{"key":"c1","startTime":"` + time.Now().UTC().Add(-20*time.Minute).Format(time.RFC3339) + `"}]}`
	if _, out := w.call(testClient, "GET", "/rooms/teamsync", ""); out["started_at"] == nil {
		t.Error("start known to Talk is missing")
	}

	w.setRoom("teamsync", roomWith())
	if _, out := w.call(testClient, "GET", "/rooms/teamsync", ""); out["status"] != "idle" || len(names(out["online"])) != 0 || out["online"] == nil {
		t.Errorf("empty room: %v", out)
	}
	if status, out := w.call(testClient, "GET", "/rooms/nosuchroom", ""); status != 200 || out["exists"] != false || out["status"] != "" {
		t.Errorf("missing room: %d %v", status, out)
	}
	for _, room := range []string{"ab", "TeamSync", "team-sync"} {
		if status, out := w.call(testClient, "GET", "/rooms/"+room, ""); status != 400 || out["error"] == "" {
			t.Errorf("%s: %d", room, status)
		}
	}
	w.broken = true
	if status, out := w.call(testClient, "GET", "/rooms/teamsync", ""); status != 502 || out["error"] == nil {
		t.Errorf("Talk down: %d", status)
	}
	w.p.config.APIKey = ""
	if status, _ := w.call(testClient, "GET", "/rooms/teamsync", ""); status != 409 {
		t.Errorf("no key: %d", status)
	}
}

func TestWatchRequests(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	day := 24 * time.Hour
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	for body, want := range map[string]int{
		`{"callback":"/hook"}`:                                  200,
		`{"callback":"/hook","until":""}`:                       200,
		`{"callback":"/hook","until":null}`:                     200,
		`{"callback":"/hook?a=1","until":"` + at(30*day) + `"}`: 200,
		`{"callback":"/hook","until":"` + at(31*day) + `"}`:     400,
		`{"callback":"/hook","until":"` + at(-time.Hour) + `"}`: 400,
		`{"callback":"/hook","until":"tomorrow"}`:               400,
		`{"callback":"hook"}`:                                   400,
		`{"callback":"//evil.example/hook"}`:                    400,
		`{"callback":"https://evil.example/hook"}`:              400,
		`{"callback":""}`:                                       400,
		`{}`:                                                    400,
		`not json`:                                              400,
		`{"callback":"/` + strings.Repeat("a", 600) + `"}`:      400,
	} {
		if got, out := w.call(testClient, "PUT", "/watches/teamsync", body); got != want {
			t.Errorf("%.80s: %d %v", body, got, out)
		}
	}

	w.watch("com.example.second", "teamsync")
	if status, out := w.call(testClient, "PUT", "/watches/teamsync", `{"callback":"/other","until":"`+at(day)+`"}`); status != 200 || out["status"] != "idle" {
		t.Fatalf("renew: %d %v", status, out)
	}
	watches, _ := w.p.loadWatches()
	mine, theirs := watches["teamsync"][testClient], watches["teamsync"]["com.example.second"]
	if mine.Callback != "/other" || time.Until(mine.Until) > day || theirs.Callback != "/hook" || time.Until(theirs.Until) < 6*day {
		t.Fatalf("mine %+v theirs %+v", mine, theirs)
	}

	for range 2 { // Not watching is not an error.
		if status, _ := w.call(testClient, "DELETE", "/watches/teamsync", ""); status != 204 {
			t.Fatalf("delete: %d", status)
		}
	}
	if len(w.p.watchersOf("teamsync")) != 1 {
		t.Fatal("the other plugin lost its watch")
	}
	w.call("com.example.second", "DELETE", "/watches/teamsync", "")
	if _, left := w.kv[keyRoomState+"teamsync"]; left {
		t.Fatal("state of an abandoned room is kept")
	}
}

func TestFailedWatchIsNotKept(t *testing.T) {
	w := newWatchWorld(t)
	w.broken = true
	if status, _ := w.call(testClient, "PUT", "/watches/teamsync", `{"callback":"/hook"}`); status != 502 {
		t.Fatal(status)
	}
	if len(w.p.watchersOf("teamsync")) != 0 {
		t.Fatal("watch kept after a failure")
	}
}

func TestWatchLimit(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("onemore", roomWith())
	later, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	watches := roomWatches{"expired": {testClient: {Callback: "/hook", Until: past}}}
	for i := range watchLimit {
		watches[fmt.Sprintf("room%d", i)] = map[string]roomWatcher{testClient: {Callback: "/hook", Until: later}}
	}
	w.kv[keyWatches], _ = json.Marshal(watches)
	if status, _ := w.call(testClient, "PUT", "/watches/onemore", `{"callback":"/hook"}`); status != 429 {
		t.Errorf("over the limit: %d", status)
	}
	w.setRoom("room7", roomWith())
	if status, _ := w.call(testClient, "PUT", "/watches/room7", `{"callback":"/hook"}`); status != 200 {
		t.Errorf("renewal at the limit: %d", status)
	}
	if status, _ := w.call("com.example.second", "PUT", "/watches/onemore", `{"callback":"/hook"}`); status != 200 {
		t.Errorf("another plugin: %d", status)
	}
}

func TestWatchedRoomLifecycle(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	w.watch(testClient, "teamsync")
	w.refresh(time.Minute)
	w.noNotification() // Nothing has changed since the response.

	w.setRoom("teamsync", roomWith(ivanOnline))
	w.refresh(time.Minute)
	n := w.nextNotification()
	if n.path != "POST /"+testClient+"/hook" || n.state["status"] != "live" || n.state["started_at"] == nil || len(names(n.state["online"])) != 1 {
		t.Fatalf("join: %+v", n)
	}
	w.setRoom("teamsync", roomWith(petrOnline))
	w.refresh(time.Minute)
	if n = w.nextNotification(); len(names(n.state["online"])) != 1 || len(names(n.state["attended"])) != 2 {
		t.Fatalf("one left, one came: %+v", n)
	}
	// A guest is not listed but counts.
	w.setRoom("teamsync", roomWith(petrOnline, guestOnline))
	w.refresh(time.Minute)
	if n = w.nextNotification(); n.state["users_online"] != 2.0 || len(names(n.state["online"])) != 1 {
		t.Fatalf("guest: %+v", n)
	}

	// One empty reading may be a reconnect, and two in a row of the same one.
	w.setRoom("teamsync", roomWith())
	w.refresh(time.Minute)
	if n = w.nextNotification(); n.state["status"] != "live" || n.state["users_online"] != 0.0 {
		t.Fatalf("first empty poll: %+v", n)
	}
	w.refresh(time.Second)
	w.noNotification()
	w.refresh(time.Minute)
	if n = w.nextNotification(); n.state["status"] != "ended" || n.state["ended_at"] == nil || len(names(n.state["attended"])) != 2 {
		t.Fatalf("end: %+v", n)
	}
	if status, out := w.call(testClient, "GET", "/rooms/teamsync", ""); status != 200 || out["status"] != "ended" {
		t.Fatalf("stored state: %v", out)
	}

	ended := n.state
	w.setRoom("teamsync", roomWith(petrOnline))
	w.refresh(time.Hour)
	n = w.nextNotification()
	if n.state["status"] != "live" || n.state["ended_at"] != nil || n.state["started_at"] == ended["started_at"] || len(names(n.state["attended"])) != 1 {
		t.Fatalf("next meeting: %+v", n)
	}
	w.noNotification()
}

func TestRoomDeletedDuringMeeting(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.watch(testClient, "teamsync")
	w.lock.Lock()
	delete(w.rooms, "teamsync")
	w.lock.Unlock()
	w.refresh(time.Minute)
	if n := w.nextNotification(); n.state["status"] != "ended" || n.state["exists"] != false || len(names(n.state["attended"])) != 1 {
		t.Fatalf("%+v", n)
	}
}

// Every call to Talk about a watched room must be a read. Posts, statuses and
// recordings would panic in the fake plugin API or show up here.
func TestWatchingHasNoSideEffects(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.watch(testClient, "teamsync")
	w.age("teamsync", time.Minute)
	w.p.runWatches()
	w.setRoom("teamsync", roomWith())
	for range 3 {
		w.age("teamsync", time.Minute)
		w.p.runWatches()
	}
	w.age("teamsync", 3*time.Minute)
	w.p.runWatches()
	if state, _, _ := w.p.loadRoomState("teamsync"); state.Status != statusEnded {
		t.Fatalf("status %s", state.Status)
	}
	for _, call := range w.talkCalls {
		if !strings.HasPrefix(call, "GET ") || strings.Contains(strings.ToLower(call), "recording") {
			t.Errorf("Talk call %s", call)
		}
	}
	for key := range w.kv {
		if strings.HasPrefix(key, keyMeeting) || strings.HasPrefix(key, keyCustomStatus) || key == keyActive {
			t.Errorf("stored %s", key)
		}
	}
}

func TestPollIntervals(t *testing.T) {
	w := newWatchWorld(t)
	polls := func(room string, passed time.Duration) bool {
		w.age(room, passed)
		w.lock.Lock()
		w.talkCalls = nil
		w.lock.Unlock()
		w.p.runWatches()
		w.lock.Lock()
		defer w.lock.Unlock()
		return len(w.talkCalls) > 0
	}
	w.setRoom("quiet", roomWith())
	w.watch(testClient, "quiet")
	if polls("quiet", time.Minute) || !polls("quiet", watchIdleEvery) {
		t.Error("an idle room is read every five minutes")
	}
	// A failure keeps the last state and waits its turn.
	w.broken = true
	if !polls("quiet", watchIdleEvery) || polls("quiet", time.Minute) {
		t.Error("a failing room is not read at its usual pace")
	}
	if state, _, _ := w.p.loadRoomState("quiet"); state.Status != statusIdle {
		t.Errorf("state lost: %+v", state)
	}
	w.broken = false
	w.call(testClient, "DELETE", "/watches/quiet", "")

	w.setRoom("busy", roomWith(ivanOnline))
	w.watch(testClient, "busy")
	if polls("busy", 10*time.Second) || !polls("busy", watchLiveEvery) {
		t.Error("a live room is read every 30 seconds")
	}
	// The meeting sync reads the rooms of open meetings.
	live := time.Now()
	w.kv[keyMeeting+"m1"], _ = json.Marshal(&Meeting{ID: "m1", RoomName: "busy", Status: statusLive, StartedAt: &live})
	w.kv[keyRoom+"busy"], _ = json.Marshal("m1")
	if polls("busy", watchLiveEvery) {
		t.Error("the room of an open meeting is read twice")
	}
	if !polls("busy", watchMeetingEvery) {
		t.Error("nobody reads the room when the meeting sync is stuck")
	}
}

func TestExpiredWatchIsDroppedSilently(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	w.watch(testClient, "teamsync")
	_ = w.p.updateWatches(func(stored roomWatches) bool {
		stored["teamsync"][testClient] = roomWatcher{Callback: "/hook", Until: time.Now().Add(-time.Second)}
		return true
	})
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.age("teamsync", time.Hour)
	w.p.runWatches()
	w.noNotification()
	if watches, _ := w.p.loadWatches(); len(watches) != 0 {
		t.Fatalf("still stored: %v", watches)
	}
}

func TestPluginWithoutAccessIsNotNotified(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	w.watch(testClient, "teamsync")
	w.watch("com.example.second", "teamsync")
	w.p.config.PluginAPIClients = "com.example.second"
	w.p.config.applyDefaults()
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.refresh(time.Minute)
	if n := w.nextNotification(); n.path != "POST /com.example.second/hook" {
		t.Fatal(n.path)
	}
	w.noNotification()
}

func TestNotificationsAreMerged(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	w.watch(testClient, "teamsync")
	change := func(people ...string) {
		if _, _, err := w.p.updateRoomState("teamsync", func(s *roomState) bool {
			room := &talk.Room{}
			_ = json.Unmarshal([]byte(roomWith(people...)), room)
			return s.apply(roomReading{at: time.Now().UTC(), room: room, people: w.p.onlinePeople(room)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	change(ivanOnline)
	if _, claimed, _, _ := w.p.claimNotification("teamsync", now); !claimed {
		t.Fatal("the first change waits")
	}
	change(ivanOnline, petrOnline)
	if _, claimed, wait, _ := w.p.claimNotification("teamsync", now.Add(2*time.Second)); claimed || wait != 3*time.Second {
		t.Fatalf("claimed %v wait %v", claimed, wait)
	}
	change(ivanOnline, petrOnline, guestOnline)
	state, claimed, _, _ := w.p.claimNotification("teamsync", now.Add(5*time.Second))
	if !claimed || state.UsersOnline != 3 {
		t.Fatalf("merged: %v %+v", claimed, state)
	}
	// Another node, or the poll, finds nothing left to send.
	if _, claimed, wait, _ := w.p.claimNotification("teamsync", now.Add(time.Minute)); claimed || wait > 0 {
		t.Fatal("sent twice")
	}
}

func TestEarlyNotificationIsDeliveredLater(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.watch(testClient, "teamsync")
	w.age("teamsync", time.Minute)
	if _, _, err := w.p.updateRoomState("teamsync", func(s *roomState) bool {
		s.SentAt = time.Now().Add(300*time.Millisecond - notifyEvery)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	w.setRoom("teamsync", roomWith(ivanOnline, petrOnline))
	w.answer = http.StatusInternalServerError // Logged, not retried.
	if err := w.p.refreshRoom("teamsync"); err != nil {
		t.Fatal(err)
	}
	w.noNotification()
	if n := w.nextNotification(); n.state["users_online"] != 2.0 {
		t.Fatalf("%+v", n)
	}
	w.noNotification()
}

func TestWebhookRefreshesWatchedRoom(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	w.watch(testClient, "teamsync")
	w.age("teamsync", time.Minute)
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.p.dispatchEvent(webhookEvent{EventType: "ConferencesStarted", RoomName: "TeamSync", ConferenceKey: "c1"})
	w.p.dispatchEvent(webhookEvent{EventType: "UserConnectedToRoom", RoomName: "teamsync"})
	if n := w.nextNotification(); n.state["status"] != "live" {
		t.Fatalf("%+v", n)
	}
	// The end names only the conference.
	w.age("teamsync", time.Minute)
	w.setRoom("teamsync", roomWith())
	w.p.dispatchEvent(webhookEvent{EventType: "ConferencesFinished", ConferenceKey: "c1"})
	if n := w.nextNotification(); n.state["users_online"] != 0.0 {
		t.Fatalf("%+v", n)
	}
	before := len(w.talkCalls)
	w.p.dispatchEvent(webhookEvent{EventType: "UserConnectedToRoom", RoomName: "elsewhere"})
	if len(w.p.debounced) != 0 || len(w.talkCalls) != before {
		t.Fatal("a room nobody watches was read")
	}
}

func TestResultsReplaceAttended(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith(ivanOnline))
	w.watch(testClient, "teamsync")
	w.setRoom("teamsync", roomWith())
	for range 2 {
		w.refresh(time.Minute)
		w.nextNotification()
	}
	stamp := func(ago time.Duration) string { return time.Now().UTC().Add(-ago).Format(time.RFC3339) }
	// The earlier conference in the same room is somebody else's.
	earlier := `{"key":"c0","startTime":"` + stamp(3*time.Hour) + `","endTime":"` + stamp(2*time.Hour) + `"}`
	w.conferences = `{"conferences":[` + earlier + `]}`
	w.age("teamsync", 10*time.Second)
	w.p.runWatches()
	w.noNotification()
	if state, _, _ := w.p.loadRoomState("teamsync"); state.ResultsDone {
		t.Fatal("stopped asking before the history appeared")
	}
	w.conferences = `{"conferences":[` + earlier + `,{"key":"c1","startTime":"` + stamp(5*time.Minute) + `","endTime":"` + stamp(time.Minute) + `"}]}`
	w.details = `{"key":"c1","artifacts":{"participants":[` + ivanOnline + `,` + petrOnline + `,` + guestOnline + `]}}`
	w.age("teamsync", artifactInterval)
	w.p.runWatches()
	if n := w.nextNotification(); n.state["status"] != "ended" || !reflect.DeepEqual(names(n.state["attended"]), []string{"Иван Иванов/u-ivan/ivanov", "Пётр Сидоров//"}) {
		t.Fatalf("%+v", n)
	}
	calls := strings.Join(w.talkCalls, "\n")
	if strings.Contains(calls, "/v2/c0") {
		t.Error("read another meeting's participants")
	}
}

func TestMeetingSyncFeedsWatchers(t *testing.T) {
	w := newWatchWorld(t)
	w.setRoom("teamsync", roomWith())
	started := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	m := &Meeting{ID: "m1", RoomName: "teamsync", Status: statusLive, StartedAt: &started, UsersOnline: 1}
	w.kv[keyMeeting+"m1"], _ = json.Marshal(m)
	w.kv[keyRoom+"teamsync"], _ = json.Marshal("m1")
	_, out := w.call(testClient, "PUT", "/watches/teamsync", `{"callback":"/hook"}`)
	if out["status"] != "live" || out["started_at"] != started.Format(time.RFC3339) {
		t.Fatalf("the meeting's own record is not used: %v", out)
	}
	// The meeting decides when it is over.
	room := &talk.Room{}
	w.p.observeMeeting(m, room, time.Now().UTC())
	w.p.observeMeeting(m, room, time.Now().UTC().Add(time.Minute))
	w.p.observeMeeting(m, room, time.Now().UTC().Add(2*time.Minute))
	w.noNotification()
	ended := started.Add(time.Hour)
	m.Status, m.EndedAt = statusEnded, &ended
	w.p.observeMeeting(m, room, time.Now().UTC().Add(3*time.Minute))
	if n := w.nextNotification(); n.state["status"] != "ended" || n.state["ended_at"] != ended.Format(time.RFC3339) {
		t.Fatalf("%+v", n)
	}
}

func TestOnlineListIsCapped(t *testing.T) {
	people := make([]roomPerson, 0, 80)
	for i := range 80 {
		people = append(people, roomPerson{Name: fmt.Sprintf("P%02d", 79-i), Key: fmt.Sprint(i)})
	}
	s := &roomState{Room: "teamsync"}
	s.apply(roomReading{at: time.Now(), room: &talk.Room{UsersOnline: 80}, people: people})
	if len(s.Online) != onlineListed || s.Online[0].Name != "P00" || len(s.Attended) != 80 || s.UsersOnline != 80 {
		t.Fatalf("online %d attended %d", len(s.Online), len(s.Attended))
	}
	if s.apply(roomReading{at: time.Now().Add(-time.Minute), room: &talk.Room{}}) {
		t.Fatal("an older reading was accepted")
	}
}
