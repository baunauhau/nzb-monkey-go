package main

// The SABnzbd queue is paused while the direct search runs: both usually use the same
// usenet account, and a running download takes the connections and the server's read
// budget the search needs.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	// sabPauseMinutes: SABnzbd resumes by itself after this long, should the program end
	// without being able to do it
	sabPauseMinutes = 30
	sabPauseTimeout = 5 // seconds an answer may take: the search does not wait long for it
)

var (
	sabPauseSettle = 2 * time.Second // the server counts closed connections for a moment

	sabResumeMu sync.Mutex
	sabResume   func() // set while the queue is paused by us
)

// pauseSabnzbd pauses the SABnzbd queue if it is downloading. A queue that is idle or
// that somebody has paused is left as it is. Nothing here stops the search.
func pauseSabnzbd() {
	if !conf.Sabnzbd.PauseForSearch || conf.Sabnzbd.Nzbkey == "" || !slices.Contains(conf.General.Targets, "SABNZBD") {
		return
	}
	var state struct {
		Queue struct {
			Paused bool   `json:"paused"`
			Status string `json:"status"`
		} `json:"queue"`
		Error string `json:"error"`
	}
	err := sabnzbdCall(&state, url.Values{"mode": {"queue"}, "limit": {"1"}})
	if err == nil && state.Error != "" { // the NZB key can only add downloads
		if warnSabnzbdKey() {
			return
		}
		err = errors.New(state.Error)
	}
	if err != nil {
		Log.Debug("SABnzbd is not paused for the search: %v", err)
		return
	}
	if state.Queue.Paused || state.Queue.Status == "Idle" {
		return
	}
	// from here on the queue may be paused, whatever the answer says
	sabResumeMu.Lock()
	sabResume = func() {
		if err := sabnzbdCommand(url.Values{"mode": {"resume"}}); err != nil {
			Log.Warn("SABnzbd could not be resumed, it goes on by itself after %d minutes at most: %v", sabPauseMinutes, err)
			return
		}
		Log.Info("SABnzbd goes on downloading")
	}
	sabResumeMu.Unlock()
	if err := sabnzbdCommand(url.Values{"mode": {"config"}, "name": {"set_pause"}, "value": {strconv.Itoa(sabPauseMinutes)}}); err != nil {
		Log.Warn("SABnzbd could not be paused for the search: %v", err)
		resumeSabnzbd()
		return
	}
	Log.Info("SABnzbd paused while searching (setting pause_for_search)")
	time.Sleep(sabPauseSettle)
}

// warnSabnzbdKey asks SABnzbd which of its keys the setting nzbkey holds and says so if it
// is not the API key. It reports whether it did.
func warnSabnzbdKey() bool {
	var answer struct {
		Auth string `json:"auth"`
	}
	if err := sabnzbdCall(&answer, url.Values{"mode": {"auth"}, "key": {conf.Sabnzbd.Nzbkey}}); err != nil {
		return false
	}
	switch answer.Auth {
	case "nzbkey":
		Log.Warn("The setting nzbkey holds SABnzbd's NZB Key: adding downloads works, pausing SABnzbd and choosing a category do not")
	case "badkey":
		Log.Warn("SABnzbd does not know the key in the setting nzbkey: adding downloads will fail")
	default:
		return false
	}
	Log.Warn("Enter the API Key there instead (in SABnzbd: Config > General > API Key)")
	return true
}

// resumeSabnzbd ends the pause made by pauseSabnzbd, if there is one. It is called where
// the search ends, before a result is pushed, and wherever the program may end.
func resumeSabnzbd() {
	sabResumeMu.Lock()
	resume := sabResume
	sabResume = nil
	sabResumeMu.Unlock()
	if resume != nil {
		resume()
	}
}

// sabnzbdCall sends one API request and decodes the answer.
func sabnzbdCall(answer any, query url.Values) error {
	query.Set("output", "json")
	query.Set("apikey", conf.Sabnzbd.Nzbkey)
	target := conf.Sabnzbd
	target.Timeout = sabPauseTimeout
	body, err := request(target, "GET", "api", nil, query, nil, "")
	if err != nil {
		return err
	}
	return json.Unmarshal(body, answer)
}

// sabnzbdCommand is sabnzbdCall for a command that answers with a status only.
func sabnzbdCommand(query url.Values) error {
	var answer struct {
		Status bool   `json:"status"`
		Error  string `json:"error"`
	}
	if err := sabnzbdCall(&answer, query); err != nil {
		return err
	}
	if !answer.Status {
		return fmt.Errorf("refused: %s", answer.Error)
	}
	return nil
}
