package main

// `scoutdeckctl mcp` is a Model Context Protocol server on stdio, so assistants
// can drive, look, listen and speak through the same bounded
// agent API (speed limits, short leases, manual priority, obstacle guard).
// Register this stdio command with your MCP client:
//
//	/path/to/scoutdeckctl mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	call        func(ctx context.Context, c client, args map[string]any) ([]map[string]any, error)
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func num(desc string) map[string]any  { return map[string]any{"type": "number", "description": desc} }
func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func boolean(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }

func textContent(s string) []map[string]any {
	return []map[string]any{{"type": "text", "text": s}}
}

// jsonCall performs one API call and returns its JSON as text content.
func jsonCall(ctx context.Context, c client, method, path string, body any, timeout time.Duration) ([]map[string]any, error) {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, err := c.json(call, method, path, data)
	if err != nil {
		return nil, err
	}
	return textContent(strings.TrimSpace(string(b))), nil
}

func pick(args map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := args[k]; ok {
			out[k] = v
		}
	}
	return out
}

func mcpTools() []mcpTool {
	return []mcpTool{
		{Name: "scoutdeck_status", Description: "Robot status: connection, battery, what is controlling it, obstacle distance ahead, heading and position since the map origin (the dock when map_origin is \"dock\", otherwise where tracking started or was reset), docking, guard mode, recording.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "GET", "/v1/status", nil, 10*time.Second)
			}},
		{Name: "scoutdeck_look", Description: "Take a photo with the robot's forward camera and return it as an image.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				call, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				res, err := c.request(call, "GET", "/v1/screenshot.jpg", nil, "")
				if err != nil {
					return nil, err
				}
				defer res.Body.Close()
				img, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
				if err != nil {
					return nil, err
				}
				return []map[string]any{{"type": "image", "data": base64.StdEncoding.EncodeToString(img), "mimeType": "image/jpeg"}}, nil
			}},
		{Name: "scoutdeck_move", Description: "Drive a measured distance and stop (closed loop on wheel odometry). Give distance_m (forward positive, backward negative) or strafe_m (left positive). Forward moves stop early for obstacles. Max 3 m.",
			InputSchema: obj(map[string]any{"distance_m": num("metres forward, negative backward"), "strafe_m": num("metres sideways, positive left"), "speed": num("m/s, optional (default 0.15)")}),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "POST", "/v1/move", pick(a, "distance_m", "strafe_m", "speed"), 165*time.Second)
			}},
		{Name: "scoutdeck_turn", Description: "Turn in place by an angle using the gyro. Positive degrees turn left (counter-clockwise), negative right. Max 720.",
			InputSchema: obj(map[string]any{"degrees": num("degrees, positive left"), "rate": num("rad/s, optional (default 1.0)")}, "degrees"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "POST", "/v1/turn", pick(a, "degrees", "rate"), 165*time.Second)
			}},
		{Name: "scoutdeck_stop", Description: "Stop all movement, cancel any move, patrol or docking.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "POST", "/v1/stop", nil, 15*time.Second)
			}},
		{Name: "scoutdeck_dock", Description: "Return to the charging dock (the robot searches for the dock's QR code and reverses onto it). Returns immediately; poll scoutdeck_status for progress.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "POST", "/v1/dock", map[string]int{"timeout_seconds": 300}, 15*time.Second)
			}},
		{Name: "scoutdeck_say", Description: "Speak text out loud through the robot's speaker.",
			InputSchema: obj(map[string]any{"text": str("what to say, up to 500 characters")}, "text"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "POST", "/v1/say", pick(a, "text"), 60*time.Second)
			}},
		{Name: "scoutdeck_listen", Description: "Record the robot's microphone for 1-10 seconds and return the audio (WAV).",
			InputSchema: obj(map[string]any{"seconds": num("1..10, default 3")}),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				secs := 3
				if v, ok := a["seconds"].(float64); ok {
					secs = int(v)
				}
				call, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				res, err := c.request(call, "GET", fmt.Sprintf("/v1/microphone.wav?seconds=%d", secs), nil, "")
				if err != nil {
					return nil, err
				}
				defer res.Body.Close()
				wav, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
				if err != nil {
					return nil, err
				}
				return []map[string]any{{"type": "audio", "data": base64.StdEncoding.EncodeToString(wav), "mimeType": "audio/wav"}}, nil
			}},
		{Name: "scoutdeck_light", Description: "Set the robot's light: dim, bright, max or auto.",
			InputSchema: obj(map[string]any{"setting": map[string]any{"type": "string", "enum": []string{"dim", "bright", "max", "auto"}}}, "setting"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				setting, _ := a["setting"].(string)
				cmd, ok := map[string]int{"dim": 0, "bright": 1, "max": 3, "auto": 4}[setting]
				if !ok {
					return nil, fmt.Errorf("setting must be dim, bright, max or auto")
				}
				return jsonCall(ctx, c, "POST", "/v1/light", map[string]int{"command": cmd}, 10*time.Second)
			}},
		{Name: "scoutdeck_events", Description: "Recent events: motion, people and pets seen while guard mode was armed, patrols and docking.",
			InputSchema: obj(map[string]any{"limit": num("1..300, default 20")}),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				limit := 20
				if v, ok := a["limit"].(float64); ok {
					limit = int(v)
				}
				return jsonCall(ctx, c, "GET", fmt.Sprintf("/v1/events?limit=%d", limit), nil, 10*time.Second)
			}},
		{Name: "scoutdeck_guard", Description: "Arm or disarm guard mode (alerts for motion, and people and pets if objects is true).",
			InputSchema: obj(map[string]any{"armed": boolean("arm (true) or disarm (false)"), "objects": boolean("also detect people and pets with the robot's model"), "notify": boolean("desktop notifications (macOS only)")}, "armed"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				if _, ok := a["armed"].(bool); !ok {
					return nil, fmt.Errorf("armed must be a boolean")
				}
				return jsonCall(ctx, c, "POST", "/v1/guard", pick(a, "armed", "objects", "notify"), 10*time.Second)
			}},
		{Name: "scoutdeck_routes", Description: "List saved patrol routes.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "GET", "/v1/routes", nil, 10*time.Second)
			}},
		{Name: "scoutdeck_patrol", Description: "Start a saved patrol route (it runs in the background, then docks if the route says so).",
			InputSchema: obj(map[string]any{"route": str("route name from scoutdeck_routes")}, "route"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				route, _ := a["route"].(string)
				if route == "" {
					return nil, fmt.Errorf("route must be a non-empty string")
				}
				return jsonCall(ctx, c, "POST", "/v1/routes/"+url.PathEscape(route)+"/run", nil, 15*time.Second)
			}},
		{Name: "scoutdeck_record", Description: "Start or stop recording video and sound on the computer running ScoutDeck.",
			InputSchema: obj(map[string]any{"action": map[string]any{"type": "string", "enum": []string{"start", "stop"}}}, "action"),
			call: func(ctx context.Context, c client, a map[string]any) ([]map[string]any, error) {
				action := fmt.Sprint(a["action"])
				if action != "start" && action != "stop" {
					return nil, fmt.Errorf("action must be start or stop")
				}
				timeout := 20 * time.Second
				if action == "stop" {
					timeout = recordStopTimeout
				}
				return jsonCall(ctx, c, "POST", "/v1/record/"+action, nil, timeout)
			}},
		{Name: "scoutdeck_health", Description: "Robot vital signs: temperature, Wi-Fi signal, battery voltage and 24-hour history, storage, memory, firmware.",
			InputSchema: obj(map[string]any{}),
			call: func(ctx context.Context, c client, _ map[string]any) ([]map[string]any, error) {
				return jsonCall(ctx, c, "GET", "/v1/health", nil, 20*time.Second)
			}},
	}
}

var mcpVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// Timing of a stop that arrives while an earlier call is still running.
const (
	// Messages read closer together than this count as one batch, which runs in order.
	mcpBatchGap = 250 * time.Millisecond
	// How long a stopped move or turn gets to return its own result.
	mcpStopGrace = time.Second
)

// timedReader notes when input last arrived, so messages sent together can be
// told from ones sent later. Only the reading goroutine uses it.
type timedReader struct {
	r    io.Reader
	last time.Time
}

func (t *timedReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.last = time.Now()
	}
	return n, err
}

// mcpEntry is one message that gets a reply. Without a tool, result or rerr
// already holds the answer.
type mcpEntry struct {
	id     json.RawMessage
	result any
	rerr   *rpcError

	tool     *mcpTool
	args     map[string]any
	read     time.Time
	ctx      context.Context
	cancel   context.CancelFunc
	skip     string        // set while queued: answer with this error, call nothing
	finished chan struct{} // closed when the call has returned

	early     chan struct{} // set for a stop sent ahead of its turn, closed when it is answered
	earlyText []map[string]any
	earlyErr  error
}

func (e *mcpEntry) measured() bool {
	return e.tool != nil && (e.tool.Name == "scoutdeck_move" || e.tool.Name == "scoutdeck_turn")
}

func (e *mcpEntry) moves() bool {
	return e.measured() || e.tool != nil && (e.tool.Name == "scoutdeck_patrol" || e.tool.Name == "scoutdeck_dock")
}

func (e *mcpEntry) call(c client) ([]map[string]any, error) {
	return e.tool.call(e.ctx, c, e.args)
}

// mcpQueue holds the messages read but not yet answered. One worker takes them
// in order, so calls never overlap and replies keep the order of the requests.
// A stop and a cancellation can act on earlier calls from the reading side.
type mcpQueue struct {
	c    client
	ctx  context.Context
	wake chan struct{}

	mu        sync.Mutex
	waiting   []*mcpEntry
	running   *mcpEntry
	lastMoved time.Time // when the last movement call was read
	ended     bool
	endErr    error
}

func (q *mcpQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// add queues e and reports whether more input is wanted.
func (q *mcpQueue) add(e *mcpEntry) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return false
	}
	if e.tool != nil {
		e.ctx, e.cancel = context.WithCancel(q.ctx)
		e.finished = make(chan struct{})
		if e.tool.Name == "scoutdeck_stop" && q.stopsEarly(e) {
			for _, w := range q.waiting {
				if w.moves() && w.skip == "" {
					w.skip = "cancelled by stop"
				}
			}
			e.early = make(chan struct{})
			go q.stopNow(e, q.running)
		}
		if e.moves() {
			q.lastMoved = e.read
		}
	}
	q.waiting = append(q.waiting, e)
	q.signal()
	return true
}

// stopsEarly reports whether stop was sent while an earlier call was still
// running, and not in one batch with a movement. The caller holds q.mu.
func (q *mcpQueue) stopsEarly(stop *mcpEntry) bool {
	if !q.lastMoved.IsZero() && stop.read.Sub(q.lastMoved) < mcpBatchGap {
		return false
	}
	before := func(e *mcpEntry) bool {
		return e != nil && e.tool != nil && stop.read.Sub(e.read) >= mcpBatchGap
	}
	return before(q.running) || slices.ContainsFunc(q.waiting, before)
}

// stopNow sends a stop while running is still being handled. The app ends a
// running move or turn itself, and its call then returns its normal result.
func (q *mcpQueue) stopNow(stop, running *mcpEntry) {
	stop.earlyText, stop.earlyErr = stop.call(q.c)
	if running != nil && running.moves() && !running.measured() {
		// The stop may have reached the app before the dock or patrol began.
		<-running.finished
		stop.earlyText, stop.earlyErr = stop.call(q.c)
	}
	close(stop.early)
	if running != nil && running.measured() {
		// The same for a move or turn: closing its request ends it.
		select {
		case <-running.finished:
		case <-time.After(mcpStopGrace):
			running.cancel()
		}
	}
}

// cancelled handles notifications/cancelled. It ends movement only; every
// other call finishes. A client's own request timeout sends the same message,
// and a slow move must not end part way because of it.
func (q *mcpQueue) cancelled(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
		Reason    json.RawMessage `json:"reason"`
	}
	if json.Unmarshal(params, &p) != nil || len(p.RequestID) == 0 {
		return
	}
	reason := strings.ToLower(string(p.Reason))
	for _, s := range []string{"timed out", "timeout", "-32001"} {
		if strings.Contains(reason, s) {
			return
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if e := q.running; e != nil && e.measured() && bytes.Equal(e.id, p.RequestID) {
		e.cancel()
		return
	}
	for _, e := range q.waiting {
		if e.moves() && e.skip == "" && bytes.Equal(e.id, p.RequestID) {
			e.skip = "cancelled"
			return
		}
	}
}

// end marks the end of input.
func (q *mcpQueue) end(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended, q.endErr = true, err
	q.signal()
}

// next waits for the next message. It returns nil when all are answered and
// either the input has ended or ctx is cancelled.
func (q *mcpQueue) next() (*mcpEntry, error) {
	for {
		q.mu.Lock()
		if len(q.waiting) > 0 {
			e := q.waiting[0]
			q.waiting[0] = nil
			q.waiting = q.waiting[1:]
			q.running = e
			q.mu.Unlock()
			return e, nil
		}
		ended, err := q.ended, q.endErr
		q.mu.Unlock()
		if ended {
			return nil, err
		}
		if q.ctx.Err() != nil {
			return nil, nil
		}
		select {
		case <-q.wake:
		case <-q.ctx.Done():
		}
	}
}

// run performs the call of e, if it has one, and fills in its result.
func (q *mcpQueue) run(e *mcpEntry) {
	if e.tool == nil {
		return
	}
	var content []map[string]any
	var err error
	switch {
	case e.skip != "": // no longer changes once e is running
		err = errors.New(e.skip)
	case e.early != nil:
		<-e.early
		content, err = e.earlyText, e.earlyErr
	default:
		content, err = e.call(q.c)
	}
	q.mu.Lock()
	q.running = nil
	q.mu.Unlock()
	close(e.finished)
	e.cancel()
	if err != nil {
		e.result = map[string]any{"content": textContent(err.Error()), "isError": true}
	} else {
		e.result = map[string]any{"content": content}
	}
}

// serveMCP answers newline-delimited JSON-RPC 2.0 messages until stdin closes
// or ctx is cancelled.
func serveMCP(ctx context.Context, c client, in io.Reader, out io.Writer) error {
	q := &mcpQueue{c: c, ctx: ctx, wake: make(chan struct{}, 1)}
	// After a signal this goroutine may stay blocked on stdin; the process exit ends it.
	go q.readFrom(in)
	enc := json.NewEncoder(out)
	for {
		e, err := q.next()
		if e == nil {
			return err
		}
		q.run(e)
		msg := map[string]any{"jsonrpc": "2.0", "id": e.id}
		if e.rerr != nil {
			msg["error"] = e.rerr
		} else {
			msg["result"] = e.result
		}
		if err := enc.Encode(msg); err != nil {
			return err
		}
	}
}

// readFrom queues every message from in that gets a reply.
func (q *mcpQueue) readFrom(in io.Reader) {
	tools := mcpTools()
	byName := map[string]*mcpTool{}
	for i := range tools {
		byName[tools[i].Name] = &tools[i]
	}
	timed := &timedReader{r: in}
	sc := bufio.NewScanner(timed)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if !q.add(&mcpEntry{id: json.RawMessage("null"), rerr: &rpcError{-32700, "parse error"}}) {
				return
			}
			continue
		}
		if len(req.ID) == 0 { // notification
			if req.Method == "notifications/cancelled" {
				q.cancelled(req.Params)
			}
			continue
		}
		e := &mcpEntry{id: req.ID, read: timed.last}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			version := mcpVersions[0]
			for _, v := range mcpVersions {
				if v == p.ProtocolVersion {
					version = v
				}
			}
			e.result = map[string]any{
				"protocolVersion": version,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "scoutdeck", "version": "1.0"},
				"instructions": "Tools for a Moorebot Scout robot through the ScoutDeck desktop app. Use scoutdeck_look to see, scoutdeck_move and scoutdeck_turn " +
					"for measured movement, scoutdeck_stop to stop. A person at the computer or phone always has priority over your commands.",
			}
		case "ping":
			e.result = map[string]any{}
		case "tools/list":
			e.result = map[string]any{"tools": tools}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if json.Unmarshal(req.Params, &p) != nil {
				e.rerr = &rpcError{-32602, "invalid params"}
				break
			}
			t, ok := byName[p.Name]
			if !ok {
				e.rerr = &rpcError{-32602, "unknown tool " + p.Name}
				break
			}
			if p.Arguments == nil {
				p.Arguments = map[string]any{}
			}
			e.tool, e.args = t, p.Arguments
		default:
			e.rerr = &rpcError{-32601, "method not found: " + req.Method}
		}
		if !q.add(e) {
			return
		}
	}
	q.end(sc.Err())
}
