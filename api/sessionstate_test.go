package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/testwait"
)

// A session's state is its latest turn's, read when the session is read, on
// the list and on the single session alike: a session stores none. A stop
// shows as canceled at once.
func TestSessionShowsItsLatestTurnsState(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, "/tmp", false)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"hi"}`)))
	var st Started
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &st) != nil {
		t.Fatalf("POST /turns: %d %s", resp.StatusCode, raw)
	}
	state := func() (list, one string) {
		t.Helper()
		var snap Snapshot
		if code := getJSON(t, e, "/api/v0/sessions", &snap); code != 200 || len(snap.Sessions) != 1 {
			t.Fatalf("list: %d %+v", code, snap.Sessions)
		}
		var o OneSession
		if code := getJSON(t, e, "/api/v0/sessions/"+sess, &o); code != 200 {
			t.Fatalf("get: %d", code)
		}
		return snap.Sessions[0].State, o.Session.State
	}
	if l, o := state(); l != "submitted" || o != "submitted" {
		t.Fatalf("a queued turn's session reads %q and %q, want submitted", l, o)
	}
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+st.Turn+"/stop", nil)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("stop: %d %s", resp.StatusCode, raw)
	}
	if l, o := state(); l != "canceled" || o != "canceled" {
		t.Fatalf("a stopped turn's session reads %q and %q, want canceled", l, o)
	}
}

// A setup failure leaves no turn.started to name the session or its folder.
func TestSessionAfterFirstTurnFailsToStart(t *testing.T) {
	t.Parallel()
	e := turnsEnv(t, func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, run.ErrNotFound })
	ref, machine := e.folderRef(t, t.TempDir())
	id := e.makeSession(t, e.makeWorkspace(t, ref, machine, false))
	code, st, raw := postTurnBody(t, e, `{"session":"`+id+`","agent":"claude","prompt":"Fix the\n  cart bug"}`)
	if code != http.StatusAccepted {
		t.Fatalf("post turn: %d %s", code, raw)
	}
	if got := endedTurn(t, e, st.Turn); got.State != "failed" || !got.Started.IsZero() {
		t.Fatalf("want a failure before start, got %+v", got)
	}
	var list Snapshot
	var one OneSession
	if getJSON(t, e, "/api/v0/sessions", &list) != 200 || len(list.Sessions) != 1 ||
		getJSON(t, e, "/api/v0/sessions/"+id, &one) != 200 {
		t.Fatal("could not read the session")
	}
	for _, s := range []Session{list.Sessions[0], one.Session} {
		if s.Title != "Fix the cart bug" || s.FolderRef != ref || s.Turns != 0 || s.State != "failed" {
			t.Errorf("title %q, folder_ref %q, turns %d, state %q", s.Title, s.FolderRef, s.Turns, s.State)
		}
	}
	// A key can read sessions without being able to read turns or list folders.
	for _, tc := range []struct {
		forbid        string
		title, folder bool
	}{
		{"getTurn", false, true},
		{"listFolders", true, false},
	} {
		reader := keyWith(t, e, token, "no "+tc.forbid, `"policy":{"forbid":[{"action":"`+tc.forbid+`"}]}`)
		code, raw := with(t, e, reader.Key, "GET", "/api/v0/sessions", "")
		if code != 200 || !strings.Contains(raw, id) || strings.Contains(raw, "cart") != tc.title || strings.Contains(raw, ref) != tc.folder {
			t.Errorf("without %s: %d %s", tc.forbid, code, raw)
		}
	}
	// The prompt is visible only with getTurn. A rename must not copy it into the record.
	code, raw = renameReq(t, e, id, `{"title":"My cart"}`)
	if code != 200 || strings.Contains(raw, `"old_title"`) || sessionRow(t, e, id).Title != "My cart" {
		t.Fatalf("rename: %d %s", code, raw)
	}
	events := getAs(t, e, token, "/api/v0/sessions/"+id+"/events")
	if !strings.Contains(events, `"session.renamed"`) || strings.Contains(events, `"old_title"`) {
		t.Errorf("rename event: %s", events)
	}
}

// A retry cannot make a session with no started turns lose its first failed
// message's provisional name or folder. State still comes from the latest turn.
func TestSessionTitleAcrossFailedFirstTurnRetries(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	e := turnsEnv(t, func(string, string, run.Access) (run.Launch, error) {
		if calls.Add(1) == 2 {
			close(entered)
			<-release
		}
		return run.Launch{}, run.ErrNotFound
	})
	defer unblock()
	ref, machine := e.folderRef(t, t.TempDir())
	id := e.makeSession(t, e.makeWorkspace(t, ref, machine, false))
	post := func(prompt string) Started {
		t.Helper()
		code, turn, raw := postTurnBody(t, e, `{"session":"`+id+`","agent":"claude","prompt":"`+prompt+`"}`)
		if code != http.StatusAccepted {
			t.Fatalf("post %q: %d %s", prompt, code, raw)
		}
		return turn
	}
	check := func(phase, state string) {
		t.Helper()
		var list Snapshot
		var one OneSession
		if getJSON(t, e, "/api/v0/sessions", &list) != 200 || len(list.Sessions) != 1 ||
			getJSON(t, e, "/api/v0/sessions/"+id, &one) != 200 {
			t.Fatal("could not read the session")
		}
		for _, s := range []Session{list.Sessions[0], one.Session} {
			if s.Title != "Fix the cart bug" || s.FolderRef != ref || s.Turns != 0 || s.State != state {
				t.Errorf("%s: title %q, folder_ref %q, turns %d, state %q; want first title and folder, 0 turns, %q", phase, s.Title, s.FolderRef, s.Turns, s.State, state)
			}
		}
	}
	first := post("Fix the cart bug")
	if got := endedTurn(t, e, first.Turn); got.State != "failed" || !got.Started.IsZero() {
		t.Fatalf("first failure before start: %+v", got)
	}
	check("after first failure", "failed")
	retry := post("Please try again")
	testwait.Recv(t, "the retry to reach setup", entered)
	check("during retry setup", "working")
	unblock()
	if got := endedTurn(t, e, retry.Turn); got.State != "failed" || !got.Started.IsZero() {
		t.Fatalf("second failure before start: %+v", got)
	}
	check("after retry failure", "failed")
	for _, tc := range []struct {
		forbid        string
		title, folder bool
	}{
		{"getTurn", false, true},
		{"listFolders", true, false},
	} {
		reader := keyWith(t, e, token, "no retry "+tc.forbid, `"policy":{"forbid":[{"action":"`+tc.forbid+`"}]}`)
		for _, path := range []string{"/api/v0/sessions", "/api/v0/sessions/" + id} {
			code, raw := with(t, e, reader.Key, "GET", path, "")
			if code != 200 || !strings.Contains(raw, id) || strings.Contains(raw, "Fix the cart bug") != tc.title || strings.Contains(raw, ref) != tc.folder || strings.Contains(raw, "Please try again") {
				t.Errorf("%s without %s: %d %s", path, tc.forbid, code, raw)
			}
		}
	}
	code, raw := renameReq(t, e, id, `{"title":"My cart"}`)
	if code != 200 || strings.Contains(raw, `"old_title"`) || sessionRow(t, e, id).Title != "My cart" {
		t.Fatalf("rename after retries: %d %s", code, raw)
	}
}
