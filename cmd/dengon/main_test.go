package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/realiti4/dengon/internal/store"
)

// output runs the program with the given arguments and returns what it
// printed.
func output(t *testing.T, args ...string) (string, error) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	runErr := run(args)
	os.Stdout = stdout
	write.Close()
	printed, _ := io.ReadAll(read)
	return string(printed), runErr
}

// asThePerson makes the test stand for the user at a terminal of their own,
// or for an agent's shell.
func asThePerson(t *testing.T, terminal bool, agentShell string) {
	t.Helper()
	for _, name := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SANDBOX"} {
		t.Setenv(name, "")
	}
	if agentShell != "" {
		t.Setenv(agentShell, "1")
	}
	was := atTerminal
	atTerminal = func() bool { return terminal }
	t.Cleanup(func() { atTerminal = was })
}

func allowances(t *testing.T, home string) []store.Allowance {
	t.Helper()
	st, err := store.Open(filepath.Join(home, "dengon.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	all, err := st.Allowances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// Where sessions may be started is for the user to say, at a terminal. Run
// by an agent, or without a terminal, the command changes nothing.
func TestAllowingAFolderIsForThePersonAtATerminal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DENGON_HOME", home)
	t.Setenv("DENGON_CLAUDE", filepath.Join(home, "no-claude-here"))
	projects, _ := filepath.EvalSymlinks(t.TempDir())
	billing := filepath.Join(projects, "billing")
	if err := os.Mkdir(billing, 0o755); err != nil {
		t.Fatal(err)
	}

	asThePerson(t, false, "")
	if _, err := output(t, "start", "allow", projects); err == nil || !strings.Contains(err.Error(), "not run at a terminal") {
		t.Fatalf("without a terminal nothing is allowed, got %v", err)
	}
	for _, shell := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SANDBOX"} {
		asThePerson(t, true, shell)
		if _, err := output(t, "start", "allow", projects); err == nil || !strings.Contains(err.Error(), "inside an agent's shell") {
			t.Fatalf("inside an agent's shell (%s) nothing is allowed, even with a terminal, got %v", shell, err)
		}
	}
	if all := allowances(t, home); len(all) != 0 {
		t.Fatalf("the refused commands recorded something: %+v", all)
	}

	asThePerson(t, true, "")
	// What cannot be allowed.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"start", "allow"}, "name the folder"},
		{[]string{"start", "allow", filepath.Join(projects, "missing")}, "is not a folder on this computer"},
		{[]string{"start", "allow", projects, "--mode", "bypassPermissions"}, "does not start sessions that skip every permission check"},
		{[]string{"start", "allow", projects, "--mode", "fast"}, "is not a permission mode"},
		{[]string{"start", "allow", projects, billing}, "one folder at a time"},
		{[]string{"start", "allow", projects, "--force"}, "unknown option --force"},
		{[]string{"start", "permit", projects}, "unknown: dengon start permit"},
	} {
		if _, err := output(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: want %q, got %v", c.args, c.want, err)
		}
	}
	if all := allowances(t, home); len(all) != 0 {
		t.Fatalf("the refused commands recorded something: %+v", all)
	}

	// Allowed, with the mode after the folder, as a person types it.
	printed, err := output(t, "start", "allow", projects, "--mode", "auto")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Sessions may now be started in:\n\n  " + projects + "\n  and every folder below it", "Permission mode of the sessions started there: auto", "dengon start revoke " + projects} {
		if !strings.Contains(printed, want) {
			t.Fatalf("the confirmation lacks %q:\n%s", want, printed)
		}
	}
	if printed, err = output(t, "start", "allow", "--mode=plan", billing); err != nil {
		t.Fatal(err)
	}
	if all := allowances(t, home); len(all) != 2 || all[0].Folder != projects || all[0].Mode != "auto" || all[1].Folder != billing || all[1].Mode != "plan" {
		t.Fatalf("want the two allowances as typed, got %+v", all)
	}
	if printed, err = output(t, "start"); err != nil || !strings.Contains(printed, projects+" (permission mode auto), allowed ") || !strings.Contains(printed, billing+" (permission mode plan), allowed ") {
		t.Fatalf("the list shows what is allowed: %v\n%s", err, printed)
	}

	// Taking back needs no terminal: it only closes. Taking back the
	// narrower one says what the wider one still allows, and with which mode.
	asThePerson(t, false, "CLAUDECODE")
	printed, err = output(t, "start", "revoke", billing)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The allowance for " + billing + " is removed.", "Sessions can still be started there: " + projects + " is allowed (permission mode auto). Revoke that as well to close it.", "already started keep running"} {
		if !strings.Contains(printed, want) {
			t.Fatalf("taking back the narrower allowance lacks %q:\n%s", want, printed)
		}
	}
	if printed, _ = output(t, "start", "revoke", billing); !strings.Contains(printed, "Nothing was recorded for "+billing+" itself") || !strings.Contains(printed, "Sessions can still be started there") {
		t.Fatalf("taking back what is not there says so, and what still applies:\n%s", printed)
	}
	// Taking back the wider one says what stays allowed below it.
	asThePerson(t, true, "")
	if _, err := output(t, "start", "allow", billing); err != nil {
		t.Fatal(err)
	}
	printed, _ = output(t, "start", "revoke", projects)
	if !strings.Contains(printed, "The allowance for "+projects+" is removed.") || !strings.Contains(printed, "Still allowed below it, by a record of its own: "+billing) || strings.Contains(printed, "Sessions can still be started there") {
		t.Fatalf("taking back the wider allowance:\n%s", printed)
	}
	if all := allowances(t, home); len(all) != 1 || all[0].Folder != billing || all[0].Mode != "" {
		t.Fatalf("want the one narrower allowance left, with no mode: %+v", all)
	}
	if printed, _ = output(t, "start"); strings.Contains(printed, "asked for") {
		t.Fatalf("with no session started, none is listed:\n%s", printed)
	}
}
