package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// TitleTimeout bounds the whole title lookup. Titles are decoration: a slow or
// failing lookup must never hold up a review.
var TitleTimeout = 3 * time.Second

// Titles asks Codex for the titles of the given chats, by id. It returns a
// title for each chat that has one and that Codex could find; the others are
// simply absent from the result.
//
// It uses Codex's own app server and its documented `thread/read` call, which
// reads a chat's metadata without resuming it. Nothing here reads Codex's
// files: Codex does that itself, so a change in how it stores chats is its
// concern. The app server is described by its vendor as experimental, which is
// why every failure here is silent and why a title is never used to find or
// route anything. The chat's id stays its identity.
func Titles(ctx context.Context, threads []string) map[string]string {
	titles := map[string]string{}
	if len(threads) == 0 {
		return titles
	}
	binary, err := findBinary()
	if err != nil {
		return titles
	}
	ctx, cancel := context.WithTimeout(ctx, TitleTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "app-server")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return titles
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return titles
	}
	// If Codex has to be stopped, its output is closed half a second later
	// even when a process it started is still holding it open.
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return titles
	}
	// The process is always reaped, whatever path is taken out of here.
	defer func() {
		stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()

	send := func(message any) bool {
		line, err := json.Marshal(message)
		if err != nil {
			return false
		}
		_, err = stdin.Write(append(line, '\n'))
		return err == nil
	}
	// Request 0 opens the conversation; requests 1..n ask for one chat each.
	if !send(map[string]any{"method": "initialize", "id": 0, "params": map[string]any{
		"clientInfo": map[string]string{"name": "dengon", "title": "Dengon", "version": "0"}}}) {
		return titles
	}
	if !send(map[string]any{"method": "initialized"}) {
		return titles
	}
	for i, thread := range threads {
		if !send(map[string]any{"method": "thread/read", "id": i + 1,
			"params": map[string]any{"threadId": thread, "includeTurns": false}}) {
			return titles
		}
	}

	// The answers are read on the side, so that a Codex which never answers
	// costs the caller no more than the timeout.
	read := make(chan map[string]string, 1)
	go func() {
		found := map[string]string{}
		answered := 0
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<20), 8<<20)
		for answered < len(threads) && scanner.Scan() {
			var reply struct {
				ID     *int `json:"id"`
				Result struct {
					Thread struct {
						Name *string `json:"name"`
					} `json:"thread"`
				} `json:"result"`
			}
			if json.Unmarshal(scanner.Bytes(), &reply) != nil || reply.ID == nil {
				continue // a notification, or something this program does not know
			}
			index := *reply.ID - 1
			if index < 0 || index >= len(threads) {
				continue
			}
			answered++
			if name := reply.Result.Thread.Name; name != nil && *name != "" {
				found[threads[index]] = *name
			}
		}
		read <- found
	}()
	select {
	case found := <-read:
		return found
	case <-ctx.Done():
	}
	return titles
}
