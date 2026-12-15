# Kontur Talk for Mattermost

[![CI](https://github.com/moonssword/mattermost-plugin-ktalk/actions/workflows/ci.yml/badge.svg)](https://github.com/moonssword/mattermost-plugin-ktalk/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
![Mattermost 11.7+](https://img.shields.io/badge/Mattermost-11.7%2B-1c58d9.svg)

**English** · [Русский](README.ru.md)

A Mattermost plugin for [Kontur Talk](https://kontur.ru/talk) (Контур.Толк), a Russian video conferencing service. Start and join meetings from any channel, ring colleagues in direct messages, schedule meetings in the Talk calendar, and get recordings, transcripts and AI summaries back in the meeting thread.

> [!NOTE]
> This is an independent, community-built plugin. It is not affiliated with, endorsed by or supported by SKB Kontur. Kontur Talk is a trademark of its owner.

![Meeting cards in a channel and the plugin sidebar](docs/screenshots/cards-light.png)

## Features

- **One-click meetings.** A channel header button, `/talk start [topic]`, a button in the channel intro, and *Discuss in Talk* in the message menu. In a channel the meeting link is posted; in a direct or group chat the call button asks whether to ring or only post the link (only a call opens the room for the caller; a posted link leaves them in the chat), and `/talk link [topic]` posts it without ringing.
- **Live meeting cards.** Status, duration, who is in the room, PIN, dial-in numbers, and *Join*, *Start recording* and *End for everyone* buttons, shown to those Talk allows to use them.
- **Calls in direct and group messages.** The call button offers to ring or only send a meeting link. Recipients of a call get it inside Mattermost: a ringing window, a desktop notification and a mobile push. People with a Talk account can also be rung in the Talk app. Answers show up on the caller's card.
- **Scheduling.** `/talk schedule` with time, recurrence chosen as in Talk (weekdays, every N days, weeks or months on chosen days, until a date or for a number of meetings), participants, external guests, PIN, waiting room and auto-recording. The card tracks invitees' answers, and the bot posts a reminder before the start.
- **Answering invitations.** With a personal Talk key, invitees accept or decline right in the attendee list on the card. For a recurring meeting the answer applies to the whole series.
- **Recordings and summaries.** The meeting thread is told when the recording and the summary are ready; only the author and participants can open them. The *Recordings* tab lists them for a chosen period of up to a month; minutes and a searchable transcript open in the sidebar.
- **Sidebar.** *Now*, *Upcoming* and *Recordings* tabs, quick start and a personal room. *Start* posts a meeting link; in a direct or group chat an arrow next to it offers *Call*. Recurring meetings collapse into one row, and meetings you organize can be edited or cancelled from *Upcoming*. A link nobody has opened for two hours leaves *Now* and comes back if someone joins later. The sliders button opens the plugin settings inside the sidebar; they are the same settings as in **Settings → Контур.Толк**.
- **Presence.** While someone is in a meeting, their Mattermost status reads "In a Kontur Talk meeting". The profile popover shows a colleague's Talk status and a *Call in Talk* button.
- **Three visual styles,** in light and dark themes, chosen by the administrator and overridable per user.

| Upcoming meetings | Recording transcript |
|---|---|
| ![Upcoming tab with a recurring meeting collapsed into one row](docs/screenshots/sidebar-upcoming.png) | ![Transcript with speakers and timestamps](docs/screenshots/sidebar-transcript.png) |

The user interface is in Russian, with an English translation for users whose Mattermost language is not Russian. System Console settings and bot messages are in Russian.

## Requirements

- Mattermost Server 11.7 or later.
- A cloud Kontur Talk space (`https://<space>.ktalk.ru`, reachable over HTTPS) and an administrator account in it to create an API key.
- Optional: a Mattermost site URL reachable from the internet, for webhooks.

## Installation

1. Download `konturtalk-<version>.tar.gz` from [Releases](https://github.com/moonssword/mattermost-plugin-ktalk/releases), or build it with `make bundle`.
2. In Mattermost, go to **System Console → Plugins → Plugin Management** and upload the bundle.
3. In Kontur Talk, create a key under **Administration → API keys → Add**. The key is shown only once, for one hour.
4. In **System Console → Plugins → Контур.Толк**, enter the space address and the key. The *Connection* block shows the key's expiry and any missing scopes.

Without a key the plugin works in link-only mode: it creates a room link but does not manage the room.

### API key scopes

| Scope | Access | Used for |
|---|---|---|
| `rooms` | read & write | watching rooms, calls, quick meetings of users without a personal key |
| `profiles` | read | matching users by email, presence |
| `calendar` | read | keeping scheduled meetings in step; planning uses personal keys |
| `recording` | read & write | recordings, transcripts, summaries |
| `activeRecordings` | read & write | the *Start recording* button |
| `reporting` | read | meeting results, finished conferences |
| `onlineStats` | read | usage counters and plan expiry in the console |
| `webhooks` | read & write | optional, see [Status updates](#status-updates) |

Grant only these scopes; the plugin needs nothing else.

## How it works

### Who may do what

Rights come from Talk, not from Mattermost roles: channel admins and system admins get nothing extra.

- **Running a meeting** (recording, ending for everyone, PIN, guest access, waiting room) is for the moderators of its room in Talk. Talk answers this itself when the plugin reads the room with the user's personal key.
- **Changing or cancelling a scheduled meeting** is for the organizer of its event in Talk.
- **Answering an invitation** is for attendees of the event in Talk.
- **Stopping a call that rings** is for the person calling.

Every action is checked against Talk at the moment it is made; the buttons on a card only reflect it.

### Two keys: the user's and the space's

Everything a user does, the plugin does with that user's **personal Talk key**, so Talk sees the person in every action and applies their own rights:

| Action | Key |
|---|---|
| Start a meeting, call: creating the room | personal |
| Your own room | personal |
| PIN, guests, waiting room, *End for everyone* | personal |
| Planning: create, change, cancel, answer invitations, *Upcoming* | personal |
| *Recordings* tab, summary, minutes, transcript | personal, plus a check of the recording's grants |
| Ringing in the Talk app | space: Talk does not allow it to personal keys |
| Starting a recording and its chosen access | space, only for a room moderator as Talk tells through the personal key |

**The space key** stays for what the plugin does as a whole: webhooks, watching rooms and recordings, notices in threads, matching users by email, "in a meeting" statuses and the panel in the System Console. It also reads a recording's grants: Talk serves a recording's summary to any user of the space with a personal key, and shows grants to no personal key.

**A personal key** is issued in Talk (*Settings → API keys → Issue key*) and pasted with the settings button in the Kontur Talk sidebar or in **Settings → Контур.Толк**. Any action without a key opens the key form in the sidebar and then offers to continue. The plugin checks that the key belongs to the same Talk user, stores it encrypted, and disconnects it if Talk stops accepting it.

**Without a personal key** a user keeps the least the plugin is for: starting a meeting or a call (the space key then creates the room, with the user as its moderator), joining meetings, copying links and answering calls. Running a meeting, planning, your own room and recordings need a key. A card tells the person who started a meeting without a key that running it needs one.

**Getting started.** Until a key is connected, the sidebar asks for one right away: the top of the *Now* tab holds the key form with a hint where to issue the key. *Later* folds it into one line, "Planning, running meetings and recordings are available with a personal key · Connect key", which can be hidden too. In the System Console, the *Connection* block shows how many users of the plugin have connected a key. For the first rollout, *Test mode* can limit the plugin to a pilot group.

**Mattermost users are matched to Talk users by email.** By default only verified addresses count; otherwise anyone could set a colleague's address. Addresses of users who sign in through SAML, LDAP or OAuth come from the identity provider and cannot be changed in Mattermost, so they always count as verified. For password accounts on a server that cannot send email, verify addresses with `mmctl user verify <username>`. The address in Mattermost must be the same as in Talk. The profile behind a personal key does not name the Talk user's key, so a personal key is accepted only when its owner's name matches the user found by email.

### Recordings

Talk decides who may open a recording. For every recording the plugin asks Talk who holds a role on it (the author, the meeting's participants and anyone the owner shared it with) and shows the recording, summary, minutes and transcript only to them; buttons for a recording are hidden from everyone else. Channel membership grants nothing, and system administrators get no exception. The meeting thread receives notices that a recording or a summary is ready, never the summary text.

The *Recordings* tab shows the same list as Talk's recordings page, including recordings shared with you; it needs a personal key. Summaries and minutes are shown as Talk shows them: headlines, topics, and tasks with owners and deadlines.

*Start recording* on a card asks who may open the recording, with Talk's own choices:

| Choice | Who opens it in Talk | Who sees it in Mattermost |
|---|---|---|
| Only me | The author | The author |
| Only those present | The author and the participants with a Talk account | The same people |
| Anyone in the space with the link | Any colleague with the link | The author and the participants |
| Anyone on the internet with the link | Anyone with the link | The author and the participants |

Talk accepts the choice only once a recording is finished, so the plugin applies it then; if Talk refuses, the person who started the recording gets a message. The *Default recording access* setting picks the preselected choice and the access of automatic recordings. Recordings started in Talk keep the access chosen there. Stopping or pausing a recording is possible only in Talk: its API has no such method.

### Status updates

The plugin polls the Talk API every 30 seconds: a card turns live within half a minute of the first person joining and closes after the room has been empty for two checks in a row. No extra setup is required.

Webhooks make updates near-instant. They need the `webhooks` scope (Kontur Talk support enables it on request), a Mattermost site URL reachable from the internet, and the *Use webhooks* setting followed by *Register webhook* in the *Connection* block. Deliveries are authenticated with a secret header. Talk allows ten webhook creations per space per day, so the plugin reuses an existing registration.

### Calendars

The plugin schedules through the Kontur Talk calendar and never connects to mail calendars directly. The Talk space administrator can make Exchange / Microsoft 365 or a CalDAV calendar the space's primary calendar; meetings scheduled from Mattermost then appear there, and answers given there show up on the card. Answering from Mattermost works only when the space uses the Talk calendar.

### Test mode

Test mode limits the plugin to the users listed in *Testers*. System administrators are not included by default, since a large organisation may have many of them; the *Access for system administrators* setting adds them all. Everyone else sees no buttons or sidebar, receives no calls, and commands and the API refuse them. The System Console keeps working for administrators either way. Cards that were already posted stay visible to the channel, so test in a separate channel.

## Visual styles

The *Default style* setting picks the look of cards and the sidebar; users can choose their own in **Settings → Контур.Толк** or with `/talk settings style cards`.

| System | Compact, dark theme |
|---|---|
| ![System style](docs/screenshots/current-light.png) | ![Compact style](docs/screenshots/compact-dark.png) |

## Commands

`/talk help` lists all commands. `/talk start [topic]` starts a meeting and, in a direct or group chat, rings; `/talk link [topic]` only posts the link. `pin`, `guests`, `lobby`, `record` and `end` act on the channel's latest active meeting and are available to the moderators of its room in Talk. `/talk connect` opens the personal key form.

## Working alongside Mattermost Calls

The plugins do not interfere: Calls keeps its `/call` command, posts and calls. With both installed, Mattermost merges the two call buttons in the channel header into one menu. Mattermost labels that menu "Call" in every language; the label comes from Mattermost itself and cannot be translated by plugins.

## API for other plugins

Other plugins on the same Mattermost server can ask whether a meeting is on in a Talk room and who is in it, and be notified of changes. Any room of the space will do, not only those of meetings started from Mattermost. Reading and watching a room changes nothing: no room is created, nothing is posted, no statuses are set.

**Access.** List the plugin IDs in **System Console → Plugins → Контур.Толк → Плагины с доступом к API** (*Plugins with API access*), separated by commas. The API is off while the list is empty. Requests go through `PluginHTTP`; Mattermost itself names the calling plugin in the `Mattermost-Plugin-ID` header and removes that header from outside requests. A listed plugin can read the state of any room in the space, so it is up to that plugin whom it shows names to.

| Request | What it does |
|---|---|
| `GET /konturtalk/plugin-api/v1/rooms/{room}` | Returns the room state |
| `PUT /konturtalk/plugin-api/v1/watches/{room}` | Starts or renews a watch and returns the room state |
| `DELETE /konturtalk/plugin-api/v1/watches/{room}` | Stops the watch; `204` even if there was none |

`{room}` is the room name from the link, 3 to 64 lowercase Latin letters and digits.

### Room state

```json
{
  "room": "teamsync",
  "url": "https://company.ktalk.ru/teamsync",
  "exists": true,
  "status": "live",
  "started_at": "2026-12-15T09:12:00Z",
  "ended_at": null,
  "users_online": 3,
  "online": [
    {"name": "Anna Smirnova", "user_id": "<Mattermost id>", "username": "anna"},
    {"name": "Pavel Orlov", "user_id": "", "username": ""}
  ],
  "attended": [
    {"name": "Anna Smirnova", "user_id": "<Mattermost id>", "username": "anna"}
  ],
  "updated_at": "2026-12-15T09:20:31Z"
}
```

- `status`: `idle` is a room without a meeting, `live` a meeting in progress, `ended` a finished one. The next person to join makes it `live` again with a new `started_at`.
- `started_at`: when the conference began, if Talk's history tells, otherwise when the plugin first saw people in the room. `null` for a room that is live but not watched, if the start is unknown.
- `exists`: `false` if Talk has no such room. The other fields are then empty, unless the plugin had seen a meeting there: it is kept, as `ended`.
- `online`: up to 50 people in the room now. `users_online` counts everybody, guests without an account included; guests are never listed.
- `attended`: everybody seen during the current or latest meeting while the room was watched. Some minutes after the end the list is replaced with the participants Talk recorded, which needs the `reporting` scope.
- `user_id` and `username` are filled in only for an address that matches a Mattermost account by the same rules as elsewhere in the plugin. Addresses are never returned.

Errors come as `{"error": "..."}`: `400` for a bad room name or request, `403` without access, `409` when the space address or key is not configured, `429` over 500 watched rooms per plugin, `502` when Talk does not answer.

### Watching

```json
{"callback": "/talk/room", "until": "2026-12-22T00:00:00Z"}
```

- `callback` is a path in the calling plugin. Every change of the status, the people in the room or those who attended is sent there as a `POST` with the full room state.
- `until` is when to stop, 30 days ahead at most; 7 days if left out. Repeating the `PUT` renews the watch and replaces the callback. A watch ends without a notification.
- Several plugins can watch one room, each with its own callback and time.
- Notifications about one room go out at most once in 5 seconds; changes made meanwhile are merged. A failed delivery is not repeated: the next change brings the full state.
- Rooms with a meeting are read every 30 seconds, others every 5 minutes, so without [webhooks](#status-updates) the start of a meeting may be noticed up to 5 minutes late. With webhooks a change arrives within a few seconds.
- A meeting ends when the room is empty in two readings in a row, as on meeting cards.

### Example

```go
func (p *Plugin) watchRoom(room string) (*http.Response, error) {
	body := strings.NewReader(`{"callback": "/talk/room"}`)
	req, err := http.NewRequest(http.MethodPut, "/konturtalk/plugin-api/v1/watches/"+room, body)
	if err != nil {
		return nil, err
	}
	resp := p.API.PluginHTTP(req)
	if resp == nil {
		return nil, errors.New("Kontur Talk plugin is not available")
	}
	return resp, nil // 200 with the room state; close the body
}

// Notifications come from Mattermost with the sender's plugin ID.
func (p *Plugin) ServeHTTP(_ *plugin.Context, w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/talk/room" && r.Header.Get("Mattermost-Plugin-ID") == "konturtalk" {
		// The body is the room state.
		return
	}
	http.NotFound(w, r)
}
```

## Known limitations

- Recording can start only while a registered Talk user is in the room; this is how the Talk API works.
- A recording can be stopped or paused only in Talk, and its access can be changed only once it is finished.
- Meeting results reach Talk's history a few minutes after the end. Conferences with guests only are not recorded in history.
- Talk cannot turn a recurring meeting into a single one or back; the plugin suggests cancelling and scheduling again.
- `/talk` stays in autocomplete for everyone, even in test mode: Mattermost cannot hide a command per user.

## Development

The server is written in Go and builds in a container, so a local Go toolchain is not required. The web app is React and TypeScript. See [CONTRIBUTING.md](CONTRIBUTING.md) for the layout and conventions.

```bash
make test        # server tests (in Docker) and web app tests
make lint        # golangci-lint and TypeScript checks
make bundle      # dist/konturtalk-<version>.tar.gz
make deploy      # build and install into a local Docker Mattermost via mmctl --local
make talk-check  # expiry and scopes of the key in .env (see .env.example)
```

Talk API reference: [developer.kontur.ru/doc/talk.public.api](https://developer.kontur.ru/doc/talk.public.api).

## Security

Please report vulnerabilities privately; see [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
