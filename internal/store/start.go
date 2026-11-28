package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// A request that waits for a project folder can have a session started for
// it: a Claude Code session in that folder, in the background, whose first
// step is to take the request. Two things are kept here for that. The folders
// in which the user has allowed sessions to be started, and one record for
// each start, which is what keeps a request from getting two sessions and
// the computer from getting too many at once.

// StartLimit is how many started sessions may be at work at the same time,
// on this computer, whichever chats asked for them.
const StartLimit = 3

// StartingFor is how long a start whose outcome was not recorded counts as
// under way. The command that starts a session returns within seconds; after
// this long, whether the session exists is read from Claude Code's own list.
const StartingFor = time.Minute

// ErrStartLimit means StartLimit started sessions are at work already.
var ErrStartLimit = errors.New("too many started sessions are at work")

const startSchema = `
CREATE TABLE IF NOT EXISTS start_allowed (
  folder     TEXT PRIMARY KEY,
  mode       TEXT NOT NULL DEFAULT '',
  allowed_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS launches (
  request_id  TEXT PRIMARY KEY REFERENCES messages(id),
  folder      TEXT NOT NULL,
  name        TEXT NOT NULL,
  session     TEXT NOT NULL DEFAULT '',
  chat        TEXT NOT NULL DEFAULT '',
  state       TEXT NOT NULL CHECK (state IN ('starting', 'started', 'failed')),
  detail      TEXT NOT NULL DEFAULT '',
  live        TEXT NOT NULL DEFAULT '',
  waiting_for TEXT NOT NULL DEFAULT '',
  model       TEXT NOT NULL DEFAULT '',
  effort      TEXT NOT NULL DEFAULT '',
  mode        TEXT NOT NULL DEFAULT '',
  by_host     TEXT NOT NULL,
  by_session  TEXT NOT NULL,
  created_ms  INTEGER NOT NULL
);
`

// Allowance says that sessions may be started in a folder and in every
// folder below it.
type Allowance struct {
	Folder string
	// Mode is the permission mode sessions started there are given. Empty
	// means none is passed, and the project's own setting applies.
	Mode string
	At   time.Time
}

// Covers reports whether path is folder itself or lies below it. Both are
// compared as written, part by part, so /work/api does not cover
// /work/api-old. The caller passes paths with links already followed.
func Covers(folder, path string) bool {
	if folder == path {
		return true
	}
	separator := string(filepath.Separator)
	return strings.HasPrefix(path, strings.TrimSuffix(folder, separator)+separator)
}

// AllowStart records that sessions may be started in a folder and below it.
// Allowing a folder again replaces its mode.
func (s *Store) AllowStart(ctx context.Context, folder, mode string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO start_allowed (folder, mode, allowed_ms) VALUES (?, ?, ?)
		ON CONFLICT(folder) DO UPDATE SET mode = excluded.mode, allowed_ms = excluded.allowed_ms`,
		folder, mode, s.now().UnixMilli())
	return err
}

// RevokeStart removes the allowance recorded for exactly this folder, and
// reports whether there was one. An allowance for a folder above it, or for
// one below it, is a record of its own and stays.
func (s *Store) RevokeStart(ctx context.Context, folder string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM start_allowed WHERE folder = ?`, folder)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// Allowances returns every allowance, ordered by folder.
func (s *Store) Allowances(ctx context.Context) ([]Allowance, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT folder, mode, allowed_ms FROM start_allowed ORDER BY folder`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Allowance
	for rows.Next() {
		var a Allowance
		var ms int64
		if err := rows.Scan(&a.Folder, &a.Mode, &ms); err != nil {
			return nil, err
		}
		a.At = time.UnixMilli(ms)
		out = append(out, a)
	}
	return out, rows.Err()
}

// AllowanceFor returns the allowance that covers a folder. When several do,
// the one for the folder nearest to it decides, so a mode set for one
// project is not overruled by the mode of the folder all projects are in.
func (s *Store) AllowanceFor(ctx context.Context, folder string) (Allowance, bool, error) {
	all, err := s.Allowances(ctx)
	if err != nil {
		return Allowance{}, false, err
	}
	var nearest Allowance
	found := false
	for _, a := range all {
		if Covers(a.Folder, folder) && (!found || len(a.Folder) > len(nearest.Folder)) {
			nearest, found = a, true
		}
	}
	return nearest, found, nil
}

// The states of a start.
const (
	// LaunchStarting: the start was reserved and Claude Code is being asked,
	// or was asked and what it answered was never recorded.
	LaunchStarting = "starting"
	// LaunchStarted: Claude Code said it started the session.
	LaunchStarted = "started"
	// LaunchFailed: Claude Code refused, or lists no such session.
	LaunchFailed = "failed"
)

// LiveGone is what Launch.Live says when Claude Code no longer lists the
// session. Every other value is Claude Code's own word for its state.
const LiveGone = "gone"

// Launch is the record of one session started for one request.
type Launch struct {
	RequestID string
	Folder    string
	// Name is the name the session was given in Claude Code. It carries the
	// request's id, so a session whose start was never acknowledged can
	// still be found in Claude Code's list.
	Name string
	// Session is the short id Claude Code printed for the session, the one
	// its own commands take. Empty until the start is acknowledged.
	Session string
	// Chat is the session's chat id, as Claude Code's list gives it. It is
	// the id under which the session takes its request. Empty until the
	// session was seen in that list.
	Chat  string
	State string
	// Detail says why a start failed.
	Detail string
	// Live is how Claude Code said the session stands when it was last
	// asked: "working", "blocked" (it waits for the user), "done", "failed"
	// or "stopped", or LiveGone. Empty when it has not been asked since the
	// start. WaitingFor is what a blocked session waits for, in Claude
	// Code's words.
	Live       string
	WaitingFor string
	Model      string
	Effort     string
	Mode       string
	// By is the chat that asked for the start.
	By Party
	At time.Time
}

// AtWork reports whether a start takes one of the StartLimit places: a
// session that works or waits for the user, and a start that is under way.
// A session that has finished its turn, was stopped, or is no longer listed
// takes none.
func (l Launch) AtWork(now time.Time) bool {
	switch l.State {
	case LaunchStarting:
		return now.Sub(l.At) < StartingFor
	case LaunchStarted:
		return l.Live == "" || l.Live == "working" || l.Live == "blocked"
	}
	return false
}

const launchColumns = `request_id, folder, name, session, chat, state, detail, live, waiting_for, model, effort, mode, by_host, by_session, created_ms`

func scanLaunch(row rowScanner) (Launch, error) {
	var l Launch
	var ms int64
	if err := row.Scan(&l.RequestID, &l.Folder, &l.Name, &l.Session, &l.Chat, &l.State, &l.Detail, &l.Live, &l.WaitingFor,
		&l.Model, &l.Effort, &l.Mode, &l.By.Host, &l.By.Session, &ms); err != nil {
		return Launch{}, err
	}
	l.At = time.UnixMilli(ms)
	return l, nil
}

// ReserveLaunch claims the one start a request can have, before Claude Code
// is asked for it. The claim and the count of sessions at work are one step,
// so two chats cannot both take the last free place, and two calls for the
// same request cannot both start a session.
//
// It reports reserved when the caller is now the one to start the session.
// When the request has a start already, that start is returned and nothing
// is reserved; only a start that failed is given up for a new attempt, since
// a refusal is certain and trying again is safe. With limit sessions at work
// it returns ErrStartLimit and records nothing.
func (s *Store) ReserveLaunch(ctx context.Context, launch Launch, limit int) (current Launch, reserved bool, err error) {
	now := s.now()
	launch.State, launch.Session, launch.Chat, launch.Detail, launch.Live, launch.WaitingFor, launch.At = LaunchStarting, "", "", "", "", "", now
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Launch{}, false, err
	}
	defer tx.Rollback()
	// The row is written first: that takes the write lock, so the count
	// below cannot be overtaken by another process.
	written, err := tx.ExecContext(ctx, `
		INSERT INTO launches (`+launchColumns+`) VALUES (?, ?, ?, '', '', 'starting', '', '', '', ?, ?, ?, ?, ?, ?)
		ON CONFLICT(request_id) DO UPDATE SET
		  folder = excluded.folder, name = excluded.name, session = '', chat = '', state = 'starting', detail = '', live = '', waiting_for = '',
		  model = excluded.model, effort = excluded.effort, mode = excluded.mode,
		  by_host = excluded.by_host, by_session = excluded.by_session, created_ms = excluded.created_ms
		WHERE launches.state = 'failed'`,
		launch.RequestID, launch.Folder, launch.Name, launch.Model, launch.Effort, launch.Mode, launch.By.Host, launch.By.Session, now.UnixMilli())
	if err != nil {
		return Launch{}, false, fmt.Errorf("reserve start: %w", err)
	}
	if n, _ := written.RowsAffected(); n == 0 {
		existing, err := scanLaunch(tx.QueryRowContext(ctx, `SELECT `+launchColumns+` FROM launches WHERE request_id = ?`, launch.RequestID))
		return existing, false, err
	}
	var atWork int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM launches
		WHERE request_id != ?
		  AND ((state = 'starting' AND created_ms > ?) OR (state = 'started' AND live IN ('', 'working', 'blocked')))`,
		launch.RequestID, now.Add(-StartingFor).UnixMilli()).Scan(&atWork); err != nil {
		return Launch{}, false, err
	}
	if atWork >= limit {
		return Launch{}, false, ErrStartLimit // the row goes with the transaction
	}
	if err := tx.Commit(); err != nil {
		return Launch{}, false, err
	}
	return launch, true, nil
}

// LaunchStarted records that Claude Code started the session, and the id it
// gave. It also settles a start whose acknowledgement was lost and whose
// session was later found in Claude Code's list. It does nothing to a start
// that is already settled.
func (s *Store) LaunchStarted(ctx context.Context, requestID, session string) error {
	return s.settleLaunch(ctx, requestID, LaunchStarted, session, "", "session_started", "claude session "+session)
}

// LaunchFailed records that no session came of a start, and why. The request
// can then be given another start.
func (s *Store) LaunchFailed(ctx context.Context, requestID, detail string) error {
	return s.settleLaunch(ctx, requestID, LaunchFailed, "", detail, "session_start_failed", detail)
}

// settleLaunch moves a start that is under way to its outcome, once, and
// adds the step to the request's own record.
func (s *Store) settleLaunch(ctx context.Context, requestID, state, session, detail, step, stepDetail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	settled, err := tx.ExecContext(ctx, `
		UPDATE launches SET state = ?, session = ?, detail = ? WHERE request_id = ? AND state = 'starting'`,
		state, session, detail, requestID)
	if err != nil {
		return err
	}
	if n, _ := settled.RowsAffected(); n == 0 {
		return nil
	}
	if err := addReceipt(ctx, tx, requestID, step, stepDetail, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

// SetLaunchSeen records what Claude Code says of a started session now: its
// status, what it waits for, and its chat id, the one under which the
// session takes and answers a request.
func (s *Store) SetLaunchSeen(ctx context.Context, requestID, chat, live, waitingFor string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE launches SET chat = CASE WHEN ? != '' THEN ? ELSE chat END, live = ?, waiting_for = ?
		WHERE request_id = ? AND state = 'started'`,
		chat, chat, live, waitingFor, requestID)
	return err
}

// LaunchOf returns the start recorded for a request, if it has one.
func (s *Store) LaunchOf(ctx context.Context, requestID string) (Launch, bool, error) {
	launch, err := scanLaunch(s.db.QueryRowContext(ctx, `SELECT `+launchColumns+` FROM launches WHERE request_id = ?`, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return Launch{}, false, nil
	}
	return launch, err == nil, err
}

// Launches returns the most recent starts, newest first.
func (s *Store) Launches(ctx context.Context, limit int) ([]Launch, error) {
	return s.launches(ctx, `ORDER BY created_ms DESC, request_id DESC LIMIT ?`, limit)
}

// OpenLaunches returns the starts whose state can still change by what
// Claude Code says: those under way, and the sessions it has not dropped
// from its list. A session that finished its turn is among them, because a
// further message can set it to work again.
func (s *Store) OpenLaunches(ctx context.Context) ([]Launch, error) {
	return s.launches(ctx, `WHERE state = 'starting' OR (state = 'started' AND live != ?) ORDER BY created_ms, request_id`, LiveGone)
}

func (s *Store) launches(ctx context.Context, tail string, args ...any) ([]Launch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+launchColumns+` FROM launches `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Launch
	for rows.Next() {
		launch, err := scanLaunch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, launch)
	}
	return out, rows.Err()
}

// Outstanding returns the request that a plain ask with these contents would
// come back to instead of making a new one: the same chat asking the same
// thing of the same destination, a short while ago and not yet handed its
// answer. It changes nothing.
func (s *Store) Outstanding(ctx context.Context, asker, reviewer Party, body string, files []File) (Request, bool, error) {
	like := Request{Asker: asker, Reviewer: reviewer, Folder: folderOf(reviewer), Body: body, Files: files}
	return s.sameOutstanding(ctx, like, s.now().Add(-PlainWindow))
}
