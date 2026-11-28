// Command dengon is the single Dengon binary.
//
//	dengon setup [--dry-run]         install for Claude Code and Codex; --remove undoes it
//	dengon mcp --host claude|codex   run the MCP server an agent chat starts
//	dengon hook codex                handle one editor hook event (JSON on standard input)
//	dengon grant                     record the human's go-ahead (run by the review commands)
//	dengon ui                           open a window on the chats and messages recorded here
//	dengon pair                      show which reviewer each chat uses, and the chats seen
//	dengon list                      show recent review requests
//	dengon version
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/realiti4/dengon/internal/claude"
	"github.com/realiti4/dengon/internal/codex"
	"github.com/realiti4/dengon/internal/hook"
	"github.com/realiti4/dengon/internal/server"
	"github.com/realiti4/dengon/internal/setup"
	"github.com/realiti4/dengon/internal/store"
	"github.com/realiti4/dengon/internal/ui"
)

// version is the release this program was built as. A release build sets it
// from the tag; a build from the source tree keeps the value written here.
var version = "0.1.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "dengon:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("missing command: setup, ui, pair, list or version")
	}
	switch args[0] {
	case "mcp":
		return runMCP(args[1:])
	case "list":
		return runList(args[1:])
	case "grant":
		return runGrant(args[1:])
	case "hook":
		return runHook(args[1:])
	case "setup":
		return runSetup(args[1:])
	case "ui":
		return runUI(args[1:])
	case "pair":
		return runPair(args[1:])
	case "version", "--version":
		fmt.Println(version + buildIdentity())
		return nil
	}
	return fmt.Errorf("unknown command %q: expected setup, ui, pair, list or version", args[0])
}

// buildIdentity says which commit the program was built from, so an installed
// copy can be matched to the code that was reviewed. It says "modified" when
// the build included changes that were not committed.
func buildIdentity() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	revision, modified := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return ""
	}
	if len(revision) > 7 {
		revision = revision[:7]
	}
	if modified {
		return " (commit " + revision + ", modified)"
	}
	return " (commit " + revision + ")"
}

// machineName is how this computer is named wherever a chat is described.
func machineName() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}

// defaultDB is one database per machine, shared by every project.
func defaultDB() (string, error) {
	if dir := os.Getenv("DENGON_HOME"); dir != "" {
		return filepath.Join(dir, "dengon.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home folder: %w", err)
	}
	return filepath.Join(home, ".dengon", "dengon.db"), nil
}

func openStore(path string) (*store.Store, error) {
	if path == "" {
		var err error
		if path, err = defaultDB(); err != nil {
			return nil, err
		}
	}
	return store.Open(path)
}

func runMCP(args []string) error {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	host := flags.String("host", "", "the editor that starts this server: claude or codex")
	db := flags.String("db", "", "database file (default ~/.dengon/dengon.db)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *host != "claude" && *host != "codex" {
		return fmt.Errorf("--host must be claude or codex, got %q", *host)
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()

	project := os.Getenv("CLAUDE_PROJECT_DIR")
	if project == "" {
		project, _ = os.Getwd()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	dbPath := *db
	if dbPath == "" {
		if dbPath, err = defaultDB(); err != nil {
			return err
		}
	}
	dataDir := filepath.Dir(dbPath)
	if err := server.EnsureReviewNote(dataDir); err != nil {
		fmt.Fprintln(os.Stderr, "dengon: the default review note could not be written:", err)
	}
	cfg := server.Config{
		Host: *host, Store: st, Getenv: os.Getenv, Project: project, Version: version,
		Queue: codex.Queue, DataDir: dataDir, Machine: machineName(), Titles: codex.Titles,
	}
	// Titles of Claude chats, for the lists a person chooses from. They come
	// from Claude Code's own records and are only ever shown.
	if home, err := os.UserHomeDir(); err == nil {
		config := claude.ConfigDir(os.Getenv, home)
		cfg.ClaudeTitle = func(project, session string) string { return claude.Title(config, project, session) }
	}
	// One line per tool call, for seeing how the tool does in real use.
	cfg.Trace = func(record map[string]any) {
		record["at"] = time.Now().Format("2006-01-02 15:04:05")
		if line, err := json.Marshal(record); err == nil {
			appendLog(filepath.Join(dataDir, "calls.log"), string(line))
		}
	}
	if *host == "claude" {
		// A Claude chat hands its own inbox address to the processes it starts.
		// With it, an answer is posted into the chat as soon as it is recorded.
		socket, token := os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), os.Getenv("CLAUDE_CODE_MESSAGING_TOKEN")
		if socket != "" {
			cfg.Post = func(text string) error { return claude.Post(socket, token, text) }
		}
	}
	// Every server serves: a Claude chat's own deliveries, and for all of
	// them the answers that Codex chats asked to be told about.
	go server.RunDelivery(ctx, cfg, time.Second)
	srv := server.New(cfg)
	// Standard output carries the protocol, so nothing else may be printed there.
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func runList(args []string) error {
	flags := flag.NewFlagSet("list", flag.ContinueOnError)
	db := flags.String("db", "", "database file (default ~/.dengon/dengon.db)")
	limit := flags.Int("n", 20, "how many requests to show")
	if err := flags.Parse(args); err != nil {
		return err
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	requests, err := st.List(context.Background(), *limit)
	if err != nil {
		return err
	}
	if len(requests) == 0 {
		fmt.Println("No review requests yet.")
		return nil
	}
	for _, r := range requests {
		// Each state says only what was observed. "Handed to the asker's chat"
		// means the answer was written into that chat or returned to it, not
		// that a person read it.
		state := "stored, not sent"
		switch {
		case r.Answer != nil && r.Shown:
			state = "answered, handed to the asker's chat"
		case r.Answer != nil:
			state = "answered, not yet handed to the asker's chat"
		case r.Presented:
			state = "in the reviewer's chat, not answered yet"
		case r.Queued:
			state = "queued, not yet picked up by the reviewer's chat"
		case r.SendState == "submitting":
			state = "send started, outcome not known"
		case r.SendState == "submit_failed":
			state = "could not be queued"
		}
		fmt.Printf("%s  %s  %s\n  from %s\n  to   %s\n  %s\n",
			r.ID, r.CreatedAt.Local().Format("2006-01-02 15:04:05"), state, r.Asker, r.Reviewer, firstLine(r.Body))
	}
	return nil
}

// runGrant records the human's go-ahead for one review from the current chat.
//
// It is run by the review slash command at the moment the human invokes it.
// That command file is marked as not invocable by the model, and the same
// text arriving in a message from another agent runs nothing, so this is the
// one step in a review that an agent's message cannot trigger.
//
// It is a guard against loops and mistakes, not a security boundary: a
// program running as the same user, including an agent with a shell, could
// run this command too. The record shows when each grant was made. It cannot
// show who ran the command, and must not be read as proof of human approval.
//
// Whatever it prints becomes part of the prompt the command expands to, so
// the outcome is stated in one plain line either way and it never fails.
func runGrant(args []string) error {
	flags := flag.NewFlagSet("grant", flag.ContinueOnError)
	host := flags.String("host", "claude", "the editor the command runs in")
	db := flags.String("db", "", "database file (default ~/.dengon/dengon.db)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	const notGranted = "Dengon: no review was authorised (%s). Tell the user; do not send anything."
	if *host != "claude" {
		fmt.Printf(notGranted+"\n", "only Claude chats can ask for reviews in this build")
		return nil
	}
	session := os.Getenv("CLAUDE_CODE_SESSION_ID")
	if session == "" {
		fmt.Printf(notGranted+"\n", "the editor did not say which chat this is")
		return nil
	}
	st, err := openStore(*db)
	if err != nil {
		fmt.Printf(notGranted+"\n", "the store could not be opened")
		return nil
	}
	defer st.Close()
	grant, err := st.AddGrant(context.Background(), store.Party{Host: *host, Session: session}, "review-command")
	if err != nil {
		fmt.Printf(notGranted+"\n", "the go-ahead could not be recorded")
		return nil
	}
	// The code names this go-ahead. Only the request that carries it can use
	// it, so a different question asked meanwhile cannot take it by accident.
	fmt.Printf("Dengon: the user authorised one review from this chat. Go-ahead code: %s. It is valid for %d minutes and for one request.\n",
		grant.ID, int(store.GrantLifetime.Minutes()))
	return nil
}

// runUI serves the window on what this computer has recorded, to this
// computer only, until it is interrupted.
//
// The address has a part that is made up anew each time. The page shows the
// text of messages, and a web page elsewhere must not be able to guess where
// to ask this computer's browser for it.
func runUI(args []string) error {
	flags := flag.NewFlagSet("ui", flag.ContinueOnError)
	port := flags.Int("port", 0, "the port to serve on (default: any free one)")
	db := flags.String("db", "", "database file (default ~/.dengon/dengon.db)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dbPath := *db
	if dbPath == "" {
		var err error
		if dbPath, err = defaultDB(); err != nil {
			return err
		}
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	secret := make([]byte, 12)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	cfg := ui.Config{Store: st, Machine: machineName(), DataDir: filepath.Dir(dbPath), Token: hex.EncodeToString(secret), Titles: codex.Titles}
	if home, err := os.UserHomeDir(); err == nil {
		config := claude.ConfigDir(os.Getenv, home)
		cfg.ClaudeTitle = func(project, session string) string { return claude.Title(config, project, session) }
	}
	// Loopback only: the page is for this computer and nobody else.
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	fmt.Printf("Dengon's window is open at:\n\n  http://%s/%s/\n\n"+
		"Open that address in a browser on this computer. It shows the chats and messages recorded here and changes nothing.\n"+
		"The address works until this command is stopped (Ctrl-C), and is different each time.\n", listener.Addr(), cfg.Token)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	server := &http.Server{Handler: ui.Handler(cfg), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// runSetup installs Dengon for both editors, or removes it.
func runSetup(args []string) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	dryRun := flags.Bool("dry-run", false, "print what would be done and change nothing")
	remove := flags.Bool("remove", false, "undo the installation")
	if err := flags.Parse(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("find home folder: %w", err)
	}
	source, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(source); err == nil {
		source = resolved
	}
	setup.DefaultNote = server.DefaultReviewNote
	warning := ""
	if strings.Contains(buildIdentity(), "modified") {
		warning = "this copy of the program was built with changes that were not committed, so once installed it cannot be matched to a commit. Build it again from a clean checkout to avoid that."
	}
	return setup.Run(setup.Options{
		Warning: warning,
		Home:    home, Source: source, DryRun: *dryRun, Remove: *remove, Out: os.Stdout,
		LookPath: exec.LookPath,
		Run: func(name string, args ...string) (string, error) {
			output, err := exec.Command(name, args...).CombinedOutput()
			if err != nil {
				return string(output), fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), strings.TrimSpace(string(output)))
			}
			return string(output), nil
		},
		Now: time.Now,
	})
}

// runHook handles one editor hook event. The editor writes the event as JSON
// to standard input. The command line is the same for every event, so the
// hook definition the human approves in the editor never has to change.
//
// A hook must never get in the way of the chat it is attached to, so this
// always exits successfully and prints only what the editor requires.
func runHook(args []string) error {
	if len(args) == 0 || args[0] != "codex" {
		return errors.New("usage: dengon hook codex")
	}
	// Codex runs this command and hands it one event to read. Typed at a
	// terminal it has nothing to read and would wait for input without a
	// word, which looks like a program that hangs. So it says what it is.
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "This command is run by Codex, not by hand: Codex gives it one event to read each time a chat starts, receives a prompt or finishes a turn.\n"+
			"Typed here it has nothing to do, and nothing is wrong.\n"+
			"To approve the hooks, run `codex` in a terminal and type /hooks. To see that they fire, look at the last lines of the hook log in the data folder (hooks.log).")
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 8<<20))
	trace := map[string]any{"host": "codex", "did": "the store could not be opened"}
	stdout := ""
	if st, err := openStore(""); err == nil {
		outcome := hook.Codex(context.Background(), st, machineName(), raw)
		st.Close()
		trace, stdout = outcome.Trace, outcome.Stdout
	}
	trace["at"] = time.Now().Format("2006-01-02 15:04:05")
	appendHookLog(hook.Describe(trace))
	// The end of a turn may just have recorded an answer that a Codex chat
	// asked to be told about. Nothing else is watching for that chat.
	if dbPath, err := defaultDB(); err == nil {
		if st, err := openStore(""); err == nil {
			server.DeliverToCodex(context.Background(), server.Config{
				Host: "codex", Store: st, Getenv: os.Getenv, Queue: codex.Queue,
				DataDir: filepath.Dir(dbPath), Machine: machineName(), Titles: codex.Titles,
			})
			st.Close()
		}
	}
	fmt.Print(stdout)
	return nil
}

// appendHookLog keeps a short diagnostic record of hook events: names, ids and
// lengths, never the text of a prompt or an answer. It is trimmed when it
// grows, so it cannot fill the disk.
func appendHookLog(line string) {
	dbPath, err := defaultDB()
	if err != nil {
		return
	}
	appendLog(filepath.Join(filepath.Dir(dbPath), "hooks.log"), line)
}

// appendLog adds one line to a diagnostic log and keeps the log from growing
// without end: past a megabyte the log is set aside as ".old", replacing the
// one set aside before.
func appendLog(path, line string) {
	if info, err := os.Stat(path); err == nil && info.Size() > 1<<20 {
		_ = os.Rename(path, path+".old")
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.WriteString(line + "\n")
}

// runPair shows the human which reviewer each asking chat uses, and which
// Codex chats have been seen at work in the current folder.
func runPair(args []string) error {
	flags := flag.NewFlagSet("pair", flag.ContinueOnError)
	db := flags.String("db", "", "database file (default ~/.dengon/dengon.db)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	pairs, err := st.Pairs(ctx)
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		fmt.Println("No chat is paired with a reviewer yet.")
	} else {
		askers := make([]string, 0, len(pairs))
		byName := map[string]store.Party{}
		for asker, reviewer := range pairs {
			askers = append(askers, asker.String())
			byName[asker.String()] = reviewer
		}
		sort.Strings(askers)
		fmt.Println("Pairings:")
		for _, asker := range askers {
			fmt.Printf("  %s  asks  %s\n", asker, byName[asker])
		}
	}
	project, _ := os.Getwd()
	seen, err := st.Seen(ctx, "codex", project, time.Time{})
	if err != nil {
		return err
	}
	if len(seen) == 0 {
		fmt.Printf("No Codex chat has been seen in %s yet. A chat is seen when it has a turn, not when it is merely open.\n", project)
		return nil
	}
	fmt.Printf("Codex chats seen in %s, most recently seen first:\n", project)
	threads := make([]string, 0, len(seen))
	for _, chat := range seen {
		threads = append(threads, chat.Party.Session)
	}
	titles := codex.Titles(ctx, threads)
	for _, chat := range seen {
		title := titles[chat.Party.Session]
		if title == "" {
			title = "(no title)"
		}
		on := ""
		if chat.Machine != "" {
			on = " on " + chat.Machine
		}
		fmt.Printf("  %s\n    %s%s, last seen %s\n", title, chat.Party, on, chat.LastSeen.Local().Format("2006-01-02 15:04:05"))
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 100 {
		line = line[:100] + "…"
	}
	return line
}
