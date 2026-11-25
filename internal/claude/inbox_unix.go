//go:build !windows

package claude

import (
	"fmt"
	"net"
	"time"
)

// Post writes one message into the chat inbox at socketPath, a Unix domain
// socket. A nil error means the bytes were handed over. Claude Code sends no
// acknowledgement, so it does not mean the chat displayed the message.
func Post(socketPath, token, text string) error {
	if socketPath == "" {
		return ErrNoInbox
	}
	payload, err := frames(token, text)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", socketPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("reach the chat inbox: %w", err)
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(payload); err != nil {
		return fmt.Errorf("write to the chat inbox: %w", err)
	}
	return nil
}
