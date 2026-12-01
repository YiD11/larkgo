package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests run the built binary against a stand-in for lark-cli and speak
// MCP to it over stdio, the way Claude Code does.

const (
	owner    = "ou_owner" // the user the stand-in reports as logged in
	stranger = "ou_stranger"
	botName  = "Bot Name"
	timeout  = 10 * time.Second

	messages = "im.message.receive_v1"
	actions  = "card.action.trigger"
)

// larkCLI stands in for lark-cli. $FAKE holds its inputs and its logs:
//
//	events       messages that `event consume` prints once $FAKE/go exists
//	actions      card clicks that `event consume` prints as they are appended
//	exit.<key>   exit code for the next `event consume <key>`, used once
//	consume.log  "run <key>" per `event consume`, "eof <key>" when its stdin closed
//	im.log       arguments and stdin of every other command
const larkCLI = `#!/bin/sh
case "$1 $2" in
"auth status")
	echo '{"identities":{"user":{"openId":"ou_owner"}}}' ;;
"api GET")
	echo '{"ok":true,"data":{"open_id":"ou_bot"}}' ;;
"event consume")
	echo "run $3" >> "$FAKE/consume.log"
	code=$(cat "$FAKE/exit.$3" 2>/dev/null) && rm "$FAKE/exit.$3" && exit "$code"
	echo "[event] ready event_key=$3" >&2
	if [ "$3" = card.action.trigger ]; then
		touch "$FAKE/actions"
		tail -n +1 -f "$FAKE/actions" &
	else
		until [ -f "$FAKE/go" ]; do sleep 0.05; done
		cat "$FAKE/events"
	fi
	cat > /dev/null
	[ "$3" = card.action.trigger ] && kill $!
	echo "eof $3" >> "$FAKE/consume.log" ;;
*)
	case "$*" in *om_fail*) echo '{"ok":false,"error":{"message":"no such message"}}' >&2; exit 1 ;; esac
	body=$(cat)
	printf '%s\n%s\n\n' "$*" "$body" >> "$FAKE/im.log" ;;
esac
`

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "larkgo")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "larkgo")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "go build: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type proc struct {
	t    *testing.T
	dir  string // $FAKE
	cmd  *exec.Cmd
	in   io.WriteCloser
	msgs chan map[string]any // every JSON-RPC message larkgo writes
	id   int
	init map[string]any // result of initialize

	once sync.Once
	exit error
}

// launch starts larkgo. consumeExit, when not zero, is the exit code of the
// first `event consume` for messages.
func launch(t *testing.T, consumeExit int, events ...string) *proc {
	t.Helper()
	p := &proc{t: t, dir: t.TempDir(), msgs: make(chan map[string]any, 16)}
	p.write("lark-cli", larkCLI, 0o755)
	p.write("events", strings.Join(append(events, ""), "\n"), 0o644)
	if consumeExit != 0 {
		p.write("exit."+messages, strconv.Itoa(consumeExit), 0o644)
	}

	p.cmd = exec.Command(bin)
	p.cmd.Env = append(os.Environ(), "FAKE="+p.dir, "PATH="+p.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.cmd.Stderr = os.Stderr
	var err error
	if p.in, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		lines := bufio.NewScanner(out)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var m map[string]any
			if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
				t.Errorf("larkgo wrote a line that is not JSON: %s", lines.Bytes())
				continue
			}
			p.msgs <- m
		}
		close(p.msgs)
	}()
	t.Cleanup(func() { p.stop() })
	return p
}

// start launches larkgo, completes the MCP handshake and then lets the
// stand-in print its messages.
func start(t *testing.T, consumeExit int, events ...string) *proc {
	t.Helper()
	p := launch(t, consumeExit, events...)
	p.init = p.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "0"},
	})
	p.send(map[string]any{"method": "notifications/initialized"})
	p.write("go", "", 0o644)
	return p
}

func (p *proc) write(name, content string, mode os.FileMode) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(content), mode); err != nil {
		p.t.Fatal(err)
	}
}

// click has the stand-in print one card.action.trigger event.
func (p *proc) click(operator, token, requestID, behavior string) {
	p.t.Helper()
	value, _ := json.Marshal(map[string]string{"request_id": requestID, "behavior": behavior})
	p.action(operator, token, string(value))
}

// action is click for a button with an arbitrary value.
func (p *proc) action(operator, token, value string) {
	p.t.Helper()
	line, _ := json.Marshal(map[string]any{
		"type":         "card.action.trigger",
		"operator_id":  operator,
		"message_id":   "om_card",
		"chat_id":      "oc_1",
		"token":        token,
		"action_tag":   "button",
		"action_value": value,
	})
	f, err := os.OpenFile(filepath.Join(p.dir, "actions"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		p.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		p.t.Fatal(err)
	}
}

func (p *proc) send(msg map[string]any) {
	p.t.Helper()
	msg["jsonrpc"] = "2.0"
	line, err := json.Marshal(msg)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.in.Write(append(line, '\n')); err != nil {
		p.t.Fatal(err)
	}
}

// next returns the next message larkgo writes.
func (p *proc) next() map[string]any {
	p.t.Helper()
	select {
	case m, ok := <-p.msgs:
		if !ok {
			p.t.Fatal("larkgo closed stdout")
		}
		return m
	case <-time.After(timeout):
		p.t.Fatal("no message from larkgo")
	}
	return nil
}

// notification returns the params of the next message, which must be a
// notification of the given method.
func (p *proc) notification(method string) map[string]any {
	p.t.Helper()
	m := p.next()
	if m["method"] != method {
		p.t.Fatalf("got %v, want a %s notification", m, method)
	}
	return m["params"].(map[string]any)
}

// call sends a request and returns its result.
func (p *proc) call(method string, params map[string]any) map[string]any {
	p.t.Helper()
	p.id++
	p.send(map[string]any{"id": p.id, "method": method, "params": params})
	m := p.next()
	result, ok := m["result"].(map[string]any)
	if !ok || m["id"] != float64(p.id) {
		p.t.Fatalf("%s: got %v, want a result", method, m)
	}
	return result
}

// log waits until the named log contains want and returns the whole log.
func (p *proc) log(name, want string) string {
	p.t.Helper()
	var content []byte
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		content, _ = os.ReadFile(filepath.Join(p.dir, name))
		if strings.Contains(string(content), want) {
			return string(content)
		}
	}
	p.t.Fatalf("%s does not contain %q:\n%s", name, want, content)
	return ""
}

// sent waits until lark-cli has run n times with the given arguments and
// returns the JSON that the last of those runs read from stdin.
func (p *proc) sent(args string, n int) map[string]any {
	p.t.Helper()
	var content []byte
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		content, _ = os.ReadFile(filepath.Join(p.dir, "im.log"))
		runs := strings.Split(string(content), args+"\n")
		if len(runs) <= n {
			continue
		}
		stdin, _, _ := strings.Cut(runs[n], "\n")
		var body map[string]any
		if err := json.Unmarshal([]byte(stdin), &body); err != nil {
			p.t.Fatalf("%s read %q from stdin: %v", args, stdin, err)
		}
		return body
	}
	p.t.Fatalf("lark-cli did not run %d times with %q:\n%s", n, args, content)
	return nil
}

// stop closes larkgo's stdin, as Claude Code does on exit, and returns how
// larkgo exited.
func (p *proc) stop() error {
	p.once.Do(func() {
		os.WriteFile(filepath.Join(p.dir, "go"), nil, 0o644)
		p.in.Close()
		done := make(chan error, 1)
		go func() { done <- p.cmd.Wait() }()
		select {
		case p.exit = <-done:
		case <-time.After(timeout):
			p.cmd.Process.Kill()
			p.exit = fmt.Errorf("larkgo did not exit")
		}
	})
	return p.exit
}

// message returns an im.message.receive_v1 event as lark-cli prints it.
func message(id, chatType, sender, content string, mentionsBot bool) string {
	ev := map[string]any{
		"type":         messages,
		"chat_id":      "oc_1",
		"chat_type":    chatType,
		"content":      content,
		"message_id":   id,
		"message_type": "text",
		"sender_id":    sender,
		"sender_type":  "user",
	}
	if mentionsBot {
		ev["content"] = "@" + botName + " " + content
		ev["mentions"] = []map[string]string{{"key": "@_user_1", "id": "ou_bot", "name": botName}}
	}
	line, _ := json.Marshal(ev)
	return string(line)
}

// buttons returns the callback value of every button in a card.
func buttons(node any) []string {
	var values []string
	switch node := node.(type) {
	case []any:
		for _, child := range node {
			values = append(values, buttons(child)...)
		}
	case map[string]any:
		if node["tag"] == "button" {
			value := node["behaviors"].([]any)[0].(map[string]any)["value"].(map[string]any)
			return []string{fmt.Sprint(value["request_id"], " ", value["behavior"])}
		}
		for _, child := range node {
			values = append(values, buttons(child)...)
		}
	}
	return values
}

func TestDeclaresChannel(t *testing.T) {
	p := start(t, 0)

	capabilities := p.init["capabilities"].(map[string]any)
	experimental, _ := capabilities["experimental"].(map[string]any)
	for _, name := range []string{"claude/channel", "claude/channel/permission"} {
		if _, ok := experimental[name]; !ok {
			t.Errorf("capabilities.experimental lacks %q: %v", name, experimental)
		}
	}
	tools := p.call("tools/list", map[string]any{})["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "reply" {
		t.Errorf("tools = %v, want only reply", tools)
	}
}

func TestForwardsMessages(t *testing.T) {
	p := start(t, 0,
		message("om_1", "group", owner, "hello there", true),
		message("om_2", "group", stranger, "from someone else", true),
		message("om_3", "group", owner, "not addressed to the bot", false),
		message("om_1", "group", owner, "hello there", true), // delivered twice
		message("om_4", "p2p", owner, "direct", false),
	)

	// Events are handled in order, so om_4 arriving second shows that the
	// three in between were dropped.
	for _, want := range []struct{ id, chatType, content string }{
		{"om_1", "group", "hello there"},
		{"om_4", "p2p", "direct"},
	} {
		params := p.notification("notifications/claude/channel")
		if params["content"] != want.content {
			t.Errorf("content = %q, want %q", params["content"], want.content)
		}
		meta := params["meta"].(map[string]any)
		for key, value := range map[string]string{"chat_id": "oc_1", "message_id": want.id, "chat_type": want.chatType, "sender_id": owner} {
			if meta[key] != value {
				t.Errorf("meta[%s] = %v, want %s", key, meta[key], value)
			}
		}
	}

	reactions := p.log("im.log", "im reactions create --message-id=om_4")
	if n := strings.Count(reactions, "im reactions create"); n != 2 {
		t.Errorf("%d reactions, want one per forwarded message:\n%s", n, reactions)
	}
}

func TestRecognizesTypedVerdicts(t *testing.T) {
	p := start(t, 0,
		message("om_1", "group", owner, "yes abcde", true),
		message("om_2", "p2p", owner, "NO Abcde", false),
		message("om_3", "p2p", stranger, "yes abcde", false),
		message("om_4", "p2p", owner, "yes please", false),
	)

	for _, behavior := range []string{"allow", "deny"} {
		params := p.notification("notifications/claude/channel/permission")
		if params["request_id"] != "abcde" || params["behavior"] != behavior {
			t.Errorf("verdict = %v, want abcde %s", params, behavior)
		}
	}
	// Anything else is an ordinary message.
	if params := p.notification("notifications/claude/channel"); params["content"] != "yes please" {
		t.Errorf("content = %q, want %q", params["content"], "yes please")
	}
}

func TestReply(t *testing.T) {
	p := start(t, 0)
	reply := func(id, text string) map[string]any {
		return p.call("tools/call", map[string]any{"name": "reply", "arguments": map[string]any{"message_id": id, "text": text}})
	}

	if result := reply("om_9", "**done**\nsecond line"); result["isError"] == true {
		t.Fatalf("reply failed: %v", result)
	}
	p.log("im.log", "im +messages-reply --message-id=om_9 --markdown - --as bot\n**done**\nsecond line\n")

	result := reply("om_fail", "x")
	if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "no such message") {
		t.Errorf("result = %v, want the lark-cli error", result)
	}
}

func TestRelaysPermissionRequest(t *testing.T) {
	const (
		reply  = "im +messages-reply --message-id=om_1 --msg-type interactive --content - --as bot"
		update = "api POST /open-apis/interactive/v1/card/update --as bot --data -"
	)
	request := func(id string) map[string]any {
		return map[string]any{
			"method": "notifications/claude/channel/permission_request",
			"params": map[string]any{"request_id": id, "tool_name": "Bash", "description": "List files", "input_preview": `{"command":"ls"}`},
		}
	}
	// describes reports whether a card still shows what was asked.
	describes := func(card any) bool {
		text := fmt.Sprint(card)
		return strings.Contains(text, "Bash") && strings.Contains(text, "List files") && strings.Contains(text, `{"command":"ls"}`)
	}
	answer := func(p *proc, id, behavior string) {
		t.Helper()
		params := p.notification("notifications/claude/channel/permission")
		if params["request_id"] != id || params["behavior"] != behavior {
			t.Errorf("verdict = %v, want %s %s", params, id, behavior)
		}
	}

	t.Run("as a card under the last message", func(t *testing.T) {
		p := start(t, 0, message("om_1", "p2p", owner, "do it", false))
		p.notification("notifications/claude/channel")
		p.log("im.log", "im reactions create --message-id=om_1")

		p.send(request("abcde"))
		prompt := p.sent(reply, 1)
		if !describes(prompt) || !strings.Contains(fmt.Sprint(prompt), "yes abcde") {
			t.Errorf("card lacks the request or the typed answer: %v", prompt)
		}
		if got := fmt.Sprint(buttons(prompt)); got != "[abcde allow abcde deny]" {
			t.Errorf("buttons answer %s, want allow and deny for abcde", got)
		}

		// Clicks are handled in order, so the first verdict being the
		// owner's allow shows that the three before it were ignored.
		p.click(stranger, "tok_0", "abcde", "deny")
		p.click(owner, "tok_0", "zzzzz", "deny")       // not a request that was relayed
		p.action(owner, "tok_0", `{"action":"other"}`) // a card larkgo did not send
		p.click(owner, "tok_1", "abcde", "allow")
		answer(p, "abcde", "allow")

		answered := p.sent(update, 1)
		if answered["token"] != "tok_1" || !describes(answered["card"]) || len(buttons(answered["card"])) != 0 {
			t.Errorf("update = %v, want the request without buttons, by token tok_1", answered)
		}

		// A card answers once: the next verdict belongs to the next request.
		p.click(owner, "tok_2", "abcde", "deny")
		p.send(request("fghij"))
		p.sent(reply, 2)
		p.click(owner, "tok_3", "fghij", "deny")
		answer(p, "fghij", "deny")
		if prompt, denied := p.sent(reply, 2), p.sent(update, 2); fmt.Sprint(denied["card"]) == fmt.Sprint(prompt) || fmt.Sprint(denied["card"]) == fmt.Sprint(answered["card"]) {
			t.Errorf("a denied card looks like a waiting or an allowed one: %v", denied)
		}
	})

	t.Run("nowhere before any message", func(t *testing.T) {
		p := start(t, 0)
		p.send(request("abcde"))
		p.call("tools/call", map[string]any{"name": "reply", "arguments": map[string]any{"message_id": "om_9", "text": "x"}})
		if replies := p.log("im.log", "--message-id=om_9"); strings.Count(replies, "+messages-reply") != 1 {
			t.Errorf("a card was sent:\n%s", replies)
		}
	})
}

func TestStopsConsumersByClosingStdin(t *testing.T) {
	p := start(t, 0)
	if err := p.stop(); err != nil {
		t.Errorf("larkgo exited with %v", err)
	}
	for _, key := range []string{messages, actions} {
		p.log("consume.log", "eof "+key)
	}
}

func TestRestartsConsumer(t *testing.T) {
	p := start(t, 4, message("om_1", "p2p", owner, "after restart", false))
	if params := p.notification("notifications/claude/channel"); params["content"] != "after restart" {
		t.Errorf("content = %q", params["content"])
	}
	runs := p.log("consume.log", "run "+messages)
	if n := strings.Count(runs, "run "+messages); n != 2 {
		t.Errorf("the message consumer ran %d times, want 2:\n%s", n, runs)
	}
}

func TestExitsWhenConsumerCannotRun(t *testing.T) {
	p := launch(t, 3)
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("larkgo exited with 0")
		}
		p.once.Do(func() {}) // already waited for
	case <-time.After(timeout):
		t.Error("larkgo kept running")
	}
}
