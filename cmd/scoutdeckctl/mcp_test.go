package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPProtocolAndAllTools(t *testing.T) {
	type callRec struct {
		auth, method, path, body string
	}
	var calls []callRec
	c := client{
		base:  "http://127.0.0.1:8765",
		token: "tok",
		http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			calls = append(calls, callRec{
				auth:   r.Header.Get("Authorization"),
				method: r.Method,
				path:   r.URL.RequestURI(),
				body:   string(b),
			})
			switch r.URL.Path {
			case "/v1/screenshot.jpg":
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:       io.NopCloser(bytes.NewReader([]byte{0xff, 0xd8, 0xff})),
				}, nil
			case "/v1/microphone.wav":
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"audio/wav"}},
					Body:       io.NopCloser(bytes.NewReader([]byte("RIFF"))),
				}, nil
			case "/v1/say":
				return &http.Response{
					StatusCode: 409,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"speaker busy"}`)),
				}, nil
			default:
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				}, nil
			}
		})},
	}

	in := strings.Join([]string{
		`{invalid-json`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"scoutdeck_status"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"scoutdeck_look"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"scoutdeck_move","arguments":{"distance_m":1.2,"speed":0.2}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"scoutdeck_turn","arguments":{"degrees":90}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"scoutdeck_stop"}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"scoutdeck_dock"}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"scoutdeck_say","arguments":{"text":"hello"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"scoutdeck_listen","arguments":{"seconds":2}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"scoutdeck_light","arguments":{"setting":"bright"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"scoutdeck_light","arguments":{"setting":"bogus"}}}`,
		`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"scoutdeck_events","arguments":{"limit":5}}}`,
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"scoutdeck_guard","arguments":{"armed":true,"objects":false}}}`,
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"scoutdeck_guard","arguments":{"objects":true}}}`,
		`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"scoutdeck_routes"}}`,
		`{"jsonrpc":"2.0","id":18,"method":"tools/call","params":{"name":"scoutdeck_patrol","arguments":{"route":"kitchen run"}}}`,
		`{"jsonrpc":"2.0","id":19,"method":"tools/call","params":{"name":"scoutdeck_patrol","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"scoutdeck_record","arguments":{"action":"start"}}}`,
		`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"scoutdeck_record","arguments":{"action":"pause"}}}`,
		`{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"scoutdeck_health"}}`,
		`{"jsonrpc":"2.0","id":23,"method":"tools/call","params":"not-an-object"}`,
		`{"jsonrpc":"2.0","id":24,"method":"tools/call","params":{"name":"nope"}}`,
		`{"jsonrpc":"2.0","id":25,"method":"bogus"}`,
	}, "\n")

	var out bytes.Buffer
	if err := serveMCP(context.Background(), c, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, m)
	}
	if len(msgs) != 26 {
		t.Fatalf("want 26 replies (notification skipped), got %d", len(msgs))
	}

	// id=null parse error (-32700)
	if code := msgs[0]["error"].(map[string]any)["code"]; code != float64(-32700) {
		t.Fatalf("parse error code = %v, want -32700", code)
	}
	// initialize
	if v := msgs[1]["result"].(map[string]any)["protocolVersion"]; v != "2025-03-26" {
		t.Fatalf("version %v", v)
	}
	// ping
	if msgs[2]["result"] == nil || msgs[2]["error"] != nil {
		t.Fatalf("ping failed: %+v", msgs[2])
	}
	// tools/list: verify all 15 tools exist
	toolList := msgs[3]["result"].(map[string]any)["tools"].([]any)
	if len(toolList) != 15 {
		t.Fatalf("tool count = %d, want 15", len(toolList))
	}
	seenTools := map[string]bool{}
	for _, raw := range toolList {
		seenTools[raw.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{
		"scoutdeck_status", "scoutdeck_look", "scoutdeck_move", "scoutdeck_turn", "scoutdeck_stop",
		"scoutdeck_dock", "scoutdeck_say", "scoutdeck_listen", "scoutdeck_light", "scoutdeck_events",
		"scoutdeck_guard", "scoutdeck_routes", "scoutdeck_patrol", "scoutdeck_record", "scoutdeck_health",
	} {
		if !seenTools[want] {
			t.Fatalf("missing tool %s in tools/list", want)
		}
	}

	// Verify content & isError assertions for tool calls.
	assertToolOK := func(idx int, wantType string) {
		t.Helper()
		res := msgs[idx]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("msg %d unexpectedly returned isError=true: %+v", idx, res)
		}
		content := res["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["type"] != wantType {
			t.Fatalf("msg %d content = %+v, want type %s", idx, content, wantType)
		}
	}
	assertToolErr := func(idx int, wantSub string) {
		t.Helper()
		res := msgs[idx]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); !isErr {
			t.Fatalf("msg %d expected isError=true, got %+v", idx, res)
		}
		txt := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(txt, wantSub) {
			t.Fatalf("msg %d error = %q, want %q", idx, txt, wantSub)
		}
	}

	assertToolOK(4, "text")   // scoutdeck_status
	assertToolOK(5, "image")  // scoutdeck_look
	assertToolOK(6, "text")   // scoutdeck_move
	assertToolOK(7, "text")   // scoutdeck_turn
	assertToolOK(8, "text")   // scoutdeck_stop
	assertToolOK(9, "text")   // scoutdeck_dock
	assertToolErr(10, "409")  // scoutdeck_say HTTP error propagation
	assertToolOK(11, "audio") // scoutdeck_listen
	assertToolOK(12, "text")  // scoutdeck_light valid
	assertToolErr(13, "setting")
	assertToolOK(14, "text") // scoutdeck_events
	assertToolOK(15, "text") // scoutdeck_guard valid
	assertToolErr(16, "armed")
	assertToolOK(17, "text") // scoutdeck_routes
	assertToolOK(18, "text") // scoutdeck_patrol valid
	assertToolErr(19, "route")
	assertToolOK(20, "text") // scoutdeck_record valid
	assertToolErr(21, "action")
	assertToolOK(22, "text") // scoutdeck_health

	// Invalid params (-32602), unknown tool (-32602), unknown method (-32601)
	if code := msgs[23]["error"].(map[string]any)["code"]; code != float64(-32602) {
		t.Fatalf("invalid params code = %v, want -32602", code)
	}
	if code := msgs[24]["error"].(map[string]any)["code"]; code != float64(-32602) {
		t.Fatalf("unknown tool code = %v, want -32602", code)
	}
	if code := msgs[25]["error"].(map[string]any)["code"]; code != float64(-32601) {
		t.Fatalf("unknown method code = %v, want -32601", code)
	}

	// Verify exact HTTP calls (invalid local validations made no HTTP call).
	wantCalls := []struct {
		method, path, body string
	}{
		{"GET", "/v1/status", ""},
		{"GET", "/v1/screenshot.jpg", ""},
		{"POST", "/v1/move", `{"distance_m":1.2,"speed":0.2}`},
		{"POST", "/v1/turn", `{"degrees":90}`},
		{"POST", "/v1/stop", ""},
		{"POST", "/v1/dock", `{"timeout_seconds":300}`},
		{"POST", "/v1/say", `{"text":"hello"}`},
		{"GET", "/v1/microphone.wav?seconds=2", ""},
		{"POST", "/v1/light", `{"command":1}`},
		{"GET", "/v1/events?limit=5", ""},
		{"POST", "/v1/guard", `{"armed":true,"objects":false}`},
		{"GET", "/v1/routes", ""},
		{"POST", "/v1/routes/kitchen%20run/run", ""},
		{"POST", "/v1/record/start", ""},
		{"GET", "/v1/health", ""},
	}
	if len(calls) != len(wantCalls) {
		t.Fatalf("HTTP calls = %d, want %d: %+v", len(calls), len(wantCalls), calls)
	}
	for i, w := range wantCalls {
		got := calls[i]
		if got.auth != "Bearer tok" || got.method != w.method || got.path != w.path || got.body != w.body {
			t.Fatalf("call %d = %+v, want %+v", i, got, w)
		}
	}
}

// mcpRig runs serveMCP on a pipe that stays open, against a fake app: a move
// lasts until a stop arrives or its request is closed, as in the real one.
type mcpRig struct {
	t      *testing.T
	in     *io.PipeWriter
	out    *bufio.Scanner
	cancel context.CancelFunc
	done   chan error
	moving chan struct{} // receives once per started move or dock
	free   chan struct{} // closed or sent to: ends a move normally, lets a dock reply

	mu     sync.Mutex
	log    []string
	halted chan struct{} // closed by a stop while a move runs
}

func newMCPRig(t *testing.T, stopsMove bool) *mcpRig {
	r := &mcpRig{t: t, done: make(chan error, 1), moving: make(chan struct{}, 8), free: make(chan struct{}, 8)}
	c := client{base: "http://127.0.0.1:8765", token: "tok", http: &http.Client{Transport: roundTripFunc(func(q *http.Request) (*http.Response, error) {
		path := q.URL.Path
		halted := make(chan struct{})
		r.mu.Lock()
		r.log = append(r.log, path)
		if path == "/v1/move" {
			r.halted = halted
		} else if path == "/v1/stop" && r.halted != nil && stopsMove {
			close(r.halted)
			r.halted = nil
		}
		r.mu.Unlock()
		body := `{"path":"` + path + `"}`
		if path == "/v1/move" || path == "/v1/dock" {
			r.moving <- struct{}{}
			select {
			case <-halted:
				body = `{"completed":false,"stopped_by":"cancelled"}`
			case <-r.free:
			case <-q.Context().Done():
				return nil, q.Context().Err()
			}
		}
		r.mu.Lock()
		r.log = append(r.log, path+" answered")
		r.mu.Unlock()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	r.in, r.out, r.cancel = inW, bufio.NewScanner(outR), cancel
	go func() { r.done <- serveMCP(ctx, c, inR, outW) }()
	t.Cleanup(func() { cancel(); inW.Close(); outR.Close() })
	return r
}

func toolCall(id int, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"scoutdeck_%s","arguments":%s}}`, id, name, args)
}

func (r *mcpRig) send(lines ...string) {
	r.t.Helper()
	if _, err := io.WriteString(r.in, strings.Join(lines, "\n")+"\n"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *mcpRig) wait(ch <-chan struct{}) {
	r.t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the fake app was not called")
	}
}

// want reads the next reply and checks its id, error flag and text.
func (r *mcpRig) want(id int, isErr bool, text string) {
	r.t.Helper()
	got := make(chan bool, 1)
	go func() { got <- r.out.Scan() }()
	select {
	case ok := <-got:
		if !ok {
			r.t.Fatalf("no reply %d", id)
		}
	case <-time.After(5 * time.Second):
		r.t.Fatalf("reply %d did not come", id)
	}
	var m struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &m); err != nil {
		r.t.Fatal(err)
	}
	if m.ID != id || m.Result.IsError != isErr || text != "" && (len(m.Result.Content) != 1 || !strings.Contains(m.Result.Content[0].Text, text)) {
		r.t.Fatalf("reply = %s, want id %d, isError %v, text %q", r.out.Bytes(), id, isErr, text)
	}
}

func (r *mcpRig) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

func (r *mcpRig) wantCalls(want ...string) {
	r.t.Helper()
	if got := r.calls(); !slices.Equal(got, want) {
		r.t.Fatalf("calls = %q, want %q", got, want)
	}
}

func TestMCPStopReachesARunningMove(t *testing.T) {
	r := newMCPRig(t, true)
	r.send(toolCall(1, "move", `{"distance_m":3}`))
	r.wait(r.moving)
	r.send(toolCall(2, "turn", `{"degrees":90}`), toolCall(3, "light", `{"setting":"dim"}`))
	time.Sleep(mcpBatchGap + 50*time.Millisecond)
	r.send(toolCall(4, "stop", `{}`), toolCall(5, "dock", `{}`))
	r.want(1, false, `"stopped_by":"cancelled"`)
	r.want(2, true, "cancelled by stop")
	r.want(3, false, "/v1/light")
	r.want(4, false, "/v1/stop")
	r.wait(r.moving)
	r.free <- struct{}{}
	r.want(5, false, "/v1/dock")
	calls := r.calls()
	if slices.Contains(calls, "/v1/turn") || slices.Index(calls, "/v1/stop") > slices.Index(calls, "/v1/move answered") ||
		slices.Index(calls, "/v1/dock") < slices.Index(calls, "/v1/stop answered") {
		t.Fatalf("calls = %q", calls)
	}
}

func TestMCPStopBeforeTheMovementBegins(t *testing.T) {
	// The app handled the stop first, so the move goes on: its request is closed.
	r := newMCPRig(t, false)
	r.send(toolCall(1, "move", `{"distance_m":3}`))
	r.wait(r.moving)
	time.Sleep(mcpBatchGap + 50*time.Millisecond)
	r.send(toolCall(2, "stop", `{}`))
	r.want(1, true, "context canceled")
	r.want(2, false, "/v1/stop")

	// A dock call is stopped again once it has been accepted.
	r = newMCPRig(t, false)
	r.send(toolCall(1, "dock", `{}`))
	r.wait(r.moving)
	time.Sleep(mcpBatchGap + 50*time.Millisecond)
	r.send(toolCall(2, "stop", `{}`))
	for i := 0; i < 500 && !slices.Contains(r.calls(), "/v1/stop answered"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	r.free <- struct{}{}
	r.want(1, false, "/v1/dock")
	r.want(2, false, "/v1/stop")
	r.wantCalls("/v1/dock", "/v1/stop", "/v1/stop answered", "/v1/dock answered", "/v1/stop", "/v1/stop answered")
}

func TestMCPBatchWithStopRunsInOrder(t *testing.T) {
	r := newMCPRig(t, true)
	r.send(toolCall(1, "move", `{"distance_m":1}`), toolCall(2, "turn", `{"degrees":90}`), toolCall(3, "stop", `{}`))
	r.wait(r.moving)
	time.Sleep(50 * time.Millisecond)
	r.wantCalls("/v1/move")
	r.free <- struct{}{}
	r.want(1, false, "/v1/move")
	r.want(2, false, "/v1/turn")
	r.want(3, false, "/v1/stop")
}

func TestMCPCancelledNotification(t *testing.T) {
	cancel := func(id int, reason string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d,"reason":%q}}`, id, reason)
	}
	r := newMCPRig(t, true)
	r.send(toolCall(1, "move", `{"distance_m":3}`), toolCall(2, "turn", `{"degrees":90}`), toolCall(3, "status", `{}`), toolCall(4, "stop", `{}`))
	r.wait(r.moving)
	r.send(cancel(1, "McpError: MCP error -32001: Request timed out"))
	r.send(cancel(2, "user"), cancel(3, "user"), cancel(4, "user"))
	time.Sleep(50 * time.Millisecond)
	r.wantCalls("/v1/move")
	r.send(cancel(1, "user interrupted"))
	r.want(1, true, "context canceled")
	r.want(2, true, "cancelled")
	r.want(3, false, "/v1/status")
	r.want(4, false, "/v1/stop")
}

func TestMCPReturnsWhenInterrupted(t *testing.T) {
	ended := func(r *mcpRig) {
		t.Helper()
		select {
		case err := <-r.done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("serveMCP still waits for input")
		}
	}
	r := newMCPRig(t, true)
	r.cancel()
	ended(r)

	r = newMCPRig(t, true)
	r.send(toolCall(1, "move", `{"distance_m":3}`), `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	r.wait(r.moving)
	time.Sleep(50 * time.Millisecond)
	r.cancel()
	r.want(1, true, "context canceled")
	r.want(2, false, "")
	ended(r)
}
