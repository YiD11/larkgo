// larkgo is a Claude Code channel for Feishu/Lark. It forwards messages sent
// to the lark-cli bot into the Claude Code session that started it, and lets
// the session answer through the reply tool.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const instructions = `Messages from Feishu arrive as <channel source="larkgo" chat_id="..." message_id="..." chat_type="..." sender_id="...">.
The sender cannot see this terminal. Everything they should read must be sent with the reply tool, passing the message_id from the tag.
Reply to every message, in the sender's language. A reply that reports a result is sent only after the work has finished, never in the same step as the tools it describes. For a long task, also reply once when you start.
For other Feishu operations (attachments, reactions, documents) use lark-cli with the chat_id / message_id from the tag.`

type bridge struct {
	srv   *server.MCPServer
	allow map[string]bool // open_ids whose messages are forwarded
	botID string          // open_id of the bot itself

	// seen and order hold the last 1024 message_ids; only message touches them.
	seen  map[string]bool
	order []string

	// last is the message_id most recently forwarded to the session.
	// Permission cards are sent as replies to it.
	last atomic.Pointer[string]

	// pending holds, by request_id, the permission requests whose card has
	// not been answered.
	mu      sync.Mutex
	pending map[string]permission
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("larkgo: ")

	b := &bridge{allow: map[string]bool{}, seen: map[string]bool{}, pending: map[string]permission{}}
	flag.Func("allow", "open_id of a sender whose messages are forwarded; repeatable (default: the user logged in to lark-cli)", func(v string) error {
		b.allow[v] = true
		return nil
	})
	flag.Parse()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	if len(b.allow) == 0 {
		out, err := lark(ctx, "", "auth", "status")
		if err != nil {
			log.Fatal(err)
		}
		var status struct {
			Identities struct {
				User struct {
					OpenID string `json:"openId"`
				} `json:"user"`
			} `json:"identities"`
		}
		if err := json.Unmarshal(out, &status); err != nil {
			log.Fatalf("lark-cli auth status: %v", err)
		}
		if status.Identities.User.OpenID == "" {
			log.Fatal("no --allow given and lark-cli has no logged-in user")
		}
		b.allow[status.Identities.User.OpenID] = true
	}

	out, err := lark(ctx, "", "api", "GET", "/open-apis/bot/v3/info", "--as", "bot")
	if err != nil {
		log.Fatal(err)
	}
	var info struct {
		Data struct {
			OpenID string `json:"open_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		log.Fatalf("lark-cli bot info: %v", err)
	}
	if info.Data.OpenID == "" {
		log.Fatalf("lark-cli bot info has no open_id: %s", out)
	}
	b.botID = info.Data.OpenID

	b.srv = server.NewMCPServer("larkgo", "0.1.0",
		server.WithExperimental(map[string]any{
			"claude/channel":            map[string]any{},
			"claude/channel/permission": map[string]any{},
		}),
		server.WithToolCapabilities(false),
		server.WithInstructions(instructions),
	)

	b.srv.AddTool(mcp.NewTool("reply",
		mcp.WithDescription("Reply to a Feishu message. The sender only sees what is sent with this tool."),
		mcp.WithString("message_id", mcp.Required(), mcp.Description("message_id attribute of the <channel> tag being answered")),
		mcp.WithString("text", mcp.Required(), mcp.Description("Reply body in Markdown")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := req.RequireString("message_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		text, err := req.RequireString("text")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if _, err := lark(ctx, text, "im", "+messages-reply", "--message-id="+id, "--markdown", "-", "--as", "bot"); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("sent"), nil
	})

	// Claude Code sends this when a tool call waits for approval. The answer
	// comes back as a click on the card, handled in action, or as a typed
	// message, recognized in message.
	b.srv.AddNotificationHandler("notifications/claude/channel/permission_request", func(ctx context.Context, n mcp.JSONRPCNotification) {
		last := b.last.Load()
		if last == nil {
			return
		}
		p := n.Params.AdditionalFields
		id, _ := p["request_id"].(string)
		var request permission
		request.tool, _ = p["tool_name"].(string)
		request.description, _ = p["description"].(string)
		request.preview, _ = p["input_preview"].(string)
		b.mu.Lock()
		b.pending[id] = request
		b.mu.Unlock()
		content, _ := json.Marshal(card(id, request, ""))
		// The handler runs on the goroutine that reads stdin.
		go func() {
			if _, err := lark(ctx, string(content), "im", "+messages-reply", "--message-id="+*last,
				"--msg-type", "interactive", "--content", "-", "--as", "bot"); err != nil {
				log.Print(err)
			}
		}()
	})

	var consumers sync.WaitGroup
	for key, handle := range map[string]func(context.Context, []byte){
		"im.message.receive_v1": b.message,
		"card.action.trigger":   b.action,
	} {
		consumers.Go(func() {
			if err := b.consume(ctx, key, handle); ctx.Err() == nil {
				log.Fatal(err)
			}
		})
	}

	// Returns when Claude Code closes stdin, or on SIGTERM / SIGINT.
	if err := server.ServeStdio(b.srv); err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
	}
	stop()
	consumers.Wait()
}

// lark runs lark-cli with stdin as its standard input and returns its
// standard output.
func lark(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "lark-cli", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("lark-cli %s: %w: %s%s", strings.Join(args[:2], " "), err, out, exit.Stderr)
		}
		return nil, fmt.Errorf("lark-cli: %w", err)
	}
	return out, nil
}
