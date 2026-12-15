package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/moonssword/mattermost-plugin-ktalk/server/talk"
)

// The API for other plugins on the same server. Errors are in English: they
// are read by developers, not shown to users.

// pluginIDHeader names the calling plugin. Mattermost sets it on requests made
// with PluginHTTP and deletes it from requests that come from outside
// (ServeInternalPluginRequest and servePluginRequest in the server's
// plugin_requests.go), so a client cannot pose as a plugin.
const pluginIDHeader = "Mattermost-Plugin-ID"

const (
	maxCallbackLength = 512
	// untilTolerance forgives a caller who counts 30 days by its own clock.
	untilTolerance = time.Minute
)

func (p *Plugin) routePluginAPI(mux *http.ServeMux) {
	route := func(pattern string, handler func(http.ResponseWriter, *http.Request, string, string) error) {
		mux.Handle(pattern, p.fromPlugin(handler))
	}
	route("GET /plugin-api/v1/rooms/{room}", p.pluginGetRoom)
	route("PUT /plugin-api/v1/watches/{room}", p.pluginWatchRoom)
	route("DELETE /plugin-api/v1/watches/{room}", p.pluginUnwatchRoom)
}

// fromPlugin lets in the plugins an administrator has listed. Users and test
// mode have no part in it: there is no user behind these requests.
func (p *Plugin) fromPlugin(handler func(w http.ResponseWriter, r *http.Request, client, room string) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := r.Header.Get(pluginIDHeader)
		if client == "" || !p.getConfig().allowsPlugin(client) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "This plugin has no access to the API."})
			return
		}
		room := r.PathValue("room")
		if !validRoomName(room) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid room name: 3 to 64 lowercase Latin letters and digits."})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := handler(w, r, client, room); err != nil {
			var known *userError
			if errors.As(err, &known) {
				writeJSON(w, known.status, map[string]string{"error": known.message})
				return
			}
			p.API.LogError("Plugin API request failed", "plugin", client, "path", r.URL.Path, "error", err.Error())
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error."})
		}
	})
}

// watchClient returns the space client or says what is missing.
func (p *Plugin) watchClient() (*talk.Client, error) {
	client := p.client()
	if client == nil {
		return nil, newUserError(http.StatusConflict, "The Kontur Talk space address or API key is not configured.")
	}
	return client, nil
}

// askTalk describes a room that is not watched yet.
func (p *Plugin) askTalk(client *talk.Client, room string) (*roomState, error) {
	state, err := p.firstState(client, room)
	if err != nil {
		p.noteAPIError(err)
		p.API.LogWarn("Plugin API: room unavailable", "room", room, "error", err.Error())
		return nil, newUserError(http.StatusBadGateway, "Kontur Talk did not answer.")
	}
	return state, nil
}

// watchedState returns the stored state of a room someone is watching.
func (p *Plugin) watchedState(room string) (*roomState, bool) {
	if len(p.watchersOf(room)) == 0 {
		return nil, false
	}
	state, found, err := p.loadRoomState(room)
	return state, err == nil && found && !state.UpdatedAt.IsZero()
}

func (p *Plugin) pluginGetRoom(w http.ResponseWriter, _ *http.Request, _, room string) error {
	client, err := p.watchClient()
	if err != nil {
		return err
	}
	state, watched := p.watchedState(room)
	if !watched {
		if state, err = p.askTalk(client, room); err != nil {
			return err
		}
		if state.Status == statusLive && state.StartedAt.Equal(state.UpdatedAt) {
			// Nobody saw the start, and the time of this request is not it.
			state.StartedAt = nil
		}
	}
	writeJSON(w, http.StatusOK, state.view(p.getConfig()))
	return nil
}

// parseWatch reads the body of a watch request.
func parseWatch(r *http.Request, now time.Time) (roomWatcher, error) {
	var body struct {
		Callback string `json:"callback"`
		Until    string `json:"until"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return roomWatcher{}, newUserError(http.StatusBadRequest, "Invalid JSON body.")
	}
	target, err := url.Parse(body.Callback)
	if err != nil || !strings.HasPrefix(body.Callback, "/") || len(body.Callback) > maxCallbackLength ||
		target.Scheme != "" || target.Host != "" || target.Fragment != "" {
		return roomWatcher{}, newUserError(http.StatusBadRequest, "callback must be a path in the calling plugin, starting with /.")
	}
	watcher := roomWatcher{Callback: body.Callback, Until: now.Add(watchDefault)}
	if body.Until == "" {
		return watcher, nil
	}
	until, err := time.Parse(time.RFC3339, body.Until)
	switch {
	case err != nil:
		return roomWatcher{}, newUserError(http.StatusBadRequest, "until must be a time like 2026-01-31T00:00:00Z.")
	case !until.After(now):
		return roomWatcher{}, newUserError(http.StatusBadRequest, "until is in the past.")
	case until.After(now.Add(watchMax + untilTolerance)):
		return roomWatcher{}, newUserError(http.StatusBadRequest, "until is more than 30 days ahead.")
	}
	watcher.Until = until.UTC()
	return watcher, nil
}

var errWatchLimit = newUserError(http.StatusTooManyRequests, "Too many watched rooms: 500 at most.")

func (p *Plugin) pluginWatchRoom(w http.ResponseWriter, r *http.Request, caller, room string) error {
	now := time.Now().UTC()
	watcher, err := parseWatch(r, now)
	if err != nil {
		return err
	}
	client, err := p.watchClient()
	if err != nil {
		return err
	}
	// The limit is checked before asking Talk, and again when saving.
	overLimit := func(watches roomWatches) bool {
		_, renewed := watches[room][caller]
		return !renewed && watches.count(caller, now) >= watchLimit
	}
	watches, err := p.loadWatches()
	if err != nil {
		return err
	}
	if overLimit(watches) {
		return errWatchLimit
	}

	state, watched := p.watchedState(room)
	if !watched {
		if state, err = p.askTalk(client, room); err != nil {
			return err
		}
		// The caller learns this state from the response.
		state.Sent = state.fingerprint()
		if _, _, err := p.updateRoomState(room, func(stored *roomState) bool { *stored = *state; return true }); err != nil {
			return err
		}
	}

	refused := false
	err = p.updateWatches(func(stored roomWatches) bool {
		if refused = overLimit(stored); refused {
			return false
		}
		if stored[room] == nil {
			stored[room] = map[string]roomWatcher{}
		}
		stored[room][caller] = watcher
		return true
	})
	if err != nil {
		return err
	}
	if refused {
		return errWatchLimit
	}
	writeJSON(w, http.StatusOK, state.view(p.getConfig()))
	return nil
}

func (p *Plugin) pluginUnwatchRoom(w http.ResponseWriter, _ *http.Request, caller, room string) error {
	abandoned := false
	err := p.updateWatches(func(stored roomWatches) bool {
		if _, watching := stored[room][caller]; !watching {
			return false
		}
		delete(stored[room], caller)
		if abandoned = len(stored[room]) == 0; abandoned {
			delete(stored, room)
		}
		return true
	})
	if err != nil {
		return err
	}
	if abandoned {
		if appErr := p.API.KVDelete(keyRoomState + room); appErr != nil {
			p.API.LogDebug("Room watch: state not deleted", "room", room, "error", appErr.Error())
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
