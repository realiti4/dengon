package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// An allowance covers a folder and what is below it, compared part by part.
func TestAnAllowanceCoversAFolderAndWhatIsBelowIt(t *testing.T) {
	for _, c := range []struct {
		folder, path string
		want         bool
	}{
		{"/work", "/work", true},
		{"/work", "/work/api", true},
		{"/work", "/work/api/deep/down", true},
		{"/work/api", "/work/api-old", false},
		{"/work/api", "/work", false},
		{"/work/api", "/other/work/api", false},
		{"/", "/anything", true},
	} {
		if got := Covers(c.folder, c.path); got != c.want {
			t.Errorf("Covers(%q, %q) = %v, want %v", c.folder, c.path, got, c.want)
		}
	}

	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	if _, found, err := s.AllowanceFor(ctx, "/work/api"); err != nil || found {
		t.Fatalf("with nothing allowed, nothing covers a folder: %v, %v", found, err)
	}
	for folder, mode := range map[string]string{"/work": "auto", "/work/billing": "plan"} {
		if err := s.AllowStart(ctx, folder, mode); err != nil {
			t.Fatal(err)
		}
	}
	// The nearest allowance decides the mode.
	for folder, want := range map[string]string{"/work/api": "auto", "/work/billing": "plan", "/work/billing/invoices": "plan", "/work": "auto"} {
		if a, found, _ := s.AllowanceFor(ctx, folder); !found || a.Mode != want {
			t.Fatalf("for %s want the mode %s, got %+v (found %v)", folder, want, a, found)
		}
	}
	if _, found, _ := s.AllowanceFor(ctx, "/work-other"); found {
		t.Fatal("a folder beside an allowed one is not covered")
	}
	// Allowing again replaces the mode; one record per folder.
	if err := s.AllowStart(ctx, "/work", ""); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.Allowances(ctx); len(all) != 2 || all[0].Folder != "/work" || all[0].Mode != "" {
		t.Fatalf("want two allowances, the first replaced: %+v", all)
	}
	// Taking back the narrower one leaves the wider one, which then decides.
	if removed, _ := s.RevokeStart(ctx, "/work/billing"); !removed {
		t.Fatal("the allowance was there to remove")
	}
	if removed, _ := s.RevokeStart(ctx, "/work/billing"); removed {
		t.Fatal("it was already removed")
	}
	if a, found, _ := s.AllowanceFor(ctx, "/work/billing"); !found || a.Folder != "/work" {
		t.Fatalf("the wider allowance still covers it: %+v, %v", a, found)
	}
}

func folderRequest(t *testing.T, s *Store, body string) Request {
	t.Helper()
	request, created, err := s.CreatePlainRequest(context.Background(), Party{Host: "claude", Session: "chat-" + body}, FolderParty("/work/forecast"), "/work/shop", body, nil, OnReplyHold)
	if err != nil || !created {
		t.Fatalf("create request: %v", err)
	}
	return request
}

// A request has one start. A start that failed can be made again; one that
// is under way or done cannot.
func TestARequestHasOneStart(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request := folderRequest(t, s, "a")
	want := Launch{RequestID: request.ID, Folder: "/work/forecast", Name: "handoff", Model: "opus", Effort: "high", Mode: "auto", By: claudeA}

	if _, has, err := s.LaunchOf(ctx, request.ID); err != nil || has {
		t.Fatalf("a request starts with no start: %v, %v", has, err)
	}
	launch, reserved, err := s.ReserveLaunch(ctx, want, StartLimit)
	if err != nil || !reserved || launch.State != LaunchStarting {
		t.Fatalf("the first reservation: %+v, %v, %v", launch, reserved, err)
	}
	// Under way: a second call reserves nothing and is shown the first.
	if existing, reserved, err := s.ReserveLaunch(ctx, want, StartLimit); err != nil || reserved || existing.State != LaunchStarting || existing.Name != "handoff" {
		t.Fatalf("a start under way is not reserved again: %+v, %v, %v", existing, reserved, err)
	}
	// Refused by Claude Code: recorded once, with the step on the request.
	if err := s.LaunchFailed(ctx, request.ID, "Workspace not trusted"); err != nil {
		t.Fatal(err)
	}
	if err := s.LaunchStarted(ctx, request.ID, "late"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.LaunchOf(ctx, request.ID); got.State != LaunchFailed || got.Detail != "Workspace not trusted" || got.Session != "" {
		t.Fatalf("a settled start stays as it was settled: %+v", got)
	}
	// A failed start gives way to a new one, with what the new call asks.
	again := want
	again.Model = "sonnet"
	if launch, reserved, err := s.ReserveLaunch(ctx, again, StartLimit); err != nil || !reserved || launch.Model != "sonnet" {
		t.Fatalf("a failed start can be made again: %+v, %v, %v", launch, reserved, err)
	}
	if err := s.LaunchStarted(ctx, request.ID, "0a1b2c3d"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLaunchSeen(ctx, request.ID, "0a1b2c3d-1111", "blocked", "permission prompt"); err != nil {
		t.Fatal(err)
	}
	// Seen again without its chat id: the id that is known stays.
	if err := s.SetLaunchSeen(ctx, request.ID, "", "done", ""); err != nil {
		t.Fatal(err)
	}
	got, has, err := s.LaunchOf(ctx, request.ID)
	if err != nil || !has || got.State != LaunchStarted || got.Session != "0a1b2c3d" || got.Chat != "0a1b2c3d-1111" || got.Live != "done" || got.WaitingFor != "" ||
		got.Model != "sonnet" || got.Effort != "high" || got.Mode != "auto" || got.By != claudeA || got.Folder != "/work/forecast" {
		t.Fatalf("the start as recorded: %+v", got)
	}
	// Started: never reserved again.
	if _, reserved, _ := s.ReserveLaunch(ctx, want, StartLimit); reserved {
		t.Fatal("a request whose session was started gets no second start")
	}
	steps, _ := s.Receipts(ctx, request.ID)
	var states []string
	for _, step := range steps {
		states = append(states, step.State+":"+step.Detail)
	}
	if fmt.Sprint(states) != "[stored: session_start_failed:Workspace not trusted session_started:claude session 0a1b2c3d]" {
		t.Fatalf("each outcome is one step on the request: %v", states)
	}
}

// What takes one of the places: a session at work or waiting for the user,
// and a start under way. Not a session that finished its turn or is gone,
// not a failed start, and not a start that was never settled.
func TestWhichStartsCountAsAtWork(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	clock := time.Now()
	s.now = func() time.Time { return clock }
	reserve := func(body string) (Request, error) {
		request := folderRequest(t, s, body)
		_, reserved, err := s.ReserveLaunch(ctx, Launch{RequestID: request.ID, Folder: "/work/forecast", Name: body, By: claudeA}, 2)
		if err == nil && !reserved {
			t.Fatalf("%s: not reserved", body)
		}
		return request, err
	}
	a, _ := reserve("a")
	b, _ := reserve("b")
	// Two under way: the limit of two is reached, and nothing is recorded
	// for the third.
	c, err := reserve("c")
	if !errors.Is(err, ErrStartLimit) {
		t.Fatalf("want the limit, got %v", err)
	}
	if _, has, _ := s.LaunchOf(ctx, c.ID); has {
		t.Fatal("a start refused for the limit leaves no record")
	}
	check := func(what string, wantFree bool) {
		t.Helper()
		_, reserved, err := s.ReserveLaunch(ctx, Launch{RequestID: c.ID, Folder: "/work/forecast", Name: "c", By: claudeA}, 2)
		if free := err == nil && reserved; free != wantFree {
			t.Fatalf("%s: a place free = %v, want %v (%v)", what, free, wantFree, err)
		}
		if wantFree { // give the place back for the next case
			if err := s.LaunchFailed(ctx, c.ID, "test"); err != nil {
				t.Fatal(err)
			}
		}
		if open, _ := s.OpenLaunches(ctx); len(open) > 0 {
			atWork := 0
			for _, launch := range open {
				if launch.AtWork(clock) {
					atWork++
				}
			}
			if (atWork < 2) != wantFree {
				t.Fatalf("%s: AtWork counts %d, which does not agree with the reservation", what, atWork)
			}
		}
	}
	s.LaunchStarted(ctx, a.ID, "aaaaaaaa")
	s.LaunchStarted(ctx, b.ID, "bbbbbbbb")
	check("both started, not seen since", false)
	s.SetLaunchSeen(ctx, a.ID, "", "working", "")
	s.SetLaunchSeen(ctx, b.ID, "", "blocked", "permission prompt")
	check("one at work, one waiting for the user", false)
	for _, over := range []string{"done", "failed", "stopped"} {
		s.SetLaunchSeen(ctx, a.ID, "", over, "")
		check("one is "+over, true)
	}
	s.SetLaunchSeen(ctx, a.ID, "", "working", "")
	check("set to work again by a further message", false)
	s.SetLaunchSeen(ctx, a.ID, "", LiveGone, "")
	check("one no longer listed", true)
	if open, _ := s.OpenLaunches(ctx); len(open) != 1 || open[0].RequestID != b.ID {
		t.Fatalf("a session that is gone is not asked about again: %+v", open)
	}

	// A start that was never settled holds its place for a while only.
	d, _ := reserve("d")
	check("a start under way", false)
	clock = clock.Add(StartingFor + time.Second)
	check("a start never settled, a while later", true)
	if open, _ := s.OpenLaunches(ctx); len(open) != 2 {
		t.Fatalf("an unsettled start stays open, to be settled from Claude Code's list: %+v", open)
	}
	// The check above reserved for c once more, after the clock moved on.
	if recent, _ := s.Launches(ctx, 2); len(recent) != 2 || recent[0].RequestID != c.ID {
		t.Fatalf("the most recent starts come first, and no more than asked for: %+v", recent)
	}
	if _, has, _ := s.LaunchOf(ctx, d.ID); !has {
		t.Fatal("the unsettled start is still on record")
	}
}

// Several processes ask at the same moment. For one request exactly one of
// them is the one to start the session; for different requests no more are
// reserved than the limit allows.
func TestSimultaneousStartsKeepToOnePerRequestAndToTheLimit(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	first := open(t, path)
	one := folderRequest(t, first, "one")
	const callers = 8
	var others []Request
	for i := 0; i < callers; i++ {
		others = append(others, folderRequest(t, first, fmt.Sprintf("other-%d", i)))
	}
	run := func(requestFor func(i int) string, limit int) (reserved, limited int) {
		var (
			wg sync.WaitGroup
			mu sync.Mutex
		)
		for i := 0; i < callers; i++ {
			s := open(t, path) // a separate handle stands in for a separate process
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, made, err := s.ReserveLaunch(ctx, Launch{RequestID: requestFor(i), Folder: "/work/forecast", Name: "n", By: claudeA}, limit)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case errors.Is(err, ErrStartLimit):
					limited++
				case err != nil:
					t.Errorf("simultaneous start: %v", err)
				case made:
					reserved++
				}
			}(i)
		}
		wg.Wait()
		return reserved, limited
	}
	if reserved, limited := run(func(int) string { return one.ID }, callers); reserved != 1 || limited != 0 {
		t.Fatalf("for one request want exactly one reservation, got %d (and %d at the limit)", reserved, limited)
	}
	// One place is taken by the start above; two are left of three.
	if reserved, limited := run(func(i int) string { return others[i].ID }, 3); reserved != 2 || limited != callers-2 {
		t.Fatalf("for %d requests and two free places want 2 reserved and %d refused, got %d and %d", callers, callers-2, reserved, limited)
	}
}

// Outstanding finds the request a repeated ask would come back to, also once
// a chat has taken it from its folder, and changes nothing.
func TestOutstandingFindsTheRequestARepeatedAskComesBackTo(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	folder := FolderParty("/work/forecast")
	if _, found, err := s.Outstanding(ctx, claudeA, folder, "Run it.", nil); err != nil || found {
		t.Fatalf("nothing is outstanding yet: %v, %v", found, err)
	}
	request, _, err := s.CreatePlainRequest(ctx, claudeA, folder, "/work/shop", "Run it.", nil, OnReplyWake)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkQueued(ctx, request.ID, "test"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		asker Party
		body  string
		want  bool
	}{{claudeA, "Run it.", true}, {claudeB, "Run it.", false}, {claudeA, "Run it again.", false}} {
		if earlier, found, _ := s.Outstanding(ctx, c.asker, folder, c.body, nil); found != c.want || (found && earlier.ID != request.ID) {
			t.Fatalf("for %s asking %q: found %v, want %v", c.asker, c.body, found, c.want)
		}
	}
	if _, err := s.Take(ctx, request.ID, claudeB, false); err != nil {
		t.Fatal(err)
	}
	if earlier, found, _ := s.Outstanding(ctx, claudeA, folder, "Run it.", nil); !found || earlier.ID != request.ID {
		t.Fatal("a request a chat has taken is still the one a repeated ask comes back to")
	}
	if requests, _, _ := s.Counts(ctx); requests != 1 {
		t.Fatalf("looking creates nothing: %d requests", requests)
	}
}
