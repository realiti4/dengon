// Package ui is a window on what Dengon has recorded on this computer: the
// chats it has seen, the messages that passed between them, and where the
// tool refused a call. It is a small web page served to this computer only.
//
// It shows and never changes anything: it has no way to send, answer, name
// or delete. What it shows is what is in the store, which includes the text
// of messages and answers, so it is reachable only from this computer and
// only with the address that was printed when it was started.
package ui

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/realiti4/dengon/internal/store"
)

//go:embed page.html
var pageSource string

var page = template.Must(template.New("page").Parse(pageSource))

// Config is what the window needs to know.
type Config struct {
	Store *store.Store
	// Machine is this computer's name, shown in the heading.
	Machine string
	// DataDir is where the record of calls is kept.
	DataDir string
	// Token is the secret part of the address. A request without it is
	// answered as if there were nothing here.
	Token string
	// Titles and ClaudeTitle give the titles of chats, for display only. Either
	// may be nil.
	Titles      func(ctx context.Context, threads []string) map[string]string
	ClaudeTitle func(project, session string) string
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// runningWithin is how recently a Claude chat's server has to have reported
// for the chat to be shown as running.
const runningWithin = 3 * time.Minute

// shown is how many messages the window lists, newest first.
const shown = 60

// Handler serves the window.
func Handler(cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	w := &window{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("/"+cfg.Token+"/", func(rw http.ResponseWriter, r *http.Request) { w.serve(rw, r, "page") })
	mux.HandleFunc("/"+cfg.Token+"/view", func(rw http.ResponseWriter, r *http.Request) { w.serve(rw, r, "view") })
	return guard(mux)
}

// guard lets through only what a person's own browser on this computer
// sends when they open the printed address: a read, addressed to this
// computer by a loopback name. Anything else is refused. The check of the
// name matters because a page on the web can make a browser send requests to
// this computer under a name of its own choosing.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(rw, "this page is served to this computer only", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(rw, "this page only shows; it changes nothing", http.StatusMethodNotAllowed)
			return
		}
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'")
		next.ServeHTTP(rw, r)
	})
}

type window struct {
	cfg Config

	mu          sync.Mutex
	codexTitles map[string]string
	codexAt     time.Time
}

func (w *window) serve(rw http.ResponseWriter, r *http.Request, name string) {
	rest := strings.TrimPrefix(r.URL.Path, "/"+w.cfg.Token+"/")
	if rest != "" && rest != "view" {
		http.NotFound(rw, r)
		return
	}
	view, err := w.build(r.Context())
	if err != nil {
		http.Error(rw, "the store could not be read: "+err.Error(), http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = page.ExecuteTemplate(rw, name, view)
}

// The rows of the page. Every text in them is escaped by the template.
type (
	chatRow struct {
		Label, Name, Title, Editor, Project, Folder, Machine, State, ID string
		Running                                                         bool
	}
	stepRow    struct{ When, What string }
	fileRow    struct{ Path, Revision string }
	answerRow  struct{ When, From, Body string }
	messageRow struct {
		ID, When, From, To, Kind, Status, Tone, FirstLine, Body string
		Files                                                   []fileRow
		Steps                                                   []stepRow
		Answer                                                  *answerRow
	}
	refusalRow struct {
		Reason, Tool, Project string
		Count                 int
	}
	pageView struct {
		Machine, Now  string
		Chats         []chatRow
		Messages      []messageRow
		Refusals      []refusalRow
		Calls         int
		CallsRecorded bool
		Older         int
	}
)

func (w *window) build(ctx context.Context) (pageView, error) {
	now := w.cfg.Now()
	view := pageView{Machine: w.cfg.Machine, Now: now.Format("15:04:05")}

	claude, err := w.cfg.Store.Seen(ctx, "claude", "", time.Time{})
	if err != nil {
		return view, err
	}
	codex, err := w.cfg.Store.Seen(ctx, "codex", "", time.Time{})
	if err != nil {
		return view, err
	}
	titles := w.titlesOfCodex(ctx, codex)
	labels := map[store.Party]string{}
	for _, chat := range append(claude, codex...) {
		row := chatRow{ID: chat.Party.String(), Editor: "Claude", Project: filepath.Base(chat.Project), Folder: chat.Project, Machine: chat.Machine}
		if names, _ := w.cfg.Store.NamesOf(ctx, chat.Party); len(names) > 0 {
			row.Name = strings.Join(names, ", ")
		}
		if chat.Party.Host == "codex" {
			row.Editor, row.Title = "Codex", titles[chat.Party.Session]
			row.State = "last turn " + ago(now, chat.LastSeen)
		} else {
			if w.cfg.ClaudeTitle != nil {
				row.Title = w.cfg.ClaudeTitle(chat.Project, chat.Party.Session)
			}
			row.Running = now.Sub(chat.LastSeen) <= runningWithin
			row.State = "last seen running " + ago(now, chat.LastSeen)
			if row.Running {
				row.State = "seen running in the last three minutes"
			}
		}
		row.Label = label(row)
		labels[chat.Party] = row.Label
		// A Claude chat that is not running and has neither name nor title is
		// one of many forgotten ones; it stays out of the list of chats, and
		// still has a label if a message mentions it.
		if chat.Party.Host == "claude" && !row.Running && row.Name == "" && row.Title == "" {
			view.Older++
			continue
		}
		view.Chats = append(view.Chats, row)
	}
	sort.SliceStable(view.Chats, func(i, j int) bool { return view.Chats[i].Running && !view.Chats[j].Running })

	requests, err := w.cfg.Store.List(ctx, shown)
	if err != nil {
		return view, err
	}
	who := func(p store.Party) string {
		if p.Host == store.HostFolder {
			return "the folder " + filepath.Base(p.Session)
		}
		if l := labels[p]; l != "" {
			return l
		}
		return p.String()
	}
	for _, r := range requests {
		row := messageRow{ID: r.ID, When: stamp(now, r.CreatedAt), From: who(r.Asker), To: who(r.Reviewer), FirstLine: firstLine(r.Body), Body: r.Body}
		// A message left for a folder shows the folder also once a chat has
		// taken it, since that is where it was sent.
		if r.Folder != "" && r.Reviewer.Host != store.HostFolder {
			row.To += " (from the folder " + filepath.Base(r.Folder) + ")"
		}
		row.Kind = kindOf(r)
		row.Status, row.Tone = statusOf(r)
		for _, f := range r.Files {
			row.Files = append(row.Files, fileRow{Path: f.Path, Revision: short(f.SHA256)})
		}
		steps, _ := w.cfg.Store.Receipts(ctx, r.ID)
		if r.Answer != nil {
			row.Answer = &answerRow{When: stamp(now, r.Answer.CreatedAt), From: who(r.Answer.From), Body: r.Answer.Body}
			more, _ := w.cfg.Store.Receipts(ctx, r.Answer.ID)
			steps = append(steps, more...)
			sort.SliceStable(steps, func(i, j int) bool { return steps[i].At.Before(steps[j].At) })
		}
		for _, s := range steps {
			row.Steps = append(row.Steps, stepRow{When: s.At.Format("15:04:05"), What: stepText(s)})
		}
		view.Messages = append(view.Messages, row)
	}
	view.Refusals, view.Calls, view.CallsRecorded = refusals(filepath.Join(w.cfg.DataDir, "calls.log"), now.Add(-7*24*time.Hour))
	return view, nil
}

// titlesOfCodex asks Codex for titles, and not more often than once a minute:
// the answer changes rarely and asking starts a program.
func (w *window) titlesOfCodex(ctx context.Context, chats []store.Presence) map[string]string {
	if w.cfg.Titles == nil || len(chats) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.codexTitles != nil && w.cfg.Now().Sub(w.codexAt) < time.Minute {
		return w.codexTitles
	}
	threads := make([]string, 0, len(chats))
	for _, chat := range chats {
		threads = append(threads, chat.Party.Session)
	}
	w.codexTitles, w.codexAt = w.cfg.Titles(ctx, threads), w.cfg.Now()
	return w.codexTitles
}

// label is what a chat is called on the page: the user's name for it, else
// its title, else its project and editor.
func label(c chatRow) string {
	switch {
	case c.Name != "":
		return c.Name
	case c.Title != "":
		return c.Title
	}
	return c.Editor + " chat in " + c.Project
}

func kindOf(r store.Request) string {
	switch {
	case r.Note:
		return "note"
	case r.Authorised:
		return "with your go-ahead"
	case r.Held:
		return "answer held"
	}
	return "tell me when answered"
}

// statusOf says how far a request has got, claiming no more than was
// recorded, and whether that is settled, under way or needs a look.
func statusOf(r store.Request) (text, tone string) {
	switch {
	case r.Answer != nil && r.Shown:
		return "answered, and the asking chat has it", "done"
	case r.Answer != nil && r.Held:
		return "answered, waiting to be opened", "wait"
	case r.Answer != nil:
		return "answered, on its way to the asking chat", "wait"
	case r.Withdrawn:
		return "withdrawn by its sender", "done"
	case r.Reviewer.Host == store.HostFolder && r.Queued:
		return "waiting in the folder, taken by no chat", "wait"
	case r.Note && r.Presented:
		return "delivered", "done"
	case r.Presented && r.Folder != "":
		return "taken by a chat, no answer yet", "wait"
	case r.Presented:
		return "in the other chat, no answer yet", "wait"
	case r.PresentState == "presenting":
		return "delivery uncertain", "look"
	case r.SendState == "submitting":
		return "send started, outcome not known", "look"
	case r.SendState == "submit_failed":
		return "could not be sent", "look"
	case r.Queued:
		return "on its way, not yet in the other chat", "wait"
	}
	return "stored, not sent", "look"
}

func stepText(s store.Receipt) string {
	what := map[string]string{
		"stored": "stored", "submitting": "send started", "submitted": "handed to the delivery route", "submit_failed": "send failed",
		"presenting": "posting into the chat started", "presented": "entered the other chat", "present_failed": "posting failed",
		"posting": "handing the answer over started", "post_failed": "handing the answer over failed", "shown": "answer handed to the asking chat",
		"notify_requested": "asked to be told when answered",
		"taken":            "taken", "withdrawn": "withdrawn by its sender",
		"session_started": "a session was started for it", "session_start_failed": "no session was started",
	}[s.State]
	if what == "" {
		what = s.State
	}
	if (s.State == "shown" || s.State == "taken" || s.State == "session_started") && s.Detail != "" {
		what += " (" + s.Detail + ")"
	}
	if strings.HasSuffix(s.State, "_failed") && s.Detail != "" {
		what += ": " + s.Detail
	}
	return what
}

// refusals reads the record of calls and counts, for the calls since the
// given time, how often the tool refused and why. The record holds reasons as
// fixed words and nothing that anybody wrote.
func refusals(path string, since time.Time) (rows []refusalRow, calls int, recorded bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, false
	}
	defer file.Close()
	counts := map[refusalRow]int{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		var entry struct {
			At      string `json:"at"`
			Tool    string `json:"tool"`
			Project string `json:"project"`
			Refused bool   `json:"refused"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil {
			continue
		}
		if at, err := time.ParseInLocation("2006-01-02 15:04:05", entry.At, time.Local); err != nil || at.Before(since) {
			continue
		}
		calls++
		if entry.Refused {
			counts[refusalRow{Reason: strings.ReplaceAll(entry.Reason, "_", " "), Tool: entry.Tool, Project: entry.Project}]++
		}
	}
	for row, n := range counts {
		row.Count = n
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		return rows[i].Reason+rows[i].Project < rows[j].Reason+rows[j].Project
	})
	return rows, calls, true
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 140 {
		line = line[:140] + "…"
	}
	return line
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// stamp is a time for a row: the clock time today, the date before that.
func stamp(now, t time.Time) string {
	t = t.Local()
	if y, m, d := now.Local().Date(); t.Year() == y && t.Month() == m && t.Day() == d {
		return t.Format("15:04")
	}
	return t.Format("2 Jan 15:04")
}

// ago says roughly how long ago something was.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	}
	return plural(int(d.Hours()/24), "day") + " ago"
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}
