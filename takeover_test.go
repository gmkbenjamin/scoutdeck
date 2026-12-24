package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/agent"
	"github.com/gmkbenjamin/scoutdeck/internal/control"
	"github.com/gmkbenjamin/scoutdeck/internal/docking"
	"github.com/gmkbenjamin/scoutdeck/internal/manual"
	"github.com/gmkbenjamin/scoutdeck/internal/motion"
)

// runLoop runs the real velocity loop with the app's publish step. There is no
// publisher, so nothing leaves the process; it returns the last velocity.
func runLoop(t *testing.T, a *application) func() control.Motion {
	t.Helper()
	var mu sync.Mutex
	var last control.Motion
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(control.Interval)
		defer tick.Stop()
		_ = a.control.Run(ctx, tick.C, func(m control.Motion) error {
			_ = a.publish(m) // fails only because there is no robot
			mu.Lock()
			last = m
			mu.Unlock()
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func() control.Motion { mu.Lock(); defer mu.Unlock(); return last }
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + what)
		}
	}
}

func startMove(t *testing.T, a *application, ctx context.Context, metres float64) chan motion.Result {
	t.Helper()
	res := make(chan motion.Result, 1)
	go func() {
		r, err := a.Move(ctx, motion.Goal{Kind: motion.Drive, Target: metres, Speed: 0.2})
		if err != nil {
			r.Error = "refused: " + err.Error()
		}
		res <- r
	}()
	waitFor(t, "move started", func() bool { return a.act.snapshot(motion.Pose{}).Kind == "move" })
	return res
}

func result(t *testing.T, res chan motion.Result, within time.Duration) motion.Result {
	t.Helper()
	select {
	case r := <-res:
		return r
	case <-time.After(within):
		t.Fatal("still moving")
		return motion.Result{}
	}
}

const manualText = "manual controls have priority; release them first"

var (
	pad   = []manual.Pad{{ID: 1, Standard: true}}
	idle  = manual.Frame{Focused: true, Pads: pad}
	keyX  = manual.Frame{Focused: true, Pads: pad, Keyboard: manual.Keyboard{Buttons: manual.Stop}}
	keyW  = manual.Frame{Focused: true, Pads: pad, Keyboard: manual.Keyboard{Forward: true}}
	other = manual.Frame{Pads: []manual.Pad{{ID: 1, Standard: true, Buttons: manual.Stop}}}
)

func TestShortStopTapEndsMove(t *testing.T) {
	for i := 0; i < 8; i++ {
		a := newTestApp(t)
		runLoop(t, a)
		g := &Game{app: a}
		g.applyInput(idle)
		res := startMove(t, a, context.Background(), 2)
		time.Sleep(time.Duration(i) * 13 * time.Millisecond) // any phase of the tick
		g.applyInput(keyX)
		g.applyInput(idle)
		if r := result(t, res, 300*time.Millisecond); r.StoppedBy != "manual" || r.Error != manualText {
			t.Fatalf("tap %d: %+v", i, r)
		}
	}
}

func TestStopTapDuringObstacleWaitEndsPatrol(t *testing.T) {
	for name, tap := range map[string]manual.Frame{"stop": keyX, "drive": keyW} {
		a := newTestApp(t)
		a.sensors.setRange(0.10, time.Now().Add(-40*time.Millisecond))
		a.sensors.setRange(0.10, time.Now())
		g := &Game{app: a}
		g.applyInput(idle)
		if err := a.routes.put(motion.Route{Name: "r", DockAfter: true, Steps: []motion.Step{{Motion: control.Motion{Y: 0.2}, Seconds: 1, Distance: 0.4}}}); err != nil {
			t.Fatal(err)
		}
		a.sensors.tracker.Command(control.Motion{Y: 0.2}, time.Now())
		a.sensors.tracker.Odometry(0.2, 0, time.Now()) // plan by distance
		a.sensors.tracker.Command(control.Motion{}, time.Now())
		a.sensors.tracker.Odometry(0, 0, time.Now())
		if err := a.Patrol(context.Background(), "r"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "obstacle wait", func() bool {
			a.act.mu.Lock()
			defer a.act.mu.Unlock()
			return a.act.step == 1 && a.act.mover == nil
		})
		time.Sleep(50 * time.Millisecond)
		g.applyInput(tap)
		g.applyInput(idle)
		waitFor(t, "patrol ended", func() bool { return a.act.snapshot(motion.Pose{}).Kind == "" })
		a.opWG.Wait()
		if r := a.act.snapshot(motion.Pose{}).Last; r == nil || r.StoppedBy != "manual" || r.Error != manualText || a.dockingActive() {
			t.Fatalf("%s: %+v docking=%v", name, r, a.dockingActive())
		}
	}
}

func TestHeldDriveKeyTakesOverWithoutRelease(t *testing.T) {
	a := newTestApp(t)
	last := runLoop(t, a)
	g := &Game{app: a}
	g.applyInput(idle)
	res := startMove(t, a, context.Background(), -2)
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 30; i++ {
		g.applyInput(keyW)
		time.Sleep(16 * time.Millisecond)
	}
	if r := result(t, res, 0+time.Millisecond); r.StoppedBy != "manual" {
		t.Fatalf("%+v", r)
	}
	if m := last(); m != (control.Motion{Y: .2}) {
		t.Fatalf("held key is not driving: %+v", m)
	}
}

func TestStopAllStillReportsCancelled(t *testing.T) {
	a := newTestApp(t)
	runLoop(t, a)
	res := startMove(t, a, context.Background(), 2)
	_ = a.stopAll(context.Background())
	if r := result(t, res, 300*time.Millisecond); r.StoppedBy != "cancelled" || r.Error != "" {
		t.Fatalf("%+v", r)
	}
}

// A change of window releases held keys but ends neither a move nor docking,
// whichever moment of the control tick it hits.
func TestFocusLossKeepsMoveAndDocking(t *testing.T) {
	a := newTestApp(t)
	last := runLoop(t, a)
	g := &Game{app: a}
	g.applyInput(idle)
	res := startMove(t, a, context.Background(), 0.5)
	for i := 0; i < 5; i++ {
		g.applyInput(other)
		time.Sleep(110 * time.Millisecond) // covers one of the goal's ticks
		g.applyInput(other)
		g.applyInput(idle)
		time.Sleep(200 * time.Millisecond)
	}
	if r := result(t, res, 6*time.Second); !r.Completed {
		t.Fatalf("%+v", r)
	}

	g.applyInput(keyW)
	waitFor(t, "driving", func() bool { return last().Y > 0 })
	g.applyInput(other)
	waitFor(t, "held key released", func() bool { return last() == control.Motion{} })

	b := newTestApp(t)
	d := docking.New(b.ctx, docking.Hooks{
		Prepare: func(context.Context) error { return b.checkAutonomy(time.Now()) },
		Start:   func(context.Context) error { return nil },
		Cancel:  func(context.Context) error { return nil },
		Probe:   func(context.Context) (docking.Power, error) { return docking.Power{}, nil },
	})
	b.setDockManager(d)
	h := &Game{app: b}
	h.applyInput(idle)
	h.applyInput(other)
	if _, err := b.startDock(b.ctx, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	h.applyInput(idle)
	h.applyInput(other)
	time.Sleep(50 * time.Millisecond)
	if !d.Active() {
		t.Fatalf("losing focus ended docking: %+v", d.Snapshot())
	}
	h.applyInput(idle)
	h.applyInput(keyX)
	waitFor(t, "X cancels docking", func() bool { return !d.Active() })
}

func TestStopDuringAutoDockCountdown(t *testing.T) {
	onBattery := func() {
		batteryMu.Lock()
		batteryPercent, batteryChargeState, batteryAt = 15, 1, time.Now()
		batteryMu.Unlock()
	}
	for name, tc := range map[string]struct {
		act  func(*application, *Game)
		dock bool
	}{
		"stopAll": {func(a *application, _ *Game) { _ = a.stopAll(context.Background()) }, false},
		"x tap":   {func(_ *application, g *Game) { g.applyInput(keyX); g.applyInput(idle) }, false},
		"window": {func(a *application, g *Game) {
			g.applyInput(other)
			waitFor(t, "halt published", func() bool { return a.control.Sending() == "manual-stop" })
			g.applyInput(other)
		}, true},
		"nobody": {func(*application, *Game) {}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newTestApp(t)
			a.audio = &agent.SSHAudio{}
			a.settings.AutoDock, a.settings.AutoDockAt = true, 20
			onBattery()
			runLoop(t, a)
			g := &Game{app: a}
			g.applyInput(idle)
			a.autoDock.state.DueAt = time.Now().Add(1500 * time.Millisecond)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { a.watchAutoDock(ctx); close(done) }()
			tc.act(a, g)
			time.Sleep(2300 * time.Millisecond)
			docked := a.dockingActive()
			cancel()
			<-done
			if docked != tc.dock {
				t.Fatalf("docking = %v, want %v", docked, tc.dock)
			}
		})
	}
}

// webContext is the request context of the paired web app.
func webContext(t *testing.T) context.Context {
	t.Helper()
	var ctx context.Context
	api := &agent.API{Token: "t", Extra: func(mux *http.ServeMux) {
		mux.HandleFunc("GET /ctx", func(_ http.ResponseWriter, r *http.Request) { ctx = context.WithoutCancel(r.Context()) })
	}}
	r := httptest.NewRequest("GET", "/ctx", strings.NewReader(""))
	r.AddCookie(&http.Cookie{Name: agent.SessionCookie, Value: agent.SessionValue("t")})
	api.Handler().ServeHTTP(httptest.NewRecorder(), r)
	if ctx == nil || !agent.FromWebSession(ctx) {
		t.Fatal("no web session context")
	}
	return ctx
}

func TestPhoneDrivingTakesOverFromMove(t *testing.T) {
	back := control.Motion{Y: -.2}
	t.Run("takes over", func(t *testing.T) {
		a := newTestApp(t)
		last := runLoop(t, a)
		res := startMove(t, a, context.Background(), 2)
		waitFor(t, "forward", func() bool { return last().Y > 0 })
		if err := a.webDrive(control.Motion{}, 300*time.Millisecond); err != nil || a.humanAt.Load() != 0 {
			t.Fatal("zero command took over", err)
		}
		if a.act.snapshot(motion.Pose{}).Kind != "move" {
			t.Fatal("zero command ended the move")
		}
		if err := a.webDrive(back, 300*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if r := result(t, res, 100*time.Millisecond); r.StoppedBy != "manual" || r.Error != string(webTakeover) {
			t.Fatalf("%+v", r)
		}
		waitFor(t, "following the phone", func() bool { return last() == back })
	})
	t.Run("stop wins", func(t *testing.T) {
		for _, stopFirst := range []bool{true, false} {
			a := newTestApp(t)
			_, cancel := context.WithCancelCause(context.Background())
			if err := a.act.begin("move", "test", cancel); err != nil {
				t.Fatal(err)
			}
			if stopFirst {
				a.act.stop()
			}
			done := make(chan error, 1)
			go func() { done <- a.webDrive(back, 500*time.Millisecond) }()
			waitFor(t, "drive accepted", func() bool { return a.humanAt.Load() != 0 })
			time.Sleep(20 * time.Millisecond)
			if stopFirst {
				a.control.Stop() // the rest of a stopAll that the drive ran into
			} else {
				_ = a.stopAll(context.Background())
			}
			a.act.end(nil)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			last := runLoop(t, a)
			time.Sleep(150 * time.Millisecond)
			if m := last(); m != (control.Motion{}) {
				t.Fatalf("stopFirst=%v: driving after Stop: %+v", stopFirst, m)
			}
		}
	})
	t.Run("late joystick request", func(t *testing.T) {
		a := newTestApp(t)
		runLoop(t, a)
		res := startMove(t, a, webContext(t), 2)
		time.Sleep(100 * time.Millisecond)
		if err := a.webDrive(back, 300*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if a.act.snapshot(motion.Pose{}).Kind != "move" {
			t.Fatal("late request ended the move")
		}
		time.Sleep(webGrace)
		if err := a.webDrive(back, 300*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if r := result(t, res, 100*time.Millisecond); r.StoppedBy != "manual" {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("single very late joystick request", func(t *testing.T) {
		a := newTestApp(t)
		runLoop(t, a)
		res := startMove(t, a, webContext(t), 0.4)
		time.Sleep(webGrace + 300*time.Millisecond)
		if a.act.snapshot(motion.Pose{}).Kind != "move" {
			t.Fatal("the move ended before the request")
		}
		if err := a.webDrive(back, 300*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if r := result(t, res, 6*time.Second); !r.Completed {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("steering after the grace", func(t *testing.T) {
		a := newTestApp(t)
		last := runLoop(t, a)
		res := startMove(t, a, webContext(t), 2)
		time.Sleep(webGrace + 100*time.Millisecond)
		for i := 0; i < 2; i++ {
			if err := a.webDrive(back, 300*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if r := result(t, res, 100*time.Millisecond); r.StoppedBy != "manual" || r.Error != string(webTakeover) {
			t.Fatalf("%+v", r)
		}
		waitFor(t, "following the phone", func() bool { return last() == back })
	})
	t.Run("token drive does not", func(t *testing.T) {
		a := newTestApp(t)
		runLoop(t, a)
		res := startMove(t, a, context.Background(), 0.2)
		time.Sleep(150 * time.Millisecond)
		// What api.Drive does.
		if err := a.dockManager().WhileIdle(func() error { return a.control.Drive(back, 300*time.Millisecond, time.Now()) }); err != nil {
			t.Fatal(err)
		}
		if r := result(t, res, 5*time.Second); !r.Completed {
			t.Fatalf("%+v", r)
		}
	})
}
