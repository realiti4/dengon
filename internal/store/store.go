// Package store is the durable record of everything Dengon sends.
//
// Underneath it is one general table of messages, so that plain asks and
// one-way notes sit on the same table. On top of it is one flow: a request
// (an "ask") and its single answer (a "reply"), or a note that expects none.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, so builds need no C compiler
)

var (
	// ErrUnknownRequest means no request has the given id.
	ErrUnknownRequest = errors.New("unknown request")
	// ErrNotReviewer means an answer came from a chat other than the one the
	// request was addressed to when it was created.
	ErrNotReviewer = errors.New("this chat is not the reviewer the request was sent to")
	// ErrNoGrant means the human has not authorised a review for this chat, or
	// the authorisation has been used or has expired.
	ErrNoGrant = errors.New("no review has been authorised for this chat")
	// ErrNotForFolder means a request was not addressed to a project folder,
	// so no chat can take it: it has the chat it was sent to.
	ErrNotForFolder = errors.New("this request was not addressed to a folder")
	// ErrAnswered means a request already has its answer and is finished.
	ErrAnswered = errors.New("this request is already answered")
	// ErrWithdrawn means the chat that sent a request has taken it back.
	ErrWithdrawn = errors.New("this request was withdrawn")
	// ErrHeldByAnother means another chat has taken a request and the caller
	// did not say that it is taking it over.
	ErrHeldByAnother = errors.New("another chat has taken this request")
	// ErrNotAsker means a chat other than the one that sent a request tried
	// to do what only the sender may.
	ErrNotAsker = errors.New("this chat did not send the request")
	// ErrNotWaiting means a request no longer waits for a folder: a chat has
	// taken it, or it was sent to a chat in the first place.
	ErrNotWaiting = errors.New("this request does not wait for a folder")
	// ErrTooManyPlain means this chat has sent as many requests without a
	// go-ahead in a short time as it may without the human stepping in.
	ErrTooManyPlain = errors.New("too many requests without a go-ahead in a short time")
)

// GrantLifetime is how long an unused grant stays valid. A grant is the
// human saying "ask now"; it should not sit around and be spent hours later
// on a review nobody asked for.
const GrantLifetime = 10 * time.Minute

// Grant is the human's go-ahead for exactly one review from one chat.
type Grant struct {
	ID        string
	Asker     Party
	Source    string // how it was given, for the record
	CreatedAt time.Time
}

// What happens when the answer to a request is recorded. It is stored with
// the request. A held request can later be changed to a waking one, when the
// human asks to be told about it after all.
const (
	// OnReplyWake: the answer is posted into the asking chat by itself, which
	// starts the asking agent working again.
	OnReplyWake = "wake"
	// OnReplyHold: nothing happens by itself. The answer waits until the
	// asking agent opens it, which it does when the human comes back to the
	// subject.
	OnReplyHold = "hold"
	// OnReplyNone: the request is a note. No answer is expected, and none is
	// waited for.
	OnReplyNone = "none"
)

// A request is either backed by the human's go-ahead, given with a command
// only they can run, or it is plain: the agent sent it, normally because the
// human asked in plain words, which the tool cannot verify. Plain requests
// are limited: one chat may send PlainLimit of them within PlainWindow. One
// thing a person says can be several requests, the same question to two
// chats and a note to a third, and a few of those fit in ten minutes; a chat
// that sends more than this is not acting for a person. The limit slows an
// agent that keeps asking by itself. It cannot stop one for good: only the
// human can, which is what the go-ahead is for.
const (
	PlainLimit  = 10
	PlainWindow = 10 * time.Minute
)

// Party identifies one agent chat: which editor host it runs in and that
// host's own id for the chat.
type Party struct {
	Host    string // "claude" or "codex"
	Session string
}

func (p Party) String() string { return p.Host + ":" + p.Session }

// HostFolder is the host of a party that is a project folder and not a chat.
// A request can be addressed to a folder. It then waits there, held by no
// chat, until a chat working in that folder takes it; from that moment it is
// addressed to that chat like any other request.
const HostFolder = "folder"

// FolderParty is the party a request is addressed to while it waits for a
// folder. ParseParty does not accept it: a folder is named by its path.
func FolderParty(path string) Party { return Party{Host: HostFolder, Session: path} }

// ParseParty reads the "host:session" form.
func ParseParty(s string) (Party, error) {
	host, session, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || host == "" || session == "" {
		return Party{}, fmt.Errorf("%q is not of the form host:session", s)
	}
	if host != "claude" && host != "codex" {
		return Party{}, fmt.Errorf("unknown host %q, expected claude or codex", host)
	}
	return Party{Host: host, Session: session}, nil
}

// File is one file under review: where it was in the working folder and the
// hash of the content that was frozen for the reviewer.
type File struct {
	Path   string
	SHA256 string
}

// Request is one review request. Asker and Reviewer are fixed when the request
// is created, so pairing a different reviewer later cannot redirect it.
type Request struct {
	ID        string
	Asker     Party
	Reviewer  Party
	Project   string
	Body      string
	Files     []File // files under review, frozen when the request was made
	CreatedAt time.Time
	Answer    *Answer // nil until the reviewer has answered
	Shown     bool    // the answer has been handed to the asker
	// Queued means a delivery route accepted the request. It says nothing
	// about whether the reviewer has it.
	Queued bool
	// Held means the answer is not posted into the asking chat: it waits
	// there until the asking agent opens it. See OnReplyHold.
	Held bool
	// Authorised means the human's go-ahead paid for this request. Without
	// it the request is a plain one, sent by the agent.
	Authorised bool
	// Note means no answer is expected. A note is also Held: should the
	// receiver answer all the same, nothing wakes the sender for it.
	Note bool
	// SendState is the latest step of sending: "" when none was tried,
	// "submitting" when a send was started and its outcome is not recorded,
	// "submitted" when the route accepted it, "submit_failed" when it refused.
	SendState string
	// Presented means the request entered the receiving chat: for a Codex
	// chat its own editor reported it, for a Claude chat the tool posted it
	// there. PresentedTurn names the reviewer's turn it started, if known.
	Presented     bool
	PresentedTurn string
	// Folder is the project folder the request was addressed to, when it was
	// addressed to a folder and not to a chat. It stays after a chat has
	// taken the request, and is what lets another chat of that folder take
	// it over. While the request waits, Reviewer is FolderParty(Folder).
	Folder string
	// Withdrawn means the chat that sent the request took it back while it
	// still waited for its folder. It is finished: nobody can take it.
	Withdrawn bool
	// PresentState is the latest step of posting into a Claude chat: "" when
	// none was tried, "presenting" when a post was started and its outcome is
	// not recorded, "presented", or "present_failed".
	PresentState string
}

// Answer is the reviewer's reply to one request.
type Answer struct {
	ID        string
	RequestID string
	From      Party
	Body      string
	CreatedAt time.Time
}

// Store is a handle on the SQLite database. Several processes open the same
// file at once: one MCP server per chat.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS messages (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL CHECK (kind IN ('ask', 'reply')),
  in_reply_to  TEXT REFERENCES messages(id),
  from_host    TEXT NOT NULL,
  from_session TEXT NOT NULL,
  to_host      TEXT NOT NULL,
  to_session   TEXT NOT NULL,
  project      TEXT NOT NULL,
  body         TEXT NOT NULL,
  created_ms   INTEGER NOT NULL,
  on_reply     TEXT NOT NULL DEFAULT 'wake',
  to_folder    TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS one_reply_per_ask
  ON messages(in_reply_to) WHERE kind = 'reply';
CREATE INDEX IF NOT EXISTS asks_by_sender
  ON messages(from_host, from_session) WHERE kind = 'ask';
CREATE TABLE IF NOT EXISTS receipts (
  message_id TEXT NOT NULL REFERENCES messages(id),
  state      TEXT NOT NULL,
  detail     TEXT NOT NULL DEFAULT '',
  at_ms      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS receipts_by_message ON receipts(message_id, state);
CREATE TABLE IF NOT EXISTS grants (
  id         TEXT PRIMARY KEY,
  host       TEXT NOT NULL,
  session    TEXT NOT NULL,
  source     TEXT NOT NULL,
  created_ms INTEGER NOT NULL,
  request_id TEXT UNIQUE REFERENCES messages(id)
);
CREATE INDEX IF NOT EXISTS grants_unused ON grants(host, session, created_ms) WHERE request_id IS NULL;
CREATE TABLE IF NOT EXISTS attachments (
  request_id TEXT NOT NULL REFERENCES messages(id),
  position   INTEGER NOT NULL,
  path       TEXT NOT NULL,
  sha256     TEXT NOT NULL,
  PRIMARY KEY (request_id, position)
);
CREATE TABLE IF NOT EXISTS presence (
  host          TEXT NOT NULL,
  session       TEXT NOT NULL,
  project       TEXT NOT NULL,
  first_seen_ms INTEGER NOT NULL,
  last_seen_ms  INTEGER NOT NULL,
  last_event    TEXT NOT NULL,
  machine       TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (host, session)
);
CREATE TABLE IF NOT EXISTS names (
  name    TEXT PRIMARY KEY COLLATE NOCASE,
  host    TEXT NOT NULL,
  session TEXT NOT NULL,
  set_ms  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pairs (
  asker_host       TEXT NOT NULL,
  asker_session    TEXT NOT NULL,
  reviewer_host    TEXT NOT NULL,
  reviewer_session TEXT NOT NULL,
  created_ms       INTEGER NOT NULL,
  PRIMARY KEY (asker_host, asker_session)
);
`

// Open opens the database at path, creating the file and its folder if needed.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create store folder: %w", err)
	}
	// The pragmas ride on the DSN so that they apply to every connection.
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	// One connection per process keeps writes in order inside the process.
	// Other processes are handled by SQLite's own locking and the busy timeout.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + startSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare store at %s: %w", path, err)
	}
	// A store made by an earlier version lacks columns added since.
	for _, column := range [][3]string{
		{"presence", "machine", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "on_reply", "TEXT NOT NULL DEFAULT 'wake'"},
		{"messages", "to_folder", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumnIfMissing(db, column[0], column[1], column[2]); err != nil {
			db.Close()
			return nil, fmt.Errorf("update store at %s: %w", path, err)
		}
	}
	return &Store{db: db, now: time.Now}, nil
}

// addColumnIfMissing brings a table made by an earlier version up to date.
// Two processes may try at once; the loser's "duplicate column" is not an error.
func addColumnIfMissing(db *sql.DB, table, column, definition string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	present := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		present = present || name == column
	}
	rows.Close()
	if present {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}

// Exec runs one statement directly. It exists so that tests can put the store
// into states that would otherwise take real time to reach.
func (s *Store) Exec(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, statement, args...)
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// AddGrant records the human's go-ahead for one review from one chat.
func (s *Store) AddGrant(ctx context.Context, asker Party, source string) (Grant, error) {
	now := s.now()
	grant := Grant{ID: NewID(now), Asker: asker, Source: source, CreatedAt: now}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO grants (id, host, session, source, created_ms) VALUES (?, ?, ?, ?, ?)`,
		grant.ID, asker.Host, asker.Session, source, now.UnixMilli())
	if err != nil {
		return Grant{}, fmt.Errorf("store grant: %w", err)
	}
	return grant, nil
}

// UnusedGrants reports how many valid, unspent grants a chat holds.
func (s *Store) UnusedGrants(ctx context.Context, asker Party) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM grants WHERE host = ? AND session = ? AND request_id IS NULL AND created_ms > ?`,
		asker.Host, asker.Session, s.now().Add(-GrantLifetime).UnixMilli()).Scan(&n)
	return n, err
}

// CreateGrantedRequest stores a request backed by the human's go-ahead, which
// is named by its id: the code the review command printed when the human ran
// it. Its answer wakes the asking chat. The go-ahead is spent in the same
// transaction, so one go-ahead buys exactly one request, however many asks
// arrive at once, and a question that does not carry the code can never
// spend it.
//
// The go-ahead has to be this chat's, unused and not expired. Otherwise
// nothing is stored and ErrNoGrant is returned, with one exception: a call
// that repeats the very request this go-ahead already bought, with the same
// reviewer, words and files, and soon after, returns that request with
// created set to false. That makes a retried call harmless. It cannot bring
// back an old request: after GrantLifetime the code buys nothing.
func (s *Store) CreateGrantedRequest(ctx context.Context, grantID string, asker, reviewer Party, project, body string, files []File) (request Request, created bool, err error) {
	now := s.now()
	request = Request{ID: NewID(now), Asker: asker, Reviewer: reviewer, Folder: folderOf(reviewer), Project: project, Body: body, Files: files, CreatedAt: now, Authorised: true}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, false, err
	}
	defer tx.Rollback()
	// The request row is written first. Being a write, it takes the database's
	// write lock, so from here to the commit no other process can spend the
	// grant this transaction is about to claim.
	if err := insertRequest(ctx, tx, request); err != nil {
		return Request{}, false, err
	}
	for position, file := range files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO attachments (request_id, position, path, sha256) VALUES (?, ?, ?, ?)`,
			request.ID, position, file.Path, file.SHA256); err != nil {
			return Request{}, false, fmt.Errorf("store file under review: %w", err)
		}
	}
	claimed, err := tx.ExecContext(ctx, `
		UPDATE grants SET request_id = ?
		WHERE id = ? AND host = ? AND session = ? AND request_id IS NULL AND created_ms > ?`,
		request.ID, grantID, asker.Host, asker.Session, now.Add(-GrantLifetime).UnixMilli())
	if err != nil {
		return Request{}, false, fmt.Errorf("spend grant: %w", err)
	}
	if n, _ := claimed.RowsAffected(); n == 1 {
		if err := tx.Commit(); err != nil {
			return Request{}, false, err
		}
		return request, true, nil
	}
	// Not spent: the request row is discarded with the transaction.
	if err := tx.Rollback(); err != nil {
		return Request{}, false, err
	}
	var bought sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT request_id FROM grants WHERE id = ? AND host = ? AND session = ?`,
		grantID, asker.Host, asker.Session).Scan(&bought)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !bought.Valid) {
		return Request{}, false, ErrNoGrant // unknown, another chat's, or expired unused
	}
	if err != nil {
		return Request{}, false, err
	}
	earlier, err := s.Get(ctx, bought.String)
	if err != nil {
		return Request{}, false, err
	}
	if earlier.Reviewer == reviewer && earlier.Body == body && sameFiles(earlier.Files, files) && earlier.CreatedAt.After(now.Add(-GrantLifetime)) {
		return earlier, false, nil
	}
	return Request{}, false, ErrNoGrant
}

// sameOutstanding finds a request of the same chat that the given one merely
// repeats: the same reviewer, the same words, the same files at the same
// revisions, made since the given time, and its answer not yet handed over.
//
// Whether the answer is held or brought to the chat is not part of what makes
// two asks the same question. It is a preference about the question, and it
// can change after the question was sent; a retry must still find the request
// it retries. A note is different: it asks nothing. A question with the words
// of a note is a new request, and a note that has been delivered is finished,
// so that sending the same words again sends them again.
func (s *Store) sameOutstanding(ctx context.Context, like Request, since time.Time) (Request, bool, error) {
	earlier, err := s.query(ctx, `
  AND a.from_host = ? AND a.from_session = ? AND a.body = ?
  AND ((a.to_host = ? AND a.to_session = ?) OR (? != '' AND a.to_folder = ?))
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'withdrawn')
  AND a.created_ms > ?
  AND (a.on_reply = 'none') = ?
  AND NOT (a.on_reply = 'none' AND EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'presented'))
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = r.id AND x.state = 'shown')
ORDER BY a.created_ms DESC, a.id DESC`,
		like.Asker.Host, like.Asker.Session, like.Body, like.Reviewer.Host, like.Reviewer.Session, like.Folder, like.Folder, since.UnixMilli(), like.Note)
	if err != nil {
		return Request{}, false, err
	}
	for _, request := range earlier {
		if sameFiles(request.Files, like.Files) {
			return request, true, nil
		}
	}
	return Request{}, false, nil
}

// CreatePlainRequest stores a request that no go-ahead backs. onReply says
// what happens when it is answered: the answer is held, or posted into the
// asking chat, or, for a note, not expected at all.
// Whichever it is, the request counts toward the limit on plain requests: one chat may send
// PlainLimit of them within PlainWindow, and a further one returns
// ErrTooManyPlain.
//
// An ask that repeats a request of this chat that is still outstanding
// returns that request with created set to false, whatever is to happen on
// the answer of either: the same question is not sent twice.
func (s *Store) CreatePlainRequest(ctx context.Context, asker, reviewer Party, project, body string, files []File, onReply string) (request Request, created bool, err error) {
	if onReply != OnReplyHold && onReply != OnReplyWake && onReply != OnReplyNone {
		return Request{}, false, fmt.Errorf("unknown on_reply %q", onReply)
	}
	now := s.now()
	request = Request{ID: NewID(now), Asker: asker, Reviewer: reviewer, Folder: folderOf(reviewer), Project: project, Body: body, Files: files, CreatedAt: now,
		Held: onReply != OnReplyWake, Note: onReply == OnReplyNone}
	if earlier, found, err := s.sameOutstanding(ctx, request, now.Add(-PlainWindow)); err != nil {
		return Request{}, false, err
	} else if found {
		return earlier, false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, false, err
	}
	defer tx.Rollback()
	// As for granted requests, the row is written first: that takes the write
	// lock, so the count below cannot be overtaken by another process.
	if err := insertRequest(ctx, tx, request); err != nil {
		return Request{}, false, err
	}
	for position, file := range files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO attachments (request_id, position, path, sha256) VALUES (?, ?, ?, ?)`,
			request.ID, position, file.Path, file.SHA256); err != nil {
			return Request{}, false, fmt.Errorf("store file under review: %w", err)
		}
	}
	var recent int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages m
		WHERE m.kind = 'ask' AND m.from_host = ? AND m.from_session = ? AND m.created_ms > ?
		  AND NOT EXISTS (SELECT 1 FROM grants g WHERE g.request_id = m.id)`,
		asker.Host, asker.Session, now.Add(-PlainWindow).UnixMilli()).Scan(&recent); err != nil {
		return Request{}, false, err
	}
	if recent > PlainLimit {
		return Request{}, false, ErrTooManyPlain // the row goes with the transaction
	}
	if err := tx.Commit(); err != nil {
		return Request{}, false, err
	}
	return request, true, nil
}

// RequestNotify changes a held request of the given chat into a waking one:
// its answer will be posted into the asking chat when it is recorded. It is
// what "let me know when that comes back" does to a question that was sent
// held. It sends nothing to the reviewer and creates no request. It reports
// whether anything changed, so that asking twice is harmless.
func (s *Store) RequestNotify(ctx context.Context, requestID string, asker Party) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	updated, err := tx.ExecContext(ctx, `
		UPDATE messages SET on_reply = 'wake'
		WHERE id = ? AND kind = 'ask' AND from_host = ? AND from_session = ? AND on_reply = 'hold'`,
		requestID, asker.Host, asker.Session)
	if err != nil {
		return false, fmt.Errorf("change request: %w", err)
	}
	if n, _ := updated.RowsAffected(); n == 0 {
		return false, nil
	}
	if err := addReceipt(ctx, tx, requestID, "notify_requested", "", s.now()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// sameFiles reports whether two requests are about the same files at the same
// revisions.
func sameFiles(a, b []File) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ClaimSubmission reserves the right to send a request, so that it is handed
// to the delivery route at most once per attempt. It returns false when the
// request has already been accepted by the route, or when a send was started
// and its outcome was never recorded. In that second case the message may or
// may not have gone out, and sending again could make the reviewer do the
// work twice, so it is not sent again. A send that the route refused releases
// the claim: the refusal is certain, and trying again is safe.
func (s *Store) ClaimSubmission(ctx context.Context, requestID string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO receipts (message_id, state, detail, at_ms)
		SELECT ?, 'submitting', '', ?
		WHERE COALESCE((SELECT x.state FROM receipts x WHERE x.message_id = ?
		                AND x.state IN ('submitting', 'submitted', 'submit_failed')
		                ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), 'none') IN ('none', 'submit_failed')`,
		requestID, s.now().UnixMilli(), requestID)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n == 1, nil
}

// CreateRequest stores a request without spending a grant. The server never
// calls it: it exists for tests and for flows that are not reviews.
func (s *Store) CreateRequest(ctx context.Context, asker, reviewer Party, project, body string) (Request, error) {
	now := s.now()
	req := Request{ID: NewID(now), Asker: asker, Reviewer: reviewer, Folder: folderOf(reviewer), Project: project, Body: body, CreatedAt: now}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, err
	}
	defer tx.Rollback()
	if err := insertRequest(ctx, tx, req); err != nil {
		return Request{}, err
	}
	return req, tx.Commit()
}

// insertRequest writes a request and its first receipt. A request is stored
// before any delivery is attempted, so an interrupted send never loses it.
func insertRequest(ctx context.Context, tx *sql.Tx, req Request) error {
	onReply := OnReplyWake
	switch {
	case req.Note:
		onReply = OnReplyNone
	case req.Held:
		onReply = OnReplyHold
	}
	// A request addressed to a folder keeps that folder for good, also once
	// a chat has taken it and to_host and to_session name that chat.
	folder := ""
	if req.Reviewer.Host == HostFolder {
		folder = req.Reviewer.Session
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (id, kind, from_host, from_session, to_host, to_session, project, body, created_ms, on_reply, to_folder)
		 VALUES (?, 'ask', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.Asker.Host, req.Asker.Session, req.Reviewer.Host, req.Reviewer.Session, req.Project, req.Body, req.CreatedAt.UnixMilli(), onReply, folder); err != nil {
		return fmt.Errorf("store request: %w", err)
	}
	return addReceipt(ctx, tx, req.ID, "stored", "", req.CreatedAt)
}

// StoreAnswer records the reviewer's answer to a request. Only the reviewer
// the request was addressed to may answer. A request has at most one answer:
// a second call returns the existing answer with created set to false.
func (s *Store) StoreAnswer(ctx context.Context, requestID string, from Party, body string) (answer Answer, created bool, err error) {
	req, err := s.Get(ctx, requestID)
	if err != nil {
		return Answer{}, false, err
	}
	if req.Reviewer != from {
		return Answer{}, false, ErrNotReviewer
	}
	if req.Answer != nil {
		return *req.Answer, false, nil
	}
	now := s.now()
	answer = Answer{ID: NewID(now), RequestID: requestID, From: from, Body: body, CreatedAt: now}
	insertErr := s.insertAnswer(ctx, answer, req)
	if insertErr == nil {
		return answer, true, nil
	}
	// Another process may have answered between the check and the insert. The
	// unique index makes that insert fail; if an answer now exists, return it.
	if again, getErr := s.Get(ctx, requestID); getErr == nil && again.Answer != nil {
		return *again.Answer, false, nil
	}
	return Answer{}, false, fmt.Errorf("store answer: %w", insertErr)
}

func (s *Store) insertAnswer(ctx context.Context, a Answer, req Request) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (id, kind, in_reply_to, from_host, from_session, to_host, to_session, project, body, created_ms)
		 VALUES (?, 'reply', ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.RequestID, a.From.Host, a.From.Session, req.Asker.Host, req.Asker.Session, req.Project, a.Body, a.CreatedAt.UnixMilli()); err != nil {
		return err
	}
	if err := addReceipt(ctx, tx, a.ID, "stored", "", a.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

const requestColumns = `
  a.id, a.from_host, a.from_session, a.to_host, a.to_session, a.project, a.body, a.created_ms,
  r.id, r.from_host, r.from_session, r.body, r.created_ms,
  EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = r.id AND x.state = 'shown'),
  EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'submitted'),
  EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'presented'),
  COALESCE((SELECT x.detail FROM receipts x WHERE x.message_id = a.id AND x.state = 'presented'
            ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), ''),
  COALESCE((SELECT x.state FROM receipts x WHERE x.message_id = a.id
            AND x.state IN ('submitting', 'submitted', 'submit_failed')
            ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), ''),
  a.on_reply IN ('hold', 'none'),
  EXISTS (SELECT 1 FROM grants g WHERE g.request_id = a.id),
  a.on_reply = 'none',
  COALESCE((SELECT x.state FROM receipts x WHERE x.message_id = a.id
            AND x.state IN ('presenting', 'presented', 'present_failed')
            ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), ''),
  a.to_folder,
  EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'withdrawn')
FROM messages a
LEFT JOIN messages r ON r.in_reply_to = a.id AND r.kind = 'reply'
WHERE a.kind = 'ask'`

type rowScanner interface{ Scan(dest ...any) error }

func scanRequest(row rowScanner) (Request, error) {
	var (
		req                           Request
		createdMS                     int64
		ansID, ansHost, ansSess, ansB sql.NullString
		ansMS                         sql.NullInt64
	)
	if err := row.Scan(&req.ID, &req.Asker.Host, &req.Asker.Session, &req.Reviewer.Host, &req.Reviewer.Session,
		&req.Project, &req.Body, &createdMS, &ansID, &ansHost, &ansSess, &ansB, &ansMS, &req.Shown,
		&req.Queued, &req.Presented, &req.PresentedTurn, &req.SendState, &req.Held, &req.Authorised, &req.Note, &req.PresentState,
		&req.Folder, &req.Withdrawn); err != nil {
		return Request{}, err
	}
	req.CreatedAt = time.UnixMilli(createdMS)
	if ansID.Valid {
		req.Answer = &Answer{
			ID: ansID.String, RequestID: req.ID,
			From: Party{Host: ansHost.String, Session: ansSess.String},
			Body: ansB.String, CreatedAt: time.UnixMilli(ansMS.Int64),
		}
	}
	return req, nil
}

// Get returns one request with its answer, if any.
func (s *Store) Get(ctx context.Context, requestID string) (Request, error) {
	row := s.db.QueryRowContext(ctx, `SELECT`+requestColumns+` AND a.id = ?`, requestID)
	req, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, ErrUnknownRequest
	}
	if err != nil {
		return Request{}, err
	}
	return req, s.loadFiles(ctx, &req)
}

func (s *Store) loadFiles(ctx context.Context, req *Request) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, sha256 FROM attachments WHERE request_id = ? ORDER BY position`, req.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file File
		if err := rows.Scan(&file.Path, &file.SHA256); err != nil {
			return err
		}
		req.Files = append(req.Files, file)
	}
	return rows.Err()
}

func (s *Store) query(ctx context.Context, tail string, args ...any) ([]Request, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT`+requestColumns+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // the single connection is needed for the lookups below
	for i := range out {
		if err := s.loadFiles(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Pending returns the requests this chat asked whose answers it has not been
// handed yet: both those still waiting for the reviewer and those answered but
// not shown. It needs no request id, which is what lets a chat that was closed
// and resumed find its own answers.
//
// A request that was never sent lapses with the go-ahead that paid for it. The
// asker was told at the time that it could not be sent; listing it for ever
// would only be noise.
func (s *Store) Pending(ctx context.Context, asker Party) ([]Request, error) {
	return s.query(ctx, `
  AND a.from_host = ? AND a.from_session = ?
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = r.id AND x.state = 'shown')
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'withdrawn')
  AND (r.id IS NOT NULL
       OR a.created_ms > ?
       OR EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'submitted'))
  AND NOT (a.on_reply = 'none' AND r.id IS NULL
           AND EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'presented'))
ORDER BY a.created_ms, a.id`, asker.Host, asker.Session, s.now().Add(-GrantLifetime).UnixMilli())
}

// AnsweredFor returns the requests asked by chats of one editor whose answers
// are recorded, are to be brought to the asking chat, and have not been yet.
// It is how answers reach Codex chats, which have no server of their own
// watching for them: whichever process records or notices an answer hands it
// to Codex's queue.
func (s *Store) AnsweredFor(ctx context.Context, host string) ([]Request, error) {
	return s.query(ctx, `
  AND a.from_host = ? AND r.id IS NOT NULL AND a.on_reply = 'wake'
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = r.id AND x.state = 'shown')
ORDER BY r.created_ms, a.id`, host)
}

// ClaimPosting reserves the right to hand one answer to its asker's chat, so
// that two processes serving the same chat cannot both post it. It returns
// false when the answer has already been shown, or when another process
// reserved it less than holdFor ago. A reservation that is not followed by
// MarkShown simply runs out, and the answer becomes claimable again.
func (s *Store) ClaimPosting(ctx context.Context, requestID string, holdFor time.Duration) (bool, error) {
	req, err := s.Get(ctx, requestID)
	if err != nil {
		return false, err
	}
	if req.Answer == nil || req.Shown {
		return false, nil
	}
	now := s.now()
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO receipts (message_id, state, detail, at_ms)
		SELECT ?, 'posting', '', ?
		WHERE NOT EXISTS (SELECT 1 FROM receipts WHERE message_id = ? AND state = 'shown')
		  AND NOT EXISTS (SELECT 1 FROM receipts WHERE message_id = ? AND state = 'posting' AND at_ms > ?)`,
		req.Answer.ID, now.UnixMilli(), req.Answer.ID, req.Answer.ID, now.Add(-holdFor).UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n == 1, nil
}

// RecentlyShown returns the newest requests of this chat whose answers have
// already been handed over. An answer is marked shown when `read` returns it,
// which is a moment before the editor displays it; if the window closes in
// between, the human never saw it. Listing these lets the chat find such an
// answer again without knowing its id.
func (s *Store) RecentlyShown(ctx context.Context, asker Party, limit int) ([]Request, error) {
	return s.query(ctx, `
  AND a.from_host = ? AND a.from_session = ?
  AND EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = r.id AND x.state = 'shown')
ORDER BY r.created_ms DESC, a.id DESC LIMIT ?`, asker.Host, asker.Session, limit)
}

// AwaitingAnswer returns the requests addressed to a reviewer that it has not
// answered yet, oldest first.
func (s *Store) AwaitingAnswer(ctx context.Context, reviewer Party) ([]Request, error) {
	return s.query(ctx, `
  AND a.to_host = ? AND a.to_session = ? AND r.id IS NULL
ORDER BY a.created_ms, a.id`, reviewer.Host, reviewer.Session)
}

// AwaitingPresentation returns the requests addressed to a chat that have
// been handed to the delivery route and whose posting into that chat has not
// been tried, or was tried and failed for certain. It is what a Claude chat's
// own server posts into its chat.
func (s *Store) AwaitingPresentation(ctx context.Context, receiver Party) ([]Request, error) {
	return s.query(ctx, `
  AND a.to_host = ? AND a.to_session = ? AND r.id IS NULL
  AND EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'submitted')
  AND COALESCE((SELECT x.state FROM receipts x WHERE x.message_id = a.id
                AND x.state IN ('presenting', 'presented', 'present_failed')
                ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), 'none') IN ('none', 'present_failed')
ORDER BY a.created_ms, a.id`, receiver.Host, receiver.Session)
}

// ClaimPresenting reserves the right to put one request into the chat it is
// addressed to. It follows ClaimSubmission, not ClaimPosting, on purpose. An
// answer posted twice is read twice; a request posted twice could start the
// same work twice. Posting into a chat gives no acknowledgement, so when a
// post was started and its outcome was never recorded, the request may or may
// not have entered the chat, and it is not posted again by itself. A post
// that failed with an error releases the claim: that outcome is certain.
func (s *Store) ClaimPresenting(ctx context.Context, requestID string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO receipts (message_id, state, detail, at_ms)
		SELECT ?, 'presenting', '', ?
		WHERE COALESCE((SELECT x.state FROM receipts x WHERE x.message_id = ?
		                AND x.state IN ('presenting', 'presented', 'present_failed')
		                ORDER BY x.at_ms DESC, x.rowid DESC LIMIT 1), 'none') IN ('none', 'present_failed')`,
		requestID, s.now().UnixMilli(), requestID)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n == 1, nil
}

// MarkQueued records that a request was handed to its delivery route, for a
// route that is the store itself: the receiving chat's own server looks here.
// It is one step and does nothing the second time, so a retry after an
// interruption puts the request where it belongs and never doubles it.
func (s *Store) MarkQueued(ctx context.Context, requestID, detail string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO receipts (message_id, state, detail, at_ms)
		SELECT ?, 'submitted', ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM receipts WHERE message_id = ? AND state = 'submitted')`,
		requestID, detail, s.now().UnixMilli(), requestID)
	return err
}

func folderOf(reviewer Party) string {
	if reviewer.Host == HostFolder {
		return reviewer.Session
	}
	return ""
}

// WaitingFor returns the requests that wait for a folder and that no chat
// has taken, oldest first. A request counts once it was handed over, like
// any other; one that was withdrawn or answered does not.
func (s *Store) WaitingFor(ctx context.Context, folder string) ([]Request, error) {
	return s.query(ctx, `
  AND a.to_host = ? AND a.to_session = ? AND r.id IS NULL
  AND EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'submitted')
  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = a.id AND x.state = 'withdrawn')
ORDER BY a.created_ms, a.id`, HostFolder, folder)
}

// TakenIn returns the requests addressed to a folder that a chat has taken
// and not answered yet, oldest first. They are what another chat of the
// folder could take over.
func (s *Store) TakenIn(ctx context.Context, folder string) ([]Request, error) {
	return s.query(ctx, `
  AND a.to_folder = ? AND a.to_folder != '' AND a.to_host != ? AND r.id IS NULL
ORDER BY a.created_ms, a.id`, folder, HostFolder)
}

// Take gives a request that was addressed to a folder to one chat. The chat
// then holds it: the request is addressed to it, it alone can answer, and
// the request counts as having entered that chat, so nothing posts it there
// a second time.
//
// Only one chat can win. The change is made on the condition that the
// request is still held by whoever held it when it was looked up, so of two
// chats that take at the same moment one gets it and the other is told who
// did. A request that a chat already holds changes hands only when takeOver
// is set, which is how a request is moved away from a chat that stalled. The
// earlier holder is returned; it can no longer answer.
//
// Whether the taking chat works in that folder is for the caller to check:
// the store does not know where a chat works.
func (s *Store) Take(ctx context.Context, requestID string, taker Party, takeOver bool) (previous Party, err error) {
	req, err := s.Get(ctx, requestID)
	if err != nil {
		return Party{}, err
	}
	switch {
	case req.Folder == "":
		return Party{}, ErrNotForFolder
	case req.Answer != nil:
		return req.Reviewer, ErrAnswered
	case req.Withdrawn:
		return Party{}, ErrWithdrawn
	case req.Reviewer == taker:
		return taker, nil
	case req.Reviewer.Host != HostFolder && !takeOver:
		return req.Reviewer, ErrHeldByAnother
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Party{}, err
	}
	defer tx.Rollback()
	updated, err := tx.ExecContext(ctx, `
		UPDATE messages SET to_host = ?, to_session = ?
		WHERE id = ? AND kind = 'ask' AND to_host = ? AND to_session = ?
		  AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.in_reply_to = messages.id AND r.kind = 'reply')
		  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = messages.id AND x.state = 'withdrawn')`,
		taker.Host, taker.Session, requestID, req.Reviewer.Host, req.Reviewer.Session)
	if err != nil {
		return Party{}, fmt.Errorf("take request: %w", err)
	}
	if n, _ := updated.RowsAffected(); n == 0 {
		// It changed between the look and the change: another chat took it,
		// or it was answered or withdrawn. Say which, from what is there now.
		tx.Rollback()
		now, err := s.Get(ctx, requestID)
		switch {
		case err != nil:
			return Party{}, err
		case now.Answer != nil:
			return now.Reviewer, ErrAnswered
		case now.Withdrawn:
			return Party{}, ErrWithdrawn
		}
		return now.Reviewer, ErrHeldByAnother
	}
	at := s.now()
	detail := "by " + taker.String()
	if req.Reviewer.Host != HostFolder {
		detail += ", from " + req.Reviewer.String()
	}
	if err := addReceipt(ctx, tx, requestID, "taken", detail, at); err != nil {
		return Party{}, err
	}
	if err := addReceipt(ctx, tx, requestID, "presented", "taken in that chat", at); err != nil {
		return Party{}, err
	}
	return req.Reviewer, tx.Commit()
}

// Withdraw takes back a request that still waits for its folder. Only the
// chat that sent it can, and only while no chat has taken it: once a chat
// works on a request, taking the request away would not stop the work. It
// does nothing the second time.
func (s *Store) Withdraw(ctx context.Context, requestID string, asker Party) error {
	req, err := s.Get(ctx, requestID)
	if err != nil {
		return err
	}
	switch {
	case req.Asker != asker:
		return ErrNotAsker
	case req.Withdrawn:
		return nil
	case req.Answer != nil:
		return ErrAnswered
	case req.Reviewer.Host != HostFolder:
		return ErrNotWaiting
	}
	inserted, err := s.db.ExecContext(ctx, `
		INSERT INTO receipts (message_id, state, detail, at_ms)
		SELECT ?, 'withdrawn', '', ?
		WHERE EXISTS (SELECT 1 FROM messages m WHERE m.id = ? AND m.to_host = ?)
		  AND NOT EXISTS (SELECT 1 FROM receipts x WHERE x.message_id = ? AND x.state = 'withdrawn')`,
		requestID, s.now().UnixMilli(), requestID, HostFolder, requestID)
	if err != nil {
		return fmt.Errorf("withdraw request: %w", err)
	}
	if n, _ := inserted.RowsAffected(); n == 0 {
		// A chat took it in the moment between: it no longer waits.
		if now, err := s.Get(ctx, requestID); err == nil && !now.Withdrawn {
			return ErrNotWaiting
		}
	}
	return nil
}

// LastExchange returns the most recent request that passed between two chats,
// in either direction. It is how a chat that has been written to before is
// recognised: by what was last said to it.
func (s *Store) LastExchange(ctx context.Context, a, b Party) (Request, bool, error) {
	found, err := s.query(ctx, `
  AND ((a.from_host = ? AND a.from_session = ? AND a.to_host = ? AND a.to_session = ?)
    OR (a.from_host = ? AND a.from_session = ? AND a.to_host = ? AND a.to_session = ?))
ORDER BY a.created_ms DESC, a.id DESC LIMIT 1`,
		a.Host, a.Session, b.Host, b.Session, b.Host, b.Session, a.Host, a.Session)
	if err != nil || len(found) == 0 {
		return Request{}, false, err
	}
	return found[0], true, nil
}

// Receipt is one recorded step in a message's delivery.
type Receipt struct {
	State  string
	Detail string
	At     time.Time
}

// Receipts returns the steps recorded for one message, oldest first.
func (s *Store) Receipts(ctx context.Context, messageID string) ([]Receipt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, detail, at_ms FROM receipts WHERE message_id = ? ORDER BY at_ms, rowid`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Receipt
	for rows.Next() {
		var r Receipt
		var ms int64
		if err := rows.Scan(&r.State, &r.Detail, &ms); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(ms)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastReceiptAt returns when a message last reached the given state.
func (s *Store) LastReceiptAt(ctx context.Context, messageID, state string) (time.Time, bool, error) {
	var ms sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(at_ms) FROM receipts WHERE message_id = ? AND state = ?`, messageID, state).Scan(&ms)
	if err != nil || !ms.Valid {
		return time.Time{}, false, err
	}
	return time.UnixMilli(ms.Int64), true, nil
}

// AddReceipt records one step in a message's delivery. Receipts are only ever
// added, never changed, and each says no more than what was observed.
func (s *Store) AddReceipt(ctx context.Context, messageID, state, detail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO receipts (message_id, state, detail, at_ms) VALUES (?, ?, ?, ?)`,
		messageID, state, detail, s.now().UnixMilli())
	return err
}

// Presence is the last time an agent chat was seen at work in a project. It
// is recorded by that chat's own editor hooks, so it reflects real use.
type Presence struct {
	Party     Party
	Project   string
	Machine   string // the name of the computer the chat runs on
	LastSeen  time.Time
	LastEvent string
}

// Touch records that a chat was just seen, in which folder and on which
// computer.
func (s *Store) Touch(ctx context.Context, chat Party, project, machine, event string) error {
	now := s.now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO presence (host, session, project, machine, first_seen_ms, last_seen_ms, last_event)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (host, session) DO UPDATE SET
		  project = excluded.project, machine = excluded.machine,
		  last_seen_ms = excluded.last_seen_ms, last_event = excluded.last_event`,
		chat.Host, chat.Session, project, machine, now, now, event)
	return err
}

// Seen returns the chats of one host seen in a project since a given time,
// most recently seen first.
func (s *Store) Seen(ctx context.Context, host, project string, since time.Time) ([]Presence, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT host, session, project, machine, last_seen_ms, last_event FROM presence
		WHERE host = ? AND (? = '' OR project = ?) AND last_seen_ms >= ?
		ORDER BY last_seen_ms DESC, session`, host, project, project, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Presence
	for rows.Next() {
		var p Presence
		var ms int64
		if err := rows.Scan(&p.Party.Host, &p.Party.Session, &p.Project, &p.Machine, &ms, &p.LastEvent); err != nil {
			return nil, err
		}
		p.LastSeen = time.UnixMilli(ms)
		out = append(out, p)
	}
	return out, rows.Err()
}

// LastSeen returns the presence record of one chat, if it has ever been seen.
func (s *Store) LastSeen(ctx context.Context, chat Party) (Presence, bool, error) {
	p := Presence{Party: chat}
	var ms int64
	err := s.db.QueryRowContext(ctx,
		`SELECT project, machine, last_seen_ms, last_event FROM presence WHERE host = ? AND session = ?`,
		chat.Host, chat.Session).Scan(&p.Project, &p.Machine, &ms, &p.LastEvent)
	if errors.Is(err, sql.ErrNoRows) {
		return Presence{}, false, nil
	}
	if err != nil {
		return Presence{}, false, err
	}
	p.LastSeen = time.UnixMilli(ms)
	return p, true, nil
}

// SetName makes a name point to one chat, on this computer, for every chat.
// A name is what the human calls a chat ("Frontend"); it is chosen by the
// human and never used to route anything it was not given for. Giving a name
// that another chat holds moves it, and the chat that held it is returned so
// the human can be told.
func (s *Store) SetName(ctx context.Context, name string, chat Party) (previous Party, moved bool, err error) {
	name = strings.TrimSpace(name)
	if err := CheckName(name); err != nil {
		return Party{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Party{}, false, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT host, session FROM names WHERE name = ?`, name).Scan(&previous.Host, &previous.Session)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Party{}, false, err
	default:
		moved = previous != chat
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO names (name, host, session, set_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET host = excluded.host, session = excluded.session, set_ms = excluded.set_ms`,
		name, chat.Host, chat.Session, s.now().UnixMilli()); err != nil {
		return Party{}, false, fmt.Errorf("store name: %w", err)
	}
	return previous, moved, tx.Commit()
}

// CheckName says whether a string can be a chat's name. A name is short, and
// has no colon, which is how it is told apart from a chat's id.
func CheckName(name string) error {
	if name == "" || len(name) > 40 {
		return fmt.Errorf("a name is 1 to 40 characters long")
	}
	if strings.ContainsAny(name, ":\n\r\t") {
		return fmt.Errorf("a name has no colon and stays on one line")
	}
	return nil
}

// Named returns the chat a name points to.
func (s *Store) Named(ctx context.Context, name string) (Party, bool, error) {
	var chat Party
	err := s.db.QueryRowContext(ctx, `SELECT host, session FROM names WHERE name = ?`, strings.TrimSpace(name)).Scan(&chat.Host, &chat.Session)
	if errors.Is(err, sql.ErrNoRows) {
		return Party{}, false, nil
	}
	return chat, err == nil, err
}

// NamesOf returns the names that point to a chat, oldest first.
func (s *Store) NamesOf(ctx context.Context, chat Party) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM names WHERE host = ? AND session = ? ORDER BY set_ms, name`, chat.Host, chat.Session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// PairOf returns the reviewer an asking chat is paired with.
func (s *Store) PairOf(ctx context.Context, asker Party) (Party, bool, error) {
	var reviewer Party
	err := s.db.QueryRowContext(ctx,
		`SELECT reviewer_host, reviewer_session FROM pairs WHERE asker_host = ? AND asker_session = ?`,
		asker.Host, asker.Session).Scan(&reviewer.Host, &reviewer.Session)
	if errors.Is(err, sql.ErrNoRows) {
		return Party{}, false, nil
	}
	return reviewer, err == nil, err
}

// SetPair makes reviewer the default reviewer of an asking chat. Requests
// already made keep the reviewer they were created with.
func (s *Store) SetPair(ctx context.Context, asker, reviewer Party) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pairs (asker_host, asker_session, reviewer_host, reviewer_session, created_ms)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (asker_host, asker_session) DO UPDATE SET
		  reviewer_host = excluded.reviewer_host, reviewer_session = excluded.reviewer_session,
		  created_ms = excluded.created_ms`,
		asker.Host, asker.Session, reviewer.Host, reviewer.Session, s.now().UnixMilli())
	return err
}

// Pairs lists every pairing, for the human.
func (s *Store) Pairs(ctx context.Context) (map[Party]Party, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT asker_host, asker_session, reviewer_host, reviewer_session FROM pairs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Party]Party{}
	for rows.Next() {
		var asker, reviewer Party
		if err := rows.Scan(&asker.Host, &asker.Session, &reviewer.Host, &reviewer.Session); err != nil {
			return nil, err
		}
		out[asker] = reviewer
	}
	return out, rows.Err()
}

// List returns the most recent requests, newest first, for the human.
func (s *Store) List(ctx context.Context, limit int) ([]Request, error) {
	return s.query(ctx, ` ORDER BY a.created_ms DESC, a.id DESC LIMIT ?`, limit)
}

// MarkShown records that a request's answer was handed to the asker.
func (s *Store) MarkShown(ctx context.Context, requestID, via string) error {
	req, err := s.Get(ctx, requestID)
	if err != nil {
		return err
	}
	if req.Answer == nil {
		return fmt.Errorf("request %s has no answer to mark as shown", requestID)
	}
	if req.Shown {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := addReceipt(ctx, tx, req.Answer.ID, "shown", via, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

// Counts reports how many requests and answers the store holds.
func (s *Store) Counts(ctx context.Context) (requests, answers int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(kind = 'ask'), 0), COALESCE(SUM(kind = 'reply'), 0) FROM messages`).Scan(&requests, &answers)
	return requests, answers, err
}

func addReceipt(ctx context.Context, tx *sql.Tx, messageID, state, detail string, at time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO receipts (message_id, state, detail, at_ms) VALUES (?, ?, ?, ?)`,
		messageID, state, detail, at.UnixMilli())
	return err
}

const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// NewID returns a 16-character id that sorts by creation time: nine
// characters of milliseconds followed by seven random ones.
func NewID(now time.Time) string {
	var id [16]byte
	ms := uint64(now.UnixMilli())
	for i := 8; i >= 0; i-- {
		id[i] = idAlphabet[ms&31]
		ms >>= 5
	}
	var random [7]byte
	if _, err := rand.Read(random[:]); err != nil {
		panic("dengon: no random source: " + err.Error())
	}
	for i, b := range random {
		id[9+i] = idAlphabet[b&31]
	}
	return string(id[:])
}
