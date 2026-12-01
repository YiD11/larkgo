package main

import (
	"context"
	"encoding/json"
	"log"
)

// permission is a tool call that waits for approval, as Claude Code
// describes it in notifications/claude/channel/permission_request.
type permission struct {
	tool        string
	description string
	preview     string // the tool's arguments
}

// card renders a permission request as a Feishu card. behavior is "" while
// the request waits for an answer; after that the answer replaces the buttons.
func card(id string, p permission, behavior string) map[string]any {
	// description and preview are untrusted, so they are plain text rather
	// than Markdown.
	text := func(content string) map[string]any {
		return map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": content}}
	}
	title, template := "Claude 请求执行 "+p.tool, "orange"
	elements := []any{text(p.description), text(p.preview)}
	switch behavior {
	case "allow":
		title, template = "已允许 "+p.tool, "green"
	case "deny":
		title, template = "已拒绝 "+p.tool, "red"
	default:
		button := func(label, kind, behavior string) map[string]any {
			return map[string]any{"tag": "column", "width": "weighted", "weight": 1, "elements": []any{map[string]any{
				"tag":   "button",
				"type":  kind,
				"width": "fill",
				"text":  map[string]any{"tag": "plain_text", "content": label},
				// Comes back as action_value of card.action.trigger.
				"behaviors": []any{map[string]any{"type": "callback", "value": map[string]string{"request_id": id, "behavior": behavior}}},
			}}}
		}
		elements = append(elements,
			map[string]any{"tag": "column_set", "columns": []any{button("允许", "primary_filled", "allow"), button("拒绝", "danger", "deny")}},
			map[string]any{"tag": "div", "text": map[string]any{
				"tag": "plain_text", "text_size": "notation", "text_color": "grey",
				"content": "也可以回复「yes " + id + "」或「no " + id + "」",
			}},
		)
	}
	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{"title": map[string]any{"tag": "plain_text", "content": title}, "template": template},
		"body":   map[string]any{"elements": elements},
	}
}

// action handles one line of `lark-cli event consume card.action.trigger`:
// a click on a button of a permission card.
func (b *bridge) action(ctx context.Context, line []byte) {
	var ev struct {
		OperatorID string `json:"operator_id"`
		Token      string `json:"token"`        // updates the card that was clicked
		Value      string `json:"action_value"` // the button's value, as JSON
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		log.Printf("card action: %v: %s", err, line)
		return
	}
	if !b.allow[ev.OperatorID] {
		return
	}
	var answer struct {
		RequestID string `json:"request_id"`
		Behavior  string `json:"behavior"`
	}
	// Cards that larkgo did not send have other values.
	if json.Unmarshal([]byte(ev.Value), &answer) != nil || (answer.Behavior != "allow" && answer.Behavior != "deny") {
		return
	}
	b.mu.Lock()
	request, ok := b.pending[answer.RequestID]
	delete(b.pending, answer.RequestID)
	b.mu.Unlock()
	if !ok {
		return
	}

	if err := b.srv.SendNotificationToSpecificClient("stdio", "notifications/claude/channel/permission",
		map[string]any{"request_id": answer.RequestID, "behavior": answer.Behavior}); err != nil {
		log.Printf("answer to %s not delivered: %v", answer.RequestID, err)
		return
	}
	update, _ := json.Marshal(map[string]any{"token": ev.Token, "card": card(answer.RequestID, request, answer.Behavior)})
	if _, err := lark(ctx, string(update), "api", "POST", "/open-apis/interactive/v1/card/update", "--as", "bot", "--data", "-"); err != nil {
		log.Print(err)
	}
}
