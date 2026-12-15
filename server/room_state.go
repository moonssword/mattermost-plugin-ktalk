package main

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moonssword/mattermost-plugin-ktalk/server/talk"
)

const (
	// statusIdle is a room that exists and has no meeting. Live and ended are
	// shared with meetings.
	statusIdle = "idle"

	onlineListed = 50
	// emptyPollGap keeps two readings of the same reconnect, one caused by a
	// webhook and one by the poll, from counting as two empty polls.
	emptyPollGap = 10 * time.Second
)

// roomPerson is a registered Talk user seen in a room. Key stays on the server.
type roomPerson struct {
	Name     string `json:"name"`
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Key      string `json:"key,omitempty"`
}

// id tells people apart within one room.
func (r roomPerson) id() string {
	switch {
	case r.Key != "":
		return "k:" + r.Key
	case r.UserID != "":
		return "u:" + r.UserID
	}
	return "n:" + r.Name
}

// roomState is what the plugin knows about a room another plugin asked about.
// It is kept apart from meetings, so watching a room changes nothing in it.
type roomState struct {
	Room        string       `json:"room"`
	Exists      bool         `json:"exists"`
	Status      string       `json:"status"`
	StartedAt   *time.Time   `json:"started_at,omitempty"`
	EndedAt     *time.Time   `json:"ended_at,omitempty"`
	UsersOnline int          `json:"users_online"`
	Online      []roomPerson `json:"online,omitempty"`
	Attended    []roomPerson `json:"attended,omitempty"`
	UpdatedAt   time.Time    `json:"updated_at"`

	EmptyPolls  int       `json:"empty_polls,omitempty"`
	EmptyAt     time.Time `json:"empty_at"`
	PolledAt    time.Time `json:"polled_at"`
	ResultsAt   time.Time `json:"results_at"`
	ResultsDone bool      `json:"results_done,omitempty"`

	// Sent is the fingerprint of the state watchers already have.
	Sent   string    `json:"sent,omitempty"`
	SentAt time.Time `json:"sent_at"`
}

// roomReading is one answer of Talk about a room.
type roomReading struct {
	at time.Time
	// room is nil when Talk has no such room.
	room   *talk.Room
	people []roomPerson
	// meeting is the plugin's own meeting in the room, if any.
	meeting *Meeting
	// startedAt is when the conference began, if Talk told.
	startedAt time.Time
}

// apply moves the state through its statuses by the rules of applyRoomState.
// It is pure, so it can be tested without a server. A reading older than the
// state is dropped: the poll and a webhook may overtake each other.
func (s *roomState) apply(r roomReading) bool {
	if r.at.Before(s.UpdatedAt) {
		return false
	}
	s.UpdatedAt, s.PolledAt = r.at, r.at
	s.Exists = r.room != nil
	if r.room == nil {
		// A meeting seen here keeps its record: without this its end would
		// be lost if the room is deleted together with it.
		s.UsersOnline, s.Online = 0, nil
		switch s.Status {
		case statusLive:
			s.finish(r.at)
		case statusEnded:
		default:
			s.Status = ""
		}
		return true
	}
	if s.Status == "" {
		s.Status = statusIdle
	}
	s.UsersOnline = r.room.UsersOnline
	if s.UsersOnline > 0 {
		s.EmptyPolls = 0
		if s.Status != statusLive {
			s.begin(r)
		}
		s.Online = listOnline(r.people)
		s.Attended = mergePeople(s.Attended, r.people)
		return true
	}

	s.Online = nil
	if s.Status != statusLive {
		return true
	}
	if m := r.meeting; m != nil && s.StartedAt != nil {
		// The plugin's own meeting already knows whether it is over.
		if m.Status == statusEnded && m.EndedAt != nil && !m.EndedAt.Before(*s.StartedAt) {
			s.finish(*m.EndedAt)
			return true
		}
		if m.Status == statusLive && m.isPolled(r.at) {
			return true
		}
	}
	if s.EmptyPolls > 0 && r.at.Sub(s.EmptyAt) < emptyPollGap {
		return true
	}
	s.EmptyPolls++
	s.EmptyAt = r.at
	if s.EmptyPolls >= emptyPollsToFinish {
		s.finish(r.at)
	}
	return true
}

func (s *roomState) begin(r roomReading) {
	started := r.at
	switch {
	case r.meeting != nil && r.meeting.Status == statusLive && r.meeting.StartedAt != nil:
		started = *r.meeting.StartedAt
	case !r.startedAt.IsZero() && r.startedAt.Before(r.at) && (s.EndedAt == nil || r.startedAt.After(*s.EndedAt)):
		started = r.startedAt
	}
	s.Status = statusLive
	s.StartedAt, s.EndedAt = &started, nil
	s.Attended = nil
	s.ResultsAt, s.ResultsDone = time.Time{}, false
}

func (s *roomState) finish(at time.Time) {
	s.Status = statusEnded
	s.EndedAt = &at
	s.EmptyPolls = 0
}

// isPolled reports that syncRoom reads the meeting's room on every sync, so
// whoever watches the room need not read it again.
func (m *Meeting) isPolled(now time.Time) bool {
	if m.LinkOnly || m.Kind == kindPersonal || !m.isOpen() {
		return false
	}
	return m.Status != statusScheduled || m.Schedule == nil || !now.Before(m.Schedule.Start.Add(-joinOpensBefore))
}

// listOnline is the part of the people present that a state lists. The order
// is fixed, so the cut does not change who is listed from one reading to the next.
func listOnline(people []roomPerson) []roomPerson {
	listed := slices.Clone(people)
	slices.SortFunc(listed, func(a, b roomPerson) int {
		if byName := strings.Compare(a.Name, b.Name); byName != 0 {
			return byName
		}
		return strings.Compare(a.id(), b.id())
	})
	return listed[:min(len(listed), onlineListed)]
}

// mergePeople adds newcomers and fills in Mattermost accounts found later.
func mergePeople(known, seen []roomPerson) []roomPerson {
	at := make(map[string]int, len(known))
	for i := range known {
		at[known[i].id()] = i
	}
	for _, person := range seen {
		i, exists := at[person.id()]
		if !exists {
			at[person.id()] = len(known)
			known = append(known, person)
			continue
		}
		if person.UserID != "" {
			known[i] = person
		}
	}
	return known
}

// fingerprint changes exactly when watchers have something new to learn.
func (s *roomState) fingerprint() string {
	var b strings.Builder
	b.WriteString(s.Status + "|" + strconv.FormatBool(s.Exists) + "|" + strconv.Itoa(s.UsersOnline))
	if s.StartedAt != nil {
		b.WriteString("|" + strconv.FormatInt(s.StartedAt.Unix(), 10))
	}
	for _, people := range [][]roomPerson{s.Online, s.Attended} {
		ids := make([]string, 0, len(people))
		for _, person := range people {
			ids = append(ids, strconv.Quote(person.id()))
		}
		slices.Sort(ids)
		b.WriteString("|" + strings.Join(ids, ","))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// view is what other plugins receive. It is an allowlist, like Meeting.view.
func (s *roomState) view(cfg *configuration) map[string]any {
	stamp := func(t *time.Time) any {
		if t == nil {
			return nil
		}
		return t.UTC().Truncate(time.Second)
	}
	people := func(list []roomPerson) []map[string]string {
		out := make([]map[string]string, 0, len(list))
		for _, person := range list {
			out = append(out, map[string]string{"name": person.Name, "user_id": person.UserID, "username": person.Username})
		}
		return out
	}
	return map[string]any{
		"room": s.Room, "url": cfg.roomURL(s.Room), "exists": s.Exists, "status": s.Status,
		"started_at": stamp(s.StartedAt), "ended_at": stamp(s.EndedAt),
		"users_online": s.UsersOnline, "online": people(s.Online), "attended": people(s.Attended),
		"updated_at": stamp(&s.UpdatedAt),
	}
}
