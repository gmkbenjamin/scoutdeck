package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/agent"
	"github.com/gmkbenjamin/scoutdeck/internal/control"
	"github.com/gmkbenjamin/scoutdeck/internal/motion"
)

// activity is what the robot is doing on its own right now: a bounded move or
// a patrol. The HUD and /v1/status show it; Stop cancels it.
type activity struct {
	mu     sync.Mutex
	kind   string // "", "move", "patrol"
	label  string
	mover  *motion.Mover
	route  string
	step   int
	steps  int
	cancel context.CancelCauseFunc
	done   chan struct{} // closed when the activity has ended
	web    bool          // started from a paired phone or browser
	steers int           // drive commands from there since it began
	halted bool          // stop was called
	start  time.Time
	last   *motion.Result
	lastAt time.Time
	missed float64 // metres not driven in a patrol's curves for an obstacle
}

// ActivityStatus is the activity section of /v1/status.
type ActivityStatus struct {
	Kind     string         `json:"kind,omitempty"`
	Label    string         `json:"label,omitempty"`
	Target   float64        `json:"target,omitempty"`
	Achieved float64        `json:"achieved,omitempty"`
	Unit     string         `json:"unit,omitempty"`
	Route    string         `json:"route,omitempty"`
	Step     int            `json:"step,omitempty"`
	Steps    int            `json:"steps,omitempty"`
	Seconds  float64        `json:"seconds,omitempty"`
	Last     *motion.Result `json:"last,omitempty"`
}

var errBusy = errors.New("the robot is already moving on its own; stop it first")

// takeover is the cancel cause when a person takes the controls from an activity.
type takeover string

func (t takeover) Error() string { return string(t) }

const (
	computerTakeover = takeover("manual controls have priority; release them first")
	webTakeover      = takeover("someone is driving from a phone or browser")
)

// cancelReason says why a cancelled activity ended: "manual" with the cause
// when a person took over, otherwise "cancelled" without an error.
func cancelReason(ctx context.Context) (string, error) {
	var t takeover
	if errors.As(context.Cause(ctx), &t) {
		return "manual", t
	}
	return "cancelled", nil
}

func (ac *activity) begin(kind, label string, cancel context.CancelCauseFunc) error {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.kind != "" {
		return errBusy
	}
	ac.kind, ac.label, ac.cancel, ac.start = kind, label, cancel, time.Now()
	ac.mover, ac.route, ac.step, ac.steps = nil, "", 0, 0
	ac.done, ac.web, ac.steers, ac.halted, ac.missed = make(chan struct{}), false, 0, false, 0
	return nil
}

func (ac *activity) end(r *motion.Result) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.cancel != nil {
		ac.cancel(nil)
	}
	if ac.done != nil {
		close(ac.done)
	}
	ac.kind, ac.label, ac.mover, ac.cancel, ac.done = "", "", nil, nil, nil
	ac.route, ac.step, ac.steps = "", 0, 0
	if r != nil {
		ac.last, ac.lastAt = r, time.Now()
	}
}

func (ac *activity) setMover(m *motion.Mover) {
	ac.mu.Lock()
	ac.mover = m
	ac.mu.Unlock()
}

// intent returns the motion a running goal stands for (its direction at its
// cruising speed, without ramping or heading corrections), for recording.
func (ac *activity) intent() (control.Motion, bool) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.mover == nil || ac.kind != "move" {
		return control.Motion{}, false
	}
	g := ac.mover.Goal
	v := math.Copysign(g.Speed, g.Target)
	switch g.Kind {
	case motion.Turn:
		return control.Motion{Z: v}, true
	case motion.Strafe:
		return control.Motion{X: -v}, true
	}
	return control.Motion{Y: v}, true
}

// stop cancels the current activity, if any.
func (ac *activity) stop() bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.cancel == nil {
		return false
	}
	ac.halted = true
	ac.cancel(nil)
	return true
}

// takeOver cancels the current activity, if any, because a person took the
// controls.
func (ac *activity) takeOver(cause error) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.cancel == nil {
		return false
	}
	ac.cancel(cause)
	return true
}

// webGrace protects an activity just started from a phone or browser from a
// joystick request that was still under way when it began. A request can also
// arrive later than that, but the page sends one at a time, so it comes alone:
// after the grace, the second command since the start takes over.
const webGrace = time.Second

// takeOverFromWeb is takeOver for someone driving from a phone or browser. It
// returns a channel that closes when the activity has ended, or nil if there
// was nothing to take over or a Stop is already ending it.
func (ac *activity) takeOverFromWeb() <-chan struct{} {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.steers++
	if ac.cancel == nil || ac.halted || ac.web && (ac.steers < 2 || time.Since(ac.start) < webGrace) {
		return nil
	}
	ac.cancel(webTakeover)
	return ac.done
}

// takeOver ends a running move or patrol because a person took the controls.
// Docking, including its approach, is cancelled only through stopAll.
func (a *application) takeOver(cause error) {
	a.humanAt.Store(time.Now().UnixNano())
	if !a.dockingActive() {
		a.act.takeOver(cause)
	}
}

// snapshot reports the activity; pose is the tracker's Travel pose, against
// which movers measure.
func (ac *activity) snapshot(pose motion.Pose) ActivityStatus {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	st := ActivityStatus{Kind: ac.kind, Label: ac.label, Route: ac.route, Step: ac.step, Steps: ac.steps}
	if ac.kind != "" {
		st.Seconds = time.Since(ac.start).Seconds()
	}
	if ac.mover != nil {
		st.Target, st.Achieved = ac.mover.Goal.Target, ac.mover.Progress(pose)
		st.Unit = "m"
		if ac.mover.Goal.Kind == motion.Turn {
			st.Target, st.Achieved, st.Unit = st.Target*180/math.Pi, st.Achieved*180/math.Pi, "deg"
		}
	}
	if ac.last != nil && time.Since(ac.lastAt) < 8*time.Second {
		st.Last = ac.last
	}
	return st
}

// driveTick leases one control tick for an autonomous command. It fails if
// someone takes the manual controls or docking starts.
func (a *application) driveTick(m control.Motion) error {
	if !a.ready.Load() {
		return fmt.Errorf("robot not connected")
	}
	d := a.dockManager()
	if d == nil {
		return fmt.Errorf("robot not connected")
	}
	return d.WhileIdle(func() error { return a.control.Drive(m, 300*time.Millisecond, time.Now()) })
}

func (a *application) driveApproachTick(m control.Motion) error {
	if !a.ready.Load() {
		return fmt.Errorf("robot not connected")
	}
	d := a.dockManager()
	if d == nil {
		return fmt.Errorf("robot not connected")
	}
	return d.WhileApproaching(func() error { return a.control.Drive(m, 300*time.Millisecond, time.Now()) })
}

// webDrive accepts a drive command from a paired phone or browser. A person
// is driving there, so unlike an agent's command it ends a running move or
// patrol.
func (a *application) webDrive(m control.Motion, ttl time.Duration) error {
	d := a.dockManager()
	if d == nil {
		return fmt.Errorf("robot not connected")
	}
	lease := func() error {
		return d.WhileIdle(func() error { return a.control.Drive(m, ttl, time.Now()) })
	}
	before := a.humanAt.Load()
	if err := lease(); err != nil || m == (control.Motion{}) {
		return err
	}
	at := time.Now().UnixNano()
	if !a.humanAt.CompareAndSwap(before, at) {
		return nil // Stop or newer input came meanwhile and wins
	}
	done := a.act.takeOverFromWeb()
	if done == nil {
		return nil
	}
	// The ending goal drops the lease, so take it again afterwards. The wait
	// must stay outside WhileIdle: the goal's own tick needs the same lock.
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	if a.humanAt.Load() != at {
		return nil // Stop or newer input came during the wait and wins
	}
	return lease()
}

// focusPause reports whether a command was refused only because the window
// lost focus. That revokes held controls for one frame; a move, patrol or
// docking that is already running goes on with the next tick.
func (a *application) focusPause(err error) bool {
	var manual control.ManualError
	at := a.focusLostAt.Load()
	return at != 0 && errors.As(err, &manual) && time.Since(time.Unix(0, at)) < control.ManualTimeout+control.Interval
}

// checkAutonomy is control.CheckAutonomy without the one-frame stop of a
// window that lost focus.
func (a *application) checkAutonomy(now time.Time) error {
	if err := a.control.CheckAutonomy(now); err != nil && !a.focusPause(err) {
		return err
	}
	return nil
}

func (a *application) driveStopReason(now time.Time) string {
	if a.control.CheckAutonomy(now) != nil {
		return "manual"
	}
	if a.dockingActive() {
		return "docking"
	}
	return "error"
}

// endLease stops autonomous motion without latching a manual stop.
func (a *application) endLease() {
	_ = a.control.Drive(control.Motion{}, control.Interval, time.Now())
}

// runGoal performs one bounded closed-loop move. It returns when the goal is
// reached or abandoned; the context cancels it.
func (a *application) runGoal(ctx context.Context, g motion.Goal) motion.Result {
	return a.runGoalWith(ctx, g, a.driveTick, false)
}

func (a *application) runGoalForApproach(ctx context.Context, g motion.Goal) motion.Result {
	return a.runGoalWith(ctx, g, a.driveApproachTick, true)
}

func (a *application) runGoalWith(ctx context.Context, g motion.Goal, drive func(control.Motion) error, approach bool) motion.Result {
	m := motion.NewMover(g, a.sensors.tracker.Travel(), time.Now())
	a.act.setMover(m)
	defer a.endLease()
	t := time.NewTicker(control.Interval)
	defer t.Stop()
	for {
		now := time.Now()
		cmd, done := m.Step(a.sensors.tracker.Travel(), a.sensors.rangeReading(), now)
		if done {
			return m.Result()
		}
		if ctx.Err() != nil {
			return m.Stop(cancelReason(ctx))
		}
		if err := drive(cmd); err != nil && !a.focusPause(err) {
			if reason, cause := cancelReason(ctx); cause != nil {
				return m.Stop(reason, cause)
			}
			reason := a.driveStopReason(now)
			if approach && reason == "docking" {
				reason = "cancelled"
			}
			return m.Stop(reason, err)
		}
		select {
		case <-ctx.Done():
			reason, cause := cancelReason(ctx)
			if cause == nil {
				// Drop the lease issued just before a Stop. After a takeover
				// endLease does that: Stop would also halt the keys or stick
				// the person is driving with until they are released.
				a.control.Stop()
			}
			return m.Stop(reason, cause)
		case <-t.C:
		}
	}
}

// Move runs a single goal as an activity (API, voice, MCP).
func (a *application) Move(parent context.Context, g motion.Goal) (motion.Result, error) {
	if err := g.Validate(); err != nil {
		return motion.Result{}, err
	}
	a.opMu.Lock()
	if !a.ready.Load() {
		a.opMu.Unlock()
		return motion.Result{}, fmt.Errorf("robot not connected")
	}
	if err := a.control.CheckAutonomy(time.Now()); err != nil {
		a.opMu.Unlock()
		return motion.Result{}, err
	}
	if a.dockingActive() {
		a.opMu.Unlock()
		return motion.Result{}, fmt.Errorf("docking is in progress")
	}
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(a.connContext(), func() { cancel(nil) })
	label := describeGoal(g)
	if err := a.act.begin("move", label, cancel); err != nil {
		a.opMu.Unlock()
		stop()
		cancel(nil)
		return motion.Result{}, err
	}
	a.act.mu.Lock()
	a.act.web = agent.FromWebSession(parent)
	a.act.mu.Unlock()
	a.opWG.Add(1)
	a.opMu.Unlock()
	defer a.opWG.Done()
	defer stop()
	r := a.runGoal(ctx, g)
	a.act.end(&r)
	if r.StoppedBy == "obstacle" {
		a.notices.add(fmt.Sprintf("Stopped %.2f m short: obstacle ahead", math.Abs(g.Target-r.Achieved)), noticeBad)
	}
	return r, nil
}

func describeGoal(g motion.Goal) string {
	switch g.Kind {
	case motion.Turn:
		dir := "left"
		if g.Target < 0 {
			dir = "right"
		}
		return fmt.Sprintf("Turn %s %.0f°", dir, math.Abs(g.Target)*180/math.Pi)
	case motion.Strafe:
		dir := "left"
		if g.Target < 0 {
			dir = "right"
		}
		return fmt.Sprintf("Strafe %s %.2f m", dir, math.Abs(g.Target))
	default:
		dir := "Forward"
		if g.Target < 0 {
			dir = "Back"
		}
		return fmt.Sprintf("%s %.2f m", dir, math.Abs(g.Target))
	}
}

// ---------- Routes (patrols) ----------

type routeStore struct {
	mu        sync.Mutex
	routes    []motion.Route
	loaded    bool
	recording *motion.Recorder
	recName   string
	recAt     time.Time
	// recLastRun is when the route of that name had last run when the
	// recording started. A patrol refused because of the recording moves
	// LastRun on without having run.
	recLastRun time.Time
	unsaved    []unsavedRecording // oldest first
}

// unsavedRecording is a recording that could not be saved. After a failed
// write it is among the routes already, in place of replaced (nil: a new name).
type unsavedRecording struct {
	motion.Route
	replaced *motion.Route
}

func (u unsavedRecording) is(r motion.Route) bool {
	return u.Name == r.Name && u.Created.Equal(r.Created)
}

const maxRoutes = 50

func routesPath() (string, error) {
	dir, err := dataDir("")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "routes.json"), nil
}

func (rs *routeStore) load() {
	if rs.loaded {
		return
	}
	rs.loaded = true
	path, err := routesPath()
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var list []motion.Route
	if err := json.Unmarshal(data, &list); err != nil {
		log.Printf("ignoring saved routes: %v", err)
		return
	}
	for _, r := range list {
		if motion.ValidName(r.Name) == nil && len(r.Steps) > 0 && len(r.Steps) <= motion.MaxRouteSteps {
			rs.routes = append(rs.routes, r)
		}
	}
}

// save writes the routes. Unsaved recordings among them are safe then.
func (rs *routeStore) save() error {
	path, err := routesPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rs.routes, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	for _, r := range rs.routes {
		rs.dropUnsaved(r)
	}
	return nil
}

func (rs *routeStore) index(name string) int {
	return slices.IndexFunc(rs.routes, func(r motion.Route) bool { return r.Name == name })
}

// dropUnsaved forgets the unsaved copy of a recording.
func (rs *routeStore) dropUnsaved(r motion.Route) {
	rs.unsaved = slices.DeleteFunc(rs.unsaved, func(u unsavedRecording) bool { return u.is(r) })
}

// List returns the saved routes sorted by name.
func (rs *routeStore) List() []motion.Route {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.load()
	out := append([]motion.Route{}, rs.routes...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (rs *routeStore) Get(name string) (motion.Route, bool) {
	for _, r := range rs.List() {
		if r.Name == name {
			return r, true
		}
	}
	return motion.Route{}, false
}

func (rs *routeStore) put(r motion.Route) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.load()
	return rs.putLocked(r)
}

func (rs *routeStore) putLocked(r motion.Route) error {
	if i := rs.index(r.Name); i >= 0 {
		rs.routes[i] = r
		return rs.save()
	}
	if len(rs.routes) >= maxRoutes {
		return fmt.Errorf("at most %d routes; delete one first", maxRoutes)
	}
	rs.routes = append(rs.routes, r)
	return rs.save()
}

// putRecorded stores a finished recording, or keeps it as unsaved if that
// fails. A route it replaces passes on its schedule.
func (rs *routeStore) putRecorded(r motion.Route, lastRun time.Time) (motion.Route, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.load()
	older := func() int {
		return slices.IndexFunc(rs.unsaved, func(u unsavedRecording) bool { return u.Name == r.Name })
	}
	u := unsavedRecording{}
	if j := rs.index(r.Name); j >= 0 {
		cur := rs.routes[j]
		r.EveryMinutes, r.DockAfter, r.LastRun = cur.EveryMinutes, cur.DockAfter, lastRun
		u.replaced = &cur
		if i := older(); i >= 0 && rs.unsaved[i].is(cur) {
			u.replaced = rs.unsaved[i].replaced // cur was not saved either
		}
	}
	u.Route = r
	err := rs.putLocked(r)
	i := older() // only now: saving drops entries
	switch {
	case err == nil && i >= 0:
		rs.unsaved = slices.Delete(rs.unsaved, i, i+1) // an older recording of the same route
	case err != nil && i >= 0:
		rs.unsaved[i] = u
	case err != nil:
		rs.unsaved = append(rs.unsaved, u)
	}
	return r, err
}

// finishUnsaved saves the oldest unsaved recording, or drops it and brings
// back the route it replaced, with the schedule as it is now.
func (rs *routeStore) finishUnsaved(discard bool) (motion.Route, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.unsaved) == 0 {
		return motion.Route{}, fmt.Errorf("not recording a route")
	}
	u := rs.unsaved[0]
	r := u.Route
	if discard {
		rs.unsaved = slices.Delete(rs.unsaved, 0, 1)
		if i := rs.index(r.Name); i >= 0 && u.is(rs.routes[i]) { // after a failed write
			if u.replaced == nil {
				rs.routes = slices.Delete(rs.routes, i, i+1)
			} else {
				cur, old := rs.routes[i], *u.replaced
				old.EveryMinutes, old.DockAfter, old.LastRun = cur.EveryMinutes, cur.DockAfter, cur.LastRun
				rs.routes[i] = old
			}
		}
		return motion.Route{}, nil
	}
	rs.load()
	if i := rs.index(r.Name); i >= 0 { // after a failed write
		cur := rs.routes[i]
		r.EveryMinutes, r.DockAfter, r.LastRun = cur.EveryMinutes, cur.DockAfter, cur.LastRun
	}
	return r, rs.putLocked(r)
}

// unsavedRoute returns the name of the oldest unsaved recording, if any.
func (rs *routeStore) unsavedRoute() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.unsaved) == 0 {
		return ""
	}
	return rs.unsaved[0].Name
}

// fullNote warns that a new route cannot be saved before another is deleted.
func (rs *routeStore) fullNote(name string) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.load()
	if len(rs.routes) < maxRoutes || rs.index(name) >= 0 {
		return ""
	}
	return fmt.Sprintf("%d routes are saved, the most there can be: delete one before you save %s", len(rs.routes), name)
}

// Delete removes a route.
func (rs *routeStore) Delete(name string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.load()
	i := rs.index(name)
	if i < 0 {
		return fmt.Errorf("no route named %q", name)
	}
	rs.dropUnsaved(rs.routes[i])
	rs.routes = append(rs.routes[:i], rs.routes[i+1:]...)
	return rs.save()
}

// Update changes a route's schedule and dock-after setting.
func (rs *routeStore) Update(name string, every int, dockAfter bool) (motion.Route, error) {
	if every < 0 || every > 24*60 || every > 0 && every < 10 {
		return motion.Route{}, fmt.Errorf("schedule must be 0 (off) or 10..1440 minutes")
	}
	r, ok := rs.Get(name)
	if !ok {
		return r, fmt.Errorf("no route named %q", name)
	}
	r.EveryMinutes, r.DockAfter = every, dockAfter
	return r, rs.put(r)
}

// StartRecording begins recording a route from the user's driving.
func (a *application) StartRecording(name string) error {
	if err := motion.ValidName(name); err != nil {
		return err
	}
	rs := &a.routes
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.recording != nil {
		return fmt.Errorf("already recording route %q", rs.recName)
	}
	rs.load()
	rs.recLastRun = time.Time{}
	if i := rs.index(name); i >= 0 {
		rs.recLastRun = rs.routes[i].LastRun
	}
	rs.recording, rs.recName, rs.recAt = &motion.Recorder{}, name, time.Now()
	return nil
}

// recordingRoute reports the route being recorded and its step count.
func (rs *routeStore) recordingRoute() (string, int, time.Duration) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.recording == nil {
		return "", 0, 0
	}
	return rs.recName, rs.recording.Steps(), time.Since(rs.recAt)
}

// sample feeds a command into a route being recorded: m as it was meant and
// as it was sent to the robot.
func (rs *routeStore) sample(m, sent control.Motion, p motion.Pose, now time.Time) {
	rs.mu.Lock()
	if rs.recording != nil {
		rs.recording.SampleSent(m, sent, p, now)
	}
	rs.mu.Unlock()
}

// FinishRecording saves (or with discard, drops) the route being recorded.
// While none is, it does the same for a recording that could not be saved.
func (a *application) FinishRecording(discard bool) (motion.Route, error) {
	rs := &a.routes
	rs.mu.Lock()
	rec, name, lastRun := rs.recording, rs.recName, rs.recLastRun
	rs.recording = nil
	rs.mu.Unlock()
	if rec == nil {
		return rs.finishUnsaved(discard)
	}
	if discard {
		return motion.Route{}, nil
	}
	r, err := rec.Finish(name, a.sensors.tracker.Travel(), time.Now())
	if err != nil {
		return r, err
	}
	return rs.putRecorded(r, lastRun)
}

// Patrol replays a saved route, then docks if the route asks for it.
func (a *application) Patrol(parent context.Context, name string) error {
	r, ok := a.routes.Get(name)
	if !ok {
		return fmt.Errorf("no route named %q", name)
	}
	a.opMu.Lock()
	if !a.ready.Load() {
		a.opMu.Unlock()
		return fmt.Errorf("robot not connected")
	}
	if err := a.control.CheckAutonomy(time.Now()); err != nil {
		a.opMu.Unlock()
		return err
	}
	if a.dockingActive() {
		a.opMu.Unlock()
		return fmt.Errorf("docking is in progress")
	}
	if n, _, _ := a.routes.recordingRoute(); n != "" {
		a.opMu.Unlock()
		return fmt.Errorf("finish recording route %q first", n)
	}
	ctx, cancel := context.WithCancelCause(a.connContext())
	if err := a.act.begin("patrol", "Patrol: "+r.Name, cancel); err != nil {
		a.opMu.Unlock()
		cancel(nil)
		return err
	}
	a.act.mu.Lock()
	a.act.route, a.act.steps = r.Name, len(r.Steps)
	a.act.web = agent.FromWebSession(parent)
	a.act.mu.Unlock()
	a.opWG.Add(1)
	a.opMu.Unlock()
	r.LastRun = time.Now()
	_ = a.routes.put(r)
	a.logEvent("patrol", "Patrol started: "+r.Name, false)
	go func() {
		defer a.opWG.Done()
		res := a.runRoute(ctx, r)
		// A Stop that lands just as the route ends must not be followed by docking.
		stopped, ended := ctx.Err() != nil, time.Now()
		a.act.mu.Lock()
		missed := a.act.missed
		a.act.mu.Unlock()
		a.act.end(&res)
		noteMissed := func() {
			if missed > 0.10 {
				log.Printf("patrol %s: %.2f m not driven in curves because of an obstacle", r.Name, missed)
				a.notices.add(fmt.Sprintf("Patrol %s: something was in the way in a curve, the rest of the route may be off by about %.1f m", r.Name, missed), noticeInfo)
			}
		}
		mayDock := func() bool {
			return r.DockAfter && a.dockManager() != nil && !stopped && !time.Unix(0, a.humanAt.Load()).After(ended)
		}
		if res.Completed {
			a.logEvent("patrol", "Patrol finished: "+r.Name, true)
			a.notices.add("Patrol finished: "+r.Name, noticeGood)
			noteMissed()
			if mayDock() {
				if _, err := a.startDock(a.connContext(), 300*time.Second); err != nil {
					a.notices.add("Could not dock after the patrol: "+err.Error(), noticeBad)
				}
			}
			return
		}
		msg := fmt.Sprintf("Patrol %s stopped (%s) at step %d of %d", r.Name, res.StoppedBy, int(res.Achieved)+1, len(r.Steps))
		a.logEvent("patrol", msg, true)
		a.notices.add(msg, noticeBad)
		noteMissed()
		// Blocked or stuck: go home rather than wait off the charger. A person
		// who stopped or took over the patrol keeps the robot where it is.
		switch res.StoppedBy {
		case "obstacle", "stalled", "timeout":
			if mayDock() {
				if _, err := a.startDock(a.connContext(), 300*time.Second); err != nil {
					a.notices.add("Could not dock after the patrol: "+err.Error(), noticeBad)
				}
			}
		}
	}()
	return nil
}

func (a *application) runRoute(ctx context.Context, r motion.Route) motion.Result {
	total := motion.Result{Kind: "patrol", Target: float64(len(r.Steps))}
	started := time.Now()
	var curve curveBlock
	for i, s := range r.Steps {
		a.act.mu.Lock()
		a.act.step = i + 1
		a.act.mu.Unlock()
		// The first movement of a session makes the odometry valid.
		goal, m, secs := s.Plan(a.sensors.tracker.OdometryValid())
		if goal != nil {
			curve = curveBlock{}
			res := a.runGoal(ctx, *goal)
			a.act.setMover(nil)
			if res.StoppedBy == "obstacle" {
				// Someone may be passing: wait, then finish the step once.
				timer := time.NewTimer(3 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					reason, cause := cancelReason(ctx)
					total.StoppedBy = reason
					if cause != nil {
						total.Error = cause.Error()
					}
					total.Achieved, total.Seconds = float64(i), time.Since(started).Seconds()
					return total
				case <-timer.C:
					rem := goal.Target - res.Achieved
					minRem := 0.03
					if goal.Kind == motion.Turn {
						minRem = 0.05
					}
					if rem*goal.Target > 0 && math.Abs(rem) > minRem {
						rest := *goal
						rest.Target = math.Copysign(math.Min(math.Abs(rem), math.Abs(goal.Target)), goal.Target)
						res = a.runGoal(ctx, rest)
						a.act.setMover(nil)
					} else {
						res.StoppedBy, res.Completed = "", true
					}
				}
			}
			if !res.Completed {
				total.StoppedBy, total.Error = res.StoppedBy, res.Error
				total.Achieved, total.Seconds = float64(i), time.Since(started).Seconds()
				return total
			}
			continue
		}
		if reason, err := a.runTimed(ctx, newTimedRun(s, m, secs, &curve)); reason != "" {
			total.StoppedBy, total.Achieved = reason, float64(i)
			if err != nil {
				total.Error = err.Error()
			}
			total.Seconds = time.Since(started).Seconds()
			return total
		}
	}
	total.Completed, total.Achieved, total.Seconds = true, float64(len(r.Steps)), time.Since(started).Seconds()
	return total
}

// obstacleWait is how long a timed straight step waits for the way to clear,
// and how long a curve may be blocked before the patrol can end there.
const obstacleWait = 3 * time.Second

// curveLoss is the forward travel, in metres, that also has to be lost to the
// obstacle before a blocked curve ends the patrol.
const curveLoss = 0.25

// curveBlock is an obstacle that has been in the way of a patrol's curves
// without a break: for how long, and the metres not driven because of it. It
// carries over to the next step, because a recording often holds one curve as
// many very short ones.
type curveBlock struct {
	held time.Duration
	lost float64
}

// timedRun decides when a step that is replayed by time has ended. Arcs,
// pauses and tiny steps simply last as long as they were recorded, but an arc
// that an obstacle has blocked for obstacleWait and cost curveLoss ends the
// patrol. A straight step also ends once it has covered its distance, and one
// that goes forward waits while something is in the way.
type timedRun struct {
	m        control.Motion
	limit    time.Duration // the recorded time
	quota    time.Duration // enough at full speed to cover what was commanded
	straight bool
	speed    float64
	goal     motion.Goal // the measured distance of a straight step

	at           time.Time
	used, full   time.Duration // time counted so far; full: at full speed
	sent         float64       // metres commanded, after the obstacle guard
	measured     float64       // metres reported by the odometry
	origin       *motion.Mover // where the current run of odometry began
	base         float64       // measured before that
	scale        float64       // share of the speed the guard leaves
	holding      bool
	blocked      bool
	blockedSince time.Time
	missed       float64 // metres lost to an obstacle in a curve
	curve        *curveBlock
}

func newTimedRun(s motion.Step, m control.Motion, secs float64, curve *curveBlock) *timedRun {
	r := &timedRun{m: m, curve: curve, limit: time.Duration(secs * float64(time.Second)), straight: s.Straight(), speed: math.Abs(m.X + m.Y), scale: 1}
	if r.straight {
		r.quota, r.limit = r.limit, time.Duration(s.Seconds*float64(time.Second))
		r.goal = motion.Goal{Kind: motion.Drive, Target: s.Distance}
		if m.Y == 0 {
			r.goal.Kind = motion.Strafe
		}
	}
	return r
}

// next is called on every tick. It reports whether the step has ended and,
// if an obstacle ended it, the reason.
func (r *timedRun) next(p motion.Pose, odometry bool, rng motion.Range, now time.Time) (done bool, reason string) {
	if !r.at.IsZero() {
		dt := now.Sub(r.at)
		if !r.holding {
			r.used += dt
			r.full += time.Duration(float64(dt) * r.scale)
			r.sent += r.speed * r.scale * dt.Seconds()
		}
		if r.blocked && !r.straight && r.m.Y > 0 && (r.m.X != 0 || r.m.Z != 0) {
			r.missed += r.m.Y * dt.Seconds()
			if r.m.Z != 0 {
				r.curve.held += dt
				r.curve.lost += r.m.Y * dt.Seconds()
			}
		}
	}
	r.at = now
	dist := math.Abs(r.goal.Target)
	if r.straight {
		// Only what the odometry measured counts, never the commanded velocity
		// the tracker uses without it.
		if !odometry || p.Source != "odometry" {
			r.origin, r.base = nil, r.measured
		} else {
			if r.origin == nil {
				r.origin = motion.NewMover(r.goal, p, now)
			}
			r.measured = r.base + r.origin.Progress(p)*math.Copysign(1, r.goal.Target)
		}
	}
	if r.used >= r.limit || r.straight && (r.full >= r.quota || r.measured >= dist) {
		return true, ""
	}
	r.blocked, r.holding = motion.Blocked(rng, now), false
	if !r.blocked || r.m.Y <= 0 {
		*r.curve = curveBlock{}
	}
	if !r.straight {
		if r.m.Z != 0 && r.curve.held >= obstacleWait && r.curve.lost >= curveLoss {
			// Why the patrol ends here, not a shift of what it drove before.
			r.missed -= r.curve.lost
			return true, "obstacle"
		}
		return false, ""
	}
	if out, limited := motion.Limit(r.m, rng, now); limited {
		r.scale = out.Y / r.m.Y
	} else {
		r.scale = 1
	}
	left := min(min(r.limit-r.used, r.quota-r.full).Seconds()*r.speed, dist-r.sent, dist-r.measured)
	if r.m.Y > 0 && r.blocked && left > 0.03 {
		r.holding = true
		if r.blockedSince.IsZero() {
			r.blockedSince = now
		}
		if now.Sub(r.blockedSince) >= obstacleWait {
			return true, "obstacle"
		}
	} else {
		r.blockedSince = time.Time{}
	}
	return false, ""
}

// runTimed replays a step with its recorded command: arcs and pauses, and
// straight steps while no odometry has been seen yet.
func (a *application) runTimed(ctx context.Context, run *timedRun) (string, error) {
	defer a.endLease()
	defer func() {
		a.act.mu.Lock()
		a.act.missed += run.missed
		a.act.mu.Unlock()
	}()
	m := run.m
	t := time.NewTicker(control.Interval)
	defer t.Stop()
	for {
		done, reason := run.next(a.sensors.tracker.Travel(), a.sensors.tracker.OdometryValid(), a.sensors.rangeReading(), time.Now())
		if done {
			return reason, nil
		}
		if ctx.Err() != nil {
			return cancelReason(ctx)
		}
		if m != (control.Motion{}) {
			if err := a.driveTick(m); err != nil && !a.focusPause(err) {
				if reason, cause := cancelReason(ctx); cause != nil {
					return reason, cause
				}
				return a.driveStopReason(time.Now()), err
			}
		} else if err := a.checkAutonomy(time.Now()); err != nil {
			return "manual", err
		}
		select {
		case <-ctx.Done():
			return cancelReason(ctx)
		case <-t.C:
		}
	}
}

// watchPatrols runs scheduled patrols. A patrol starts only when the robot is
// on the charger with at least 50% battery, nobody has driven for two
// minutes, and nothing else is moving the robot.
func (a *application) watchPatrols(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	var lastManual time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if h := time.Unix(0, a.humanAt.Load()); h.After(lastManual) {
			lastManual = h
		}
		if o := a.control.Snapshot().Owner; o == "manual" || o == "manual-stop" || o == "agent" {
			lastManual = time.Now()
		}
		batteryMu.RLock()
		pct, charge, at := batteryPercent, batteryChargeState, batteryAt
		batteryMu.RUnlock()
		if time.Since(at) > batteryFreshFor || pct < 50 || (charge != 0 && charge != 2) || time.Since(lastManual) < 2*time.Minute {
			continue
		}
		if a.dockingActive() || a.act.snapshot(motion.Pose{}).Kind != "" {
			continue
		}
		for _, r := range a.routes.List() {
			if r.EveryMinutes == 0 || time.Since(r.LastRun) < time.Duration(r.EveryMinutes)*time.Minute {
				continue
			}
			log.Printf("scheduled patrol: %s", r.Name)
			if err := a.Patrol(ctx, r.Name); err != nil {
				log.Printf("scheduled patrol %s: %v", r.Name, err)
				r.LastRun = time.Now() // try again next interval, not every 20 s
				_ = a.routes.put(r)
			}
			break
		}
	}
}

// ---------- Assisted docking ----------

// The firmware finds the dock by its QR code, which it can miss when the
// robot is close, off to the side or facing away. When the dock's position is
// known (the app connected while charging, or after a verified docking),
// the app first drives to a point in front of the dock, facing it, then
// hands over to the firmware's search and reverse.

// setOriginAtDock records that the map origin is the dock, or that the dock's
// position is unknown.
func (a *application) setOriginAtDock(v bool) {
	a.sensors.mu.Lock()
	defer a.sensors.mu.Unlock()
	if !v {
		a.sensors.tracker.ForgetDock()
		return
	}
	a.sensors.tracker.DockAtOrigin()
	a.sensors.mapAtDock = true
}

func (a *application) originAtDock() bool { return a.sensors.tracker.OriginAtDock() }

// startMap begins a new map for a new robot connection.
func (a *application) startMap(now time.Time) {
	s := &a.sensors
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tracker.ForgetDock()
	s.tracker.Reset(now)
	s.mapAtDock, s.mapAssumedDock = false, now.Add(15*time.Second)
}

// startMapAtDock moves the map origin to where docking was just verified.
func (a *application) startMapAtDock(now time.Time) {
	s := &a.sensors
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tracker.ResetToDocked(now)
	s.mapAtDock = true
}

// onCharger reports whether a battery report shows that the robot is standing
// on the dock where it last stopped. The charge state lags the robot by up to
// 2 s, so an earlier report counts only if the robot was plugged in after it
// was last driven anywhere but back, which keeps it on the charger.
func (s *sensors) onCharger(charge int, at, plugged time.Time) bool {
	since, still := s.tracker.StillSince()
	return still && (charge == 0 || charge == 2) &&
		(since.IsZero() || at.Sub(since) >= 2*time.Second ||
			!plugged.IsZero() && !plugged.Before(s.tracker.AwayAt()))
}

// resetPose makes the current position the map origin at a client's request.
// It is safe at any time: moves, recordings and the dock's position are kept
// in a frame that it does not touch.
func (a *application) resetPose(now time.Time) {
	batteryMu.RLock()
	charge, at, plugged := batteryChargeState, batteryAt, batteryPluggedAt
	batteryMu.RUnlock()
	s := &a.sensors
	s.mu.Lock()
	defer s.mu.Unlock()
	moved := !s.tracker.Pose().AtOrigin()
	_, known := s.tracker.FromDock() // Reset forgets it after bad odometry
	s.tracker.Reset(now)
	// Driven back onto the charger by hand, the estimate has drifted: the
	// robot is standing on the dock, so take its position from there. Without
	// working SSH, reports are rare and the last one holds until the next. If
	// it is still to come, mapStartsAtDock does this when it arrives.
	fresh := a.audio == nil || a.batterySSHFails.Load() || now.Sub(at) < 15*time.Second
	on := fresh && s.onCharger(charge, at, plugged)
	if known && on {
		s.tracker.DockAtOrigin()
	}
	if on || s.tracker.OriginAtDock() {
		s.mapAtDock = true
	} else if moved {
		s.mapAtDock, s.mapAssumedDock = false, time.Time{}
	}
}

// mapStartsAtDock reports whether the map origin was taken on the dock, for
// the map's label. Unlike originAtDock it stays true when docking starts or
// fails: that loses the robot's position, not the place where the map began.
// A report that shows the robot charging at the origin also corrects a known
// dock position that has drifted.
func (a *application) mapStartsAtDock(now time.Time) bool {
	docking := a.dockingActive()
	batteryMu.RLock()
	charge, at, plugged := batteryChargeState, batteryAt, batteryPluggedAt
	batteryMu.RUnlock()
	s := &a.sensors
	s.mu.Lock()
	defer s.mu.Unlock()
	reported := at.After(s.tracker.OriginAt())
	if reported && (charge == 0 || charge == 2) && !docking && s.tracker.Pose().Odometer < 0.05 {
		s.mapAtDock = true
		if _, known := s.tracker.FromDock(); known && s.onCharger(charge, at, plugged) {
			s.tracker.DockAtOrigin()
		}
	}
	return s.mapAtDock || !reported && now.Before(s.mapAssumedDock)
}

// needsApproach reports whether assisted docking should drive first.
func (a *application) needsApproach() bool {
	p, known := a.sensors.tracker.FromDock()
	if !known || !a.sensors.tracker.OdometryValid() || a.audio == nil {
		return false // docking itself needs SSH; don't drive first and then fail
	}
	// Already on the dock: docking only has to confirm charging.
	batteryMu.RLock()
	charge, at := batteryChargeState, batteryAt
	batteryMu.RUnlock()
	if time.Since(at) < 15*time.Second && (charge == 0 || charge == 2) {
		return false
	}
	if math.Hypot(p.X, p.Y) < 0.1 {
		return false
	}
	far := math.Hypot(p.X-motion.DockApproach, p.Y)
	if far > 6 {
		return false // too much dead-reckoning drift to be useful
	}
	return far > 0.15 || math.Abs(math.Remainder(p.Yaw-math.Pi, 2*math.Pi)) > 20*math.Pi/180
}

// approachDock drives to the approach point, planning again from the
// measured pose after every turn or drive. It returns early (without an
// error) at an obstacle, after turning to face the dock, so the firmware can
// take over from there.
func (a *application) approachDock(parent context.Context) (err error) {
	log.Printf("assisted docking: approaching the dock first")
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(a.connContext(), func() { cancel(nil) })
	defer stop()
	if err := a.act.begin("move", "Approaching the dock", cancel); err != nil {
		cancel(nil)
		return err
	}
	var last motion.Result
	defer func() {
		if err == nil {
			last = motion.Result{Kind: "approach", Completed: true}
		} else {
			last.Kind = "approach"
		}
		a.act.end(&last)
	}()
	fromDock := func() motion.Pose {
		if p, ok := a.sensors.tracker.FromDock(); ok {
			return p
		}
		return a.sensors.tracker.Pose()
	}
	misses := 0
	for i := 0; i < 12; i++ {
		plan := motion.ApproachPlan(fromDock())
		if len(plan) == 0 {
			return nil
		}
		last = a.runGoalForApproach(ctx, plan[0])
		a.act.setMover(nil)
		switch last.StoppedBy {
		case "":
		case "timeout", "stalled":
			if misses++; misses >= 2 {
				return fmt.Errorf("approach to the dock %s twice", last.StoppedBy)
			}
		case "obstacle":
			p := fromDock()
			if t := math.Remainder(math.Pi-p.Yaw, 2*math.Pi); math.Abs(t) > 0.1 {
				last = a.runGoalForApproach(ctx, motion.Goal{Kind: motion.Turn, Target: t, Speed: 1})
				a.act.setMover(nil)
				if last.StoppedBy != "" && last.StoppedBy != "timeout" && last.StoppedBy != "stalled" {
					return fmt.Errorf("approach to the dock stopped: %s", last.StoppedBy)
				}
			}
			return nil
		default:
			return fmt.Errorf("approach to the dock stopped: %s", last.StoppedBy)
		}
	}
	return nil
}

// startDock begins docking, driving to the dock's approach point first when
// that helps. It returns immediately so API and UI callers are not blocked.
func (a *application) startDock(ctx context.Context, timeout time.Duration) (any, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	a.opMu.Lock()
	defer a.opMu.Unlock()
	d := a.dockManager()
	if !a.ready.Load() || d == nil {
		return nil, fmt.Errorf("robot not connected")
	}
	if err := a.checkAutonomy(time.Now()); err != nil {
		return nil, err
	}
	if a.act.snapshot(motion.Pose{}).Kind != "" {
		return nil, errBusy
	}
	return d.Start(timeout)
}
