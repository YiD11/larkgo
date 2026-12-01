# larkgo

A Claude Code [channel](https://code.claude.com/docs/en/channels) for Feishu/Lark. Messages sent to your [lark-cli](https://github.com/larksuite/cli) bot arrive in a running Claude Code session, the session answers through a `reply` tool, and tool approval prompts can be answered from Feishu.

```
Feishu ──▶ lark-cli event consume ──▶ larkgo ──(stdio MCP)──▶ Claude Code
Feishu ◀── lark-cli im +messages-reply ◀── larkgo ◀── reply tool
```

larkgo holds no Feishu credentials. It reads events from and sends through lark-cli, as the bot.

## Requirements

- lark-cli with the bot identity ready, and the app subscribed to the `im.message.receive_v1` event and the `card.action.trigger` callback.
- Claude Code CLI signed in with a claude.ai account or a Console API key. Channels are a research preview, and a custom channel loads only with `--dangerously-load-development-channels`.

## Usage

```bash
go install github.com/YiD11/larkgo@latest
```

Register it in `.mcp.json` of a project, or in `~/.claude.json`:

```json
{
  "mcpServers": {
    "larkgo": { "command": "larkgo" }
  }
}
```

```bash
claude --dangerously-load-development-channels server:larkgo
```

## Forwarded messages

A message is forwarded when its sender is allowed and, in a group, it mentions the bot. Direct messages need no mention.

| Flag | Meaning |
|---|---|
| `--allow <open_id>` | A sender whose messages are forwarded. Repeatable. Without it, the only allowed sender is the user logged in to lark-cli. |

A forwarded message gets a `Get` reaction once larkgo has handed it to the session. Claude sees it as:

```
<channel source="larkgo" chat_id="oc_..." message_id="om_..." chat_type="group" sender_id="ou_...">
the text, without the mention of the bot
</channel>
```

## Approvals

When a tool call waits for approval, larkgo replies to the last forwarded message with a card that shows the request and two buttons. A click by an allowed sender answers the request, and the card then shows the answer instead of the buttons. Typing `yes <id>` or `no <id>` with the five-letter ID on the card works too; in a group, mention the bot. The dialog in the terminal stays open, and the first answer applies.
