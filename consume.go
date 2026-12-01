package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// consume runs `lark-cli event consume key` and passes each line it prints
// to handle until ctx is done. It returns an error when the consumer exits
// for a reason that a restart does not fix.
func (b *bridge) consume(ctx context.Context, key string, handle func(ctx context.Context, line []byte)) error {
	backoff := time.Second
	for {
		cmd := exec.CommandContext(ctx, "lark-cli", "event", "consume", key, "--as", "bot")
		// The consumer exits gracefully when its stdin reaches EOF. Keep the
		// pipe open while running and close it to stop, instead of the
		// default SIGKILL.
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		cmd.Cancel = stdin.Close
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		cmd.Stderr = os.Stderr
		started := time.Now()
		if err := cmd.Start(); err != nil {
			return err
		}

		lines := bufio.NewReader(stdout)
		for {
			line, err := lines.ReadBytes('\n')
			if err != nil {
				break
			}
			handle(ctx, line)
		}

		err = cmd.Wait()
		if ctx.Err() != nil {
			return nil
		}
		// Exit codes 4 and 5 are network and internal failures. The others
		// are bad arguments, auth or scopes, or a deliberate stop.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || (exit.ExitCode() != 4 && exit.ExitCode() != 5) {
			return fmt.Errorf("lark-cli event consume %s exited: %v", key, err)
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		log.Printf("lark-cli event consume %s exited: %v; restarting in %v", key, err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// verdict matches a typed answer to a permission request. The ID alphabet is
// the one Claude Code uses: five lowercase letters without l.
var verdict = regexp.MustCompile(`(?i)^(y|yes|n|no)\s+([a-km-z]{5})$`)

// message handles one line of `lark-cli event consume im.message.receive_v1`:
// it forwards the message to the session, or drops it.
func (b *bridge) message(ctx context.Context, line []byte) {
	var ev struct {
		ChatID     string `json:"chat_id"`
		ChatType   string `json:"chat_type"` // p2p or group
		Content    string `json:"content"`   // rendered text; a mention appears as @name
		MessageID  string `json:"message_id"`
		SenderID   string `json:"sender_id"`
		SenderType string `json:"sender_type"` // user or bot
		Mentions   []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"mentions"`
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		log.Printf("message: %v: %s", err, line)
		return
	}

	if ev.SenderType != "user" || !b.allow[ev.SenderID] {
		return
	}
	text := ev.Content
	mentioned := false
	for _, m := range ev.Mentions {
		if m.ID == b.botID {
			mentioned = true
			text = strings.ReplaceAll(text, "@"+m.Name, "")
		}
	}
	if ev.ChatType == "group" && !mentioned {
		return
	}
	if b.seen[ev.MessageID] {
		return
	}
	b.seen[ev.MessageID] = true
	b.order = append(b.order, ev.MessageID)
	if len(b.order) > 1024 {
		delete(b.seen, b.order[0])
		b.order = b.order[1:]
	}
	text = strings.TrimSpace(text)

	method := "notifications/claude/channel"
	params := map[string]any{
		"content": text,
		"meta": map[string]string{
			"chat_id":    ev.ChatID,
			"message_id": ev.MessageID,
			"chat_type":  ev.ChatType,
			"sender_id":  ev.SenderID,
		},
	}
	answer := verdict.FindStringSubmatch(text)
	if answer != nil {
		behavior := "deny"
		if strings.EqualFold(answer[1][:1], "y") {
			behavior = "allow"
		}
		method = "notifications/claude/channel/permission"
		params = map[string]any{"request_id": strings.ToLower(answer[2]), "behavior": behavior}
	}

	// "stdio" is the ID mcp-go gives its only stdio session. This fails
	// until the session has sent initialize.
	if err := b.srv.SendNotificationToSpecificClient("stdio", method, params); err != nil {
		log.Printf("message %s not delivered: %v", ev.MessageID, err)
		return
	}
	if answer == nil {
		b.last.Store(&ev.MessageID)
	}
	// The reaction tells the sender that the message reached the session.
	if _, err := lark(ctx, "", "im", "reactions", "create", "--message-id="+ev.MessageID,
		"--data", `{"reaction_type":{"emoji_type":"Get"}}`, "--as", "bot"); err != nil {
		log.Print(err)
	}
}
