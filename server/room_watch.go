package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"github.com/moonssword/mattermost-plugin-ktalk/server/talk"
)

const (
	keyWatches   = "watches"
	keyRoomState = "roomstate:"
	keyWatchConf = "wconf:"

	watchDefault = 7 * 24 * time.Hour
	watchMax     = 30 * 24 * time.Hour
	watchLimit   = 500
	watchWorkers = 4
	// watchPass limits one run of the job, for when Talk is slow to fail.
	// Rooms left over are still due on the next run.
	watchPass = 45 * time.Second

	watchLiveEvery = 30 * time.Second
	watchIdleEvery = 5 * time.Minute
	// A room of the plugin's own open meeting is read by the meeting sync. The
	// watch steps in only if that stops.
	watchMeetingEvery = 90 * time.Second
	// The job runs every syncInterval, give or take the time it needs itself.
	watchSlack = 5 * time.Second

	watchEventDelay   = 2 * time.Second
	notifyEvery       = 5 * time.Second
	notifyTimeout     = 10 * time.Second
	watchResultsFor   = time.Hour
	conferenceLookups = 12 * time.Hour
	maxConferences    = 5
)

// roomWatcher is another plugin's request to be told about a room.
type roomWatcher struct {
	Callback string    `json:"callback"`
	Until    time.Time `json:"until"`
}

// roomWatches lists watchers by room and plugin id.
type roomWatches map[string]map[string]roomWatcher

// current returns the watchers of a room whose time has not run out and whose
// plugins still have access.
func (w roomWatches) current(room string, cfg *configuration, now time.Time) map[string]roomWatcher {
	watchers := map[string]roomWatcher{}
	for client, watcher := range w[room] {
		if cfg.allowsPlugin(client) && now.Before(watcher.Until) {
			watchers[client] = watcher
		}
	}
	return watchers
}

// count is how many rooms a plugin watches.
func (w roomWatches) count(client string, now time.Time) int {
	total := 0
	for _, watchers := range w {
		if watcher, ok := watchers[client]; ok && now.Before(watcher.Until) {
			total++
		}
	}
	return total
}

// dropExpired removes watchers whose time has run out and reports whether
// there were any.
func (w roomWatches) dropExpired(now time.Time) bool {
	dropped := false
	for room, watchers := range w {
		for client, watcher := range watchers {
			if !now.Before(watcher.Until) {
				delete(watchers, client)
				dropped = true
			}
		}
		if len(watchers) == 0 {
			delete(w, room)
		}
	}
	return dropped
}

// casUpdate changes a stored value with compare-and-set, so nodes of a cluster
// cannot lose each other's updates. fn gets the zero value for a missing key
// and returns false to leave the store alone.
func casUpdate[T any](p *Plugin, key string, ttl time.Duration, fn func(*T) bool) (*T, bool, error) {
	for range casRetries {
		oldData, appErr := p.API.KVGet(key)
		if appErr != nil {
			return nil, false, fmt.Errorf("kv get %s: %w", key, appErr)
		}
		value := new(T)
		if oldData != nil {
			if err := json.Unmarshal(oldData, value); err != nil {
				return nil, false, fmt.Errorf("kv decode %s: %w", key, err)
			}
		}
		if !fn(value) {
			return value, false, nil
		}
		newData, err := json.Marshal(value)
		if err != nil {
			return nil, false, fmt.Errorf("kv encode %s: %w", key, err)
		}
		options := model.PluginKVSetOptions{Atomic: true, OldValue: oldData, ExpireInSeconds: int64(ttl / time.Second)}
		ok, appErr := p.API.KVSetWithOptions(key, newData, options)
		if appErr != nil {
			return nil, false, fmt.Errorf("kv set %s: %w", key, appErr)
		}
		if ok {
			return value, true, nil
		}
	}
	return nil, false, fmt.Errorf("%s: too many concurrent updates", key)
}

func (p *Plugin) loadWatches() (roomWatches, error) {
	watches := roomWatches{}
	_, err := p.kvGet(keyWatches, &watches)
	return watches, err
}

// updateWatches changes the list of watchers. The lock spares requests of one
// node from racing each other.
func (p *Plugin) updateWatches(fn func(roomWatches) bool) error {
	p.watchLock.Lock()
	defer p.watchLock.Unlock()
	_, _, err := casUpdate(p, keyWatches, 0, func(stored *roomWatches) bool {
		if *stored == nil {
			*stored = roomWatches{}
		}
		return fn(*stored)
	})
	return err
}

func (p *Plugin) loadRoomState(room string) (*roomState, bool, error) {
	var state roomState
	found, err := p.kvGet(keyRoomState+room, &state)
	return &state, found, err
}

func (p *Plugin) updateRoomState(room string, fn func(*roomState) bool) (*roomState, bool, error) {
	return casUpdate(p, keyRoomState+room, watchMax, func(state *roomState) bool {
		state.Room = room
		return fn(state)
	})
}

// watchersOf returns who is watching a room now. Without plugins in the
// settings it costs nothing.
func (p *Plugin) watchersOf(room string) map[string]roomWatcher {
	cfg := p.getConfig()
	if len(cfg.apiClients) == 0 {
		return nil
	}
	watches, err := p.loadWatches()
	if err != nil {
		p.API.LogWarn("Room watches unavailable", "error", err.Error())
		return nil
	}
	return watches.current(room, cfg, time.Now())
}

// meetingIn returns the plugin's own meeting in a room, nil if there is none.
func (p *Plugin) meetingIn(room string) *Meeting {
	m, err := p.getMeetingByIndex(keyRoom + room)
	if err != nil {
		return nil
	}
	return m
}

// --- Reading rooms ---

// roomPeople lists registered Talk users. A Mattermost account is attached
// only when the address may be trusted, as for meeting statuses.
func (p *Plugin) roomPeople(users []*talk.User) []roomPerson {
	people := make([]roomPerson, 0, len(users))
	seen := map[string]bool{}
	for _, info := range users {
		person := roomPerson{Name: info.DisplayName(), Key: info.Key}
		if user := p.mattermostUser(info); user != nil {
			person.UserID, person.Username = user.Id, user.Username
			if person.Name == "" {
				person.Name = user.Username
			}
		}
		if (person.Name == "" && person.Key == "") || seen[person.id()] {
			continue
		}
		seen[person.id()] = true
		people = append(people, person)
	}
	return people
}

func (p *Plugin) onlinePeople(room *talk.Room) []roomPerson {
	users := make([]*talk.User, 0, len(room.OnlineUsers))
	for i := range room.OnlineUsers {
		if online := &room.OnlineUsers[i]; online.UserInfo != nil && !online.IsAnonymous {
			users = append(users, online.UserInfo)
		}
	}
	return p.roomPeople(users)
}

// readRoom asks Talk about a room. It only reads: the room, its meeting and
// its people stay as they are.
func (p *Plugin) readRoom(client *talk.Client, room string, known *roomState) (roomReading, error) {
	reading := roomReading{at: time.Now().UTC(), meeting: p.meetingIn(room)}
	ctx, cancel := apiContext()
	defer cancel()
	answer, err := client.GetRoom(ctx, room)
	if talk.IsNotFound(err) {
		return reading, nil
	}
	if err != nil {
		return reading, err
	}
	reading.room = answer
	if answer.UsersOnline == 0 {
		return reading, nil
	}
	reading.people = p.onlinePeople(answer)
	meetingLive := reading.meeting != nil && reading.meeting.Status == statusLive && reading.meeting.StartedAt != nil
	if known.Status != statusLive && !meetingLive {
		reading.startedAt = p.conferenceStart(ctx, client, room, reading.at)
	}
	return reading, nil
}

// conferenceStart finds when the conference going on in a room began. The room
// itself does not tell, and it may have been found minutes after the start.
func (p *Plugin) conferenceStart(ctx context.Context, client *talk.Client, room string, now time.Time) time.Time {
	conferences, err := client.ListRoomConferences(ctx, room, now.Add(-conferenceLookups))
	if err != nil {
		p.API.LogDebug("Room watch: conference start unavailable", "room", room, "error", err.Error())
		return time.Time{}
	}
	var latest talk.ConferenceInfo
	for _, conference := range conferences {
		if conference.StartTime.After(latest.StartTime) {
			latest = conference
		}
	}
	if latest.EndTime != nil {
		return time.Time{}
	}
	return latest.StartTime.UTC()
}

// firstState describes a room nobody has watched yet, picking up the plugin's
// own meeting there if it is already over.
func (p *Plugin) firstState(client *talk.Client, room string) (*roomState, error) {
	state := &roomState{Room: room}
	reading, err := p.readRoom(client, room, state)
	if err != nil {
		return nil, err
	}
	if m := reading.meeting; m != nil && m.StartedAt != nil && !m.Expired {
		switch {
		case m.Status == statusEnded && m.EndedAt != nil:
			state.Status, state.StartedAt, state.EndedAt = statusEnded, m.StartedAt, m.EndedAt
			state.Attended, state.ResultsDone = p.conferenceParticipants(client, state)
			if len(state.Attended) == 0 && m.Results != nil {
				// The card keeps names only.
				for _, name := range m.Results.Attended {
					state.Attended = append(state.Attended, roomPerson{Name: name})
				}
			}
		case m.Status == statusLive:
			state.Status, state.StartedAt = statusLive, m.StartedAt
		}
	}
	state.apply(reading)
	return state, nil
}

// refreshRoom reads a watched room and tells its watchers about changes.
func (p *Plugin) refreshRoom(room string) error {
	client := p.client()
	if client == nil {
		return errNotConfigured
	}
	known, _, err := p.loadRoomState(room)
	if err != nil {
		return err
	}
	reading, readErr := p.readRoom(client, room, known)
	state, _, err := p.updateRoomState(room, func(state *roomState) bool {
		if readErr != nil {
			// The last known state stays, and the room waits its turn again.
			state.PolledAt = reading.at
			return true
		}
		return state.apply(reading)
	})
	if readErr != nil {
		p.noteAPIError(readErr)
		return readErr
	}
	if err != nil {
		return err
	}
	if state.Sent != state.fingerprint() {
		p.notifyWatchers(room)
	}
	return nil
}

// observeMeeting hands a reading made by the meeting sync to the watchers of
// that room, so the room is not read twice. room is nil if Talk has none.
func (p *Plugin) observeMeeting(m *Meeting, room *talk.Room, at time.Time) {
	if len(p.watchersOf(m.RoomName)) == 0 {
		return
	}
	reading := roomReading{at: at, room: room, meeting: m}
	if room != nil && room.UsersOnline > 0 {
		reading.people = p.onlinePeople(room)
	}
	state, _, err := p.updateRoomState(m.RoomName, func(state *roomState) bool { return state.apply(reading) })
	if err != nil {
		p.API.LogWarn("Room watch: update failed", "room", m.RoomName, "error", err.Error())
		return
	}
	if state.Sent != state.fingerprint() {
		p.notifyWatchers(m.RoomName)
	}
}

// watchEvent refreshes a watched room after a webhook event. The room need not
// belong to a meeting of the plugin.
func (p *Plugin) watchEvent(event webhookEvent) {
	if len(p.getConfig().apiClients) == 0 {
		return
	}
	room := strings.ToLower(event.RoomName)
	kind := strings.ToLower(event.EventType)
	switch kind {
	case "conferencesstarted", "userconnectedtoroom", "userdisconnectedfromroom":
	case "conferencesfinished":
		// This event names only the conference.
		if room == "" {
			if _, err := p.kvGet(keyWatchConf+event.ConferenceKey, &room); err != nil {
				p.API.LogDebug("Room watch: conference index unavailable", "error", err.Error())
			}
		}
	default:
		return
	}
	if room == "" || len(p.watchersOf(room)) == 0 {
		return
	}
	if kind == "conferencesstarted" && event.ConferenceKey != "" {
		if err := p.kvSet(keyWatchConf+event.ConferenceKey, room, watchDefault); err != nil {
			p.API.LogDebug("Room watch: conference index failed", "error", err.Error())
		}
	}
	if m := p.meetingIn(room); m != nil && m.isPolled(time.Now()) {
		return // The meeting sync reads the room for this event.
	}
	p.after("refresh:"+room, watchEventDelay, func() {
		if err := p.refreshRoom(room); err != nil {
			p.API.LogDebug("Room watch: room unavailable", "room", room, "error", err.Error())
		}
	})
}

// after runs fn once after a pause; calls made meanwhile with the same key
// join it. Per node, which is enough: what fn does is safe to repeat.
func (p *Plugin) after(key string, pause time.Duration, fn func()) {
	p.debounceLock.Lock()
	defer p.debounceLock.Unlock()
	if p.debounced == nil || p.debounced[key] != nil {
		return
	}
	p.debounced[key] = time.AfterFunc(pause, func() {
		p.debounceLock.Lock()
		delete(p.debounced, key)
		p.debounceLock.Unlock()
		fn()
	})
}

// --- The scheduled job ---

// nextPoll is when a room is due to be read again.
func (s *roomState) nextPoll(m *Meeting, now time.Time) time.Time {
	every := watchIdleEvery
	if s.Status == statusLive {
		every = watchLiveEvery
	}
	if m != nil && m.isPolled(now) {
		every = watchMeetingEvery
	}
	return s.PolledAt.Add(every - watchSlack)
}

// wantsResults reports that a finished meeting may still get its list of
// participants from Talk, which appears some minutes after the end.
func (s *roomState) wantsResults(now time.Time) bool {
	return s.Status == statusEnded && !s.ResultsDone && s.StartedAt != nil && s.EndedAt != nil &&
		now.Sub(*s.EndedAt) < watchResultsFor && now.Sub(s.ResultsAt) >= artifactInterval
}

// runWatches polls watched rooms. It is a cluster job of its own, so many
// rooms cannot hold up the meeting sync.
func (p *Plugin) runWatches() {
	cfg := p.getConfig()
	client := p.client()
	if len(cfg.apiClients) == 0 || client == nil {
		return
	}
	now := time.Now().UTC()
	watches, err := p.loadWatches()
	if err != nil {
		p.API.LogWarn("Room watches unavailable", "error", err.Error())
		return
	}
	if watches.dropExpired(now) {
		if err := p.updateWatches(func(stored roomWatches) bool { return stored.dropExpired(now) }); err != nil {
			p.API.LogWarn("Failed to drop expired room watches", "error", err.Error())
		}
	}

	rooms := make(chan string)
	var workers sync.WaitGroup
	var failures sync.Map
	for range watchWorkers {
		workers.Go(func() {
			for room := range rooms {
				if err := p.pollRoom(client, room, now); err != nil {
					failures.Store(room, err.Error())
				}
			}
		})
	}
	for room := range watches {
		if time.Since(now) > watchPass {
			break
		}
		if len(watches.current(room, cfg, now)) > 0 {
			rooms <- room
		}
	}
	close(rooms)
	workers.Wait()

	// One line for all rooms: if Talk is down, every one of them fails.
	failed, example := 0, ""
	failures.Range(func(_, message any) bool {
		failed++
		example, _ = message.(string)
		return true
	})
	if failed > 0 {
		p.API.LogWarn("Room watch: rooms unavailable", "count", failed, "error", example)
	}
}

func (p *Plugin) pollRoom(client *talk.Client, room string, now time.Time) error {
	state, _, err := p.loadRoomState(room)
	if err != nil {
		return err
	}
	if !now.Before(state.nextPoll(p.meetingIn(room), now)) {
		return p.refreshRoom(room)
	}
	if state.wantsResults(now) {
		p.collectAttended(client, state, now)
		return nil
	}
	if state.Sent != state.fingerprint() {
		// The node that was about to tell the watchers has stopped.
		p.notifyWatchers(room)
	}
	return nil
}

// collectAttended replaces the people the plugin saw with those Talk recorded:
// someone may have come and gone between two polls.
func (p *Plugin) collectAttended(client *talk.Client, ended *roomState, now time.Time) {
	users, done := p.conferenceParticipants(client, ended)
	state, _, err := p.updateRoomState(ended.Room, func(state *roomState) bool {
		if state.Status != statusEnded || state.StartedAt == nil || !state.StartedAt.Equal(*ended.StartedAt) {
			return false // Another meeting has begun.
		}
		state.ResultsAt, state.ResultsDone = now, done
		if len(users) > 0 {
			state.Attended = users
		}
		return true
	})
	if err != nil {
		p.API.LogWarn("Room watch: failed to save participants", "room", ended.Room, "error", err.Error())
		return
	}
	if state.Sent != state.fingerprint() {
		p.notifyWatchers(ended.Room)
	}
}

// conferenceParticipants reads who took part in the conferences of a finished
// meeting. done means there is no point in asking again.
func (p *Plugin) conferenceParticipants(client *talk.Client, ended *roomState) (people []roomPerson, done bool) {
	ctx, cancel := apiContext()
	defer cancel()
	failed := func(err error) ([]roomPerson, bool) {
		p.noteAPIError(err)
		p.API.LogDebug("Room watch: participants unavailable", "room", ended.Room, "error", err.Error())
		return nil, talk.IsStatus(err, http.StatusForbidden) // The key has no reporting scope.
	}
	conferences, err := client.ListRoomConferences(ctx, ended.Room, ended.StartedAt.Add(-conferenceLookups))
	if err != nil {
		return failed(err)
	}
	// A short break in the middle splits one meeting into two conferences.
	var users []*talk.User
	found := 0
	for _, conference := range conferences {
		if conference.StartTime.After(*ended.EndedAt) || (conference.EndTime != nil && conference.EndTime.Before(*ended.StartedAt)) {
			continue
		}
		if found++; found > maxConferences {
			break
		}
		details, err := client.GetConference(ctx, conference.Key)
		if err != nil {
			return failed(err)
		}
		if details.Artifacts == nil {
			return nil, false
		}
		for i := range details.Artifacts.Participants {
			if ref := &details.Artifacts.Participants[i]; ref.UserInfo != nil && !ref.IsAnonymous {
				users = append(users, ref.UserInfo)
			}
		}
	}
	return p.roomPeople(users), found > 0
}

// --- Notifications ---

// claimNotification decides whether the state of a room is to be sent now. The
// claim is stored, so in a cluster one node sends it. A positive wait means it
// is too early: changes made until then go out together.
func (p *Plugin) claimNotification(room string, now time.Time) (state *roomState, claimed bool, wait time.Duration, err error) {
	state, claimed, err = p.updateRoomState(room, func(state *roomState) bool {
		wait = 0
		current := state.fingerprint()
		if state.UpdatedAt.IsZero() || state.Sent == current {
			return false
		}
		if wait = state.SentAt.Add(notifyEvery).Sub(now); wait > 0 {
			return false
		}
		state.Sent, state.SentAt = current, now
		return true
	})
	return state, claimed, wait, err
}

// notifyWatchers sends the state of a room to everyone watching it.
func (p *Plugin) notifyWatchers(room string) {
	state, claimed, wait, err := p.claimNotification(room, time.Now().UTC())
	if err != nil {
		p.API.LogWarn("Room watch: notification not sent", "room", room, "error", err.Error())
		return
	}
	if wait > 0 {
		p.after("notify:"+room, wait, func() { p.notifyWatchers(room) })
		return
	}
	if !claimed {
		return
	}
	body, err := json.Marshal(state.view(p.getConfig()))
	if err != nil {
		p.API.LogWarn("Room watch: notification not sent", "room", room, "error", err.Error())
		return
	}
	for client, watcher := range p.watchersOf(room) {
		go p.deliver(client, watcher.Callback, room, body)
	}
}

// deliver posts a state to another plugin. A failure is not retried: the next
// change brings the full state again. Servers before 12.0 cannot interrupt a
// plugin that does not answer, so at most one request per watch is under way.
func (p *Plugin) deliver(client, callback, room string, body []byte) {
	slot := client + "/" + room
	if _, busy := p.delivering.LoadOrStore(slot, true); busy {
		p.API.LogDebug("Room watch: previous notification still unanswered", "plugin", client, "room", room)
		return
	}
	defer p.delivering.Delete(slot)

	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/"+client+callback, bytes.NewReader(body))
	if err != nil {
		p.API.LogDebug("Room watch: bad callback", "plugin", client, "room", room, "error", err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp := p.API.PluginHTTP(req)
	if resp == nil {
		p.API.LogDebug("Room watch: no answer to notification", "plugin", client, "room", room)
		return
	}
	if resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyBytes))
		_ = resp.Body.Close()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.API.LogDebug("Room watch: notification refused", "plugin", client, "room", room, "status", resp.StatusCode)
	}
}
