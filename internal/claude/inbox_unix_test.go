//go:build !windows

package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// listen stands in for a chat's inbox and returns the lines it receives.
func listen(t *testing.T) (path string, received chan []string) {
	t.Helper()
	// Unix socket paths are short; a temp dir under /tmp keeps well inside the limit.
	dir, err := os.MkdirTemp("", "al")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path = filepath.Join(dir, "inbox.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	received = make(chan []string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var lines []string
		scanner := bufio.NewScanner(conn)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		for scanner.Scan() {
			lines = append(lines, scanner.Text())
		}
		received <- lines
	}()
	return path, received
}

func TestPostWritesTheProofLineThenTheMessage(t *testing.T) {
	path, received := listen(t)
	const text = "[Dengon] An answer.\n\nSecond paragraph with \"quotes\" and ünïcode."
	if err := Post(path, "the-token", text); err != nil {
		t.Fatal(err)
	}
	var lines []string
	select {
	case lines = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived at the inbox")
	}
	if len(lines) != 2 {
		t.Fatalf("want two lines, the proof and the message, got %d: %q", len(lines), lines)
	}
	var auth map[string]string
	if err := json.Unmarshal([]byte(lines[0]), &auth); err != nil || auth["type"] != "auth" || auth["token"] != "the-token" {
		t.Fatalf("first line must prove the sender belongs to the chat: %s", lines[0])
	}
	var message struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &message); err != nil {
		t.Fatalf("second line must be one JSON object: %v", err)
	}
	if message.Type != "user" || message.Message.Role != "user" || message.Message.Content != text {
		t.Fatalf("the message must arrive unchanged, got %+v", message)
	}
}

func TestPostWithoutATokenSendsOnlyTheMessage(t *testing.T) {
	path, received := listen(t)
	if err := Post(path, "", "hello"); err != nil {
		t.Fatal(err)
	}
	if lines := <-received; len(lines) != 1 {
		t.Fatalf("without a token there is no proof line, got %q", lines)
	}
}

func TestPostFailsPlainlyWhenThereIsNoInbox(t *testing.T) {
	if err := Post("", "token", "hello"); !errors.Is(err, ErrNoInbox) {
		t.Fatalf("no address: want ErrNoInbox, got %v", err)
	}
	if err := Post(filepath.Join(t.TempDir(), "gone.sock"), "token", "hello"); err == nil {
		t.Fatal("a chat that has closed must be reported as an error, not as delivered")
	}
}
