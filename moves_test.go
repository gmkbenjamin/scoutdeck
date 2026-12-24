package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/agent"
	"github.com/gmkbenjamin/scoutdeck/internal/control"
	"github.com/gmkbenjamin/scoutdeck/internal/docking"
	"github.com/gmkbenjamin/scoutdeck/internal/events"
	"github.com/gmkbenjamin/scoutdeck/internal/motion"
)

func TestActivityIntentAxes(t *testing.T) {
	now := time.Now()
	var ac activity
	if m, ok := ac.intent(); ok || m != (control.Motion{}) {
		t.Fatalf("empty activity intent = (%+v, %v), want zero/false", m, ok)
	}

	cases := []struct {
		name string
		goal motion.Goal
		want control.Motion
	}{
		{name: "drive_forward", goal: motion.Goal{Kind: motion.Drive, Target: 0.5, Speed: 0.2}, want: control.Motion{Y: 0.2}},
		{name: "drive_back", goal: motion.Goal{Kind: motion.Drive, Target: -0.5, Speed: 0.2}, want: control.Motion{Y: -0.2}},
		{name: "strafe_left", goal: motion.Goal{Kind: motion.Strafe, Target: 0.5, Speed: 0.15}, want: control.Motion{X: -0.15}},
		{name: "strafe_right", goal: motion.Goal{Kind: motion.Strafe, Target: -0.5, Speed: 0.15}, want: control.Motion{X: 0.15}},
		{name: "turn_left", goal: motion.Goal{Kind: motion.Turn, Target: 1.0, Speed: 1.0}, want: control.Motion{Z: 1.0}},
		{name: "turn_right", goal: motion.Goal{Kind: motion.Turn, Target: -1.0, Speed: 1.0}, want: control.Motion{Z: -1.0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ac.begin("move", tc.name, nil); err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer ac.end(nil)
			ac.setMover(motion.NewMover(tc.goal, motion.Pose{}, now))
			got, ok := ac.intent()
			if !ok || got != tc.want {
				t.Fatalf("intent() = (%+v, %v), want (%+v, true)", got, ok, tc.want)
			}
		})
	}

	if err := ac.begin("patrol", "p", nil); err != nil {
		t.Fatalf("begin patrol: %v", err)
	}
	defer ac.end(nil)
	ac.setMover(motion.NewMover(motion.Goal{Kind: motion.Drive, Target: 1, Speed: 0.2}, motion.Pose{}, now))
	if m, ok := ac.intent(); ok || m != (control.Motion{}) {
		t.Fatalf("patrol intent = (%+v, %v), want zero/false", m, ok)
	}
}

func newTestApp(t *testing.T) *application {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("AppData", home) // os.UserConfigDir on Windows
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := &application{
		ctx:        ctx,
		cancel:     cancel,
		connCtx:    ctx,
		connCancel: cancel,
		events:     &events.Log{Dir: t.TempDir()},
	}
	a.ready.Store(true)
	a.setDockManager(docking.New(ctx, docking.Hooks{
		Prepare: func(context.Context) error { return nil },
		Start:   func(context.Context) error { return nil },
		Cancel:  func(context.Context) error { return nil },
		Probe:   func(context.Context) (docking.Power, error) { return docking.Power{}, nil },
	}))
	return a
}

func TestRunRouteStopsOnObstacleCancelRetryStallAndPatrolDockAfter(t *testing.T) {
	t.Run("obstacle_wait_cancel", func(t *testing.T) {
		a := newTestApp(t)
		now := time.Now()
		a.sensors.tracker.Command(control.Motion{Y: 0.2}, now.Add(-500*time.Millisecond))
		a.sensors.tracker.Odometry(0.2, 0, now.Add(-480*time.Millisecond))
		a.sensors.tracker.Command(control.Motion{}, now.Add(-460*time.Millisecond))
		a.sensors.tracker.Reset(now.Add(-450 * time.Millisecond))
		a.sensors.setRange(0.10, now.Add(-40*time.Millisecond))
		a.sensors.setRange(0.10, now)

		route := motion.Route{
			Name: "blocked",
			Steps: []motion.Step{
				{Motion: control.Motion{Y: 0.2}, Distance: 0.5, Seconds: 3},
				{Motion: control.Motion{}, Seconds: 2},
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		resCh := make(chan motion.Result, 1)
		started := time.Now()
		go func() { resCh <- a.runRoute(ctx, route) }()

		deadline := time.Now().Add(time.Second)
		for {
			a.act.mu.Lock()
			inWait := a.act.step == 1 && a.act.mover == nil
			a.act.mu.Unlock()
			if inWait {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("route did not reach obstacle wait")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()

		select {
		case res := <-resCh:
			if res.Completed || res.StoppedBy != "cancelled" || res.Achieved != 0 {
				t.Fatalf("runRoute = %+v, want StoppedBy=cancelled Achieved=0 Completed=false", res)
			}
			if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
				t.Fatalf("cancelled route took %v, expected prompt abort", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runRoute did not return after cancel during obstacle wait")
		}
	})

	t.Run("obstacle_retry_completes", func(t *testing.T) {
		a := newTestApp(t)
		now := time.Now()
		a.sensors.tracker.Command(control.Motion{Y: 0.2}, now.Add(-500*time.Millisecond))
		a.sensors.tracker.Odometry(0.2, 0, now.Add(-480*time.Millisecond))
		a.sensors.tracker.Command(control.Motion{}, now.Add(-460*time.Millisecond))
		a.sensors.tracker.Reset(now.Add(-450 * time.Millisecond))
		a.sensors.setRange(0.10, now.Add(-40*time.Millisecond))
		a.sensors.setRange(0.10, now)

		route := motion.Route{
			Name: "retry",
			Steps: []motion.Step{
				{Motion: control.Motion{Y: 0.2}, Distance: 0.15, Seconds: 1},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		resCh := make(chan motion.Result, 1)
		go func() { resCh <- a.runRoute(ctx, route) }()

		deadline := time.Now().Add(time.Second)
		for {
			a.act.mu.Lock()
			inWait := a.act.step == 1 && a.act.mover == nil
			a.act.mu.Unlock()
			if inWait {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("route did not enter obstacle wait")
			}
			time.Sleep(5 * time.Millisecond)
		}

		feedStop := make(chan struct{})
		go func() {
			tk := time.NewTicker(20 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-feedStop:
					return
				case now := <-tk.C:
					a.sensors.setRange(math.Inf(1), now)
					a.sensors.tracker.Command(control.Motion{Y: 0.2}, now)
					a.sensors.tracker.Odometry(0.2, 0, now)
				}
			}
		}()
		defer close(feedStop)

		select {
		case res := <-resCh:
			if !res.Completed || res.StoppedBy != "" || res.Achieved != 1 {
				t.Fatalf("retry runRoute = %+v, want Completed=true Achieved=1", res)
			}
		case <-ctx.Done():
			t.Fatal("obstacle retry did not complete in time")
		}
	})

	t.Run("stalled_aborts_route", func(t *testing.T) {
		a := newTestApp(t)
		route := motion.Route{
			Name: "stalled",
			Steps: []motion.Step{
				{Motion: control.Motion{Z: 1.0}, Turn: 1.0, Seconds: 1},
				{Motion: control.Motion{}, Seconds: 0.2},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		res := a.runRoute(ctx, route)
		if res.Completed || res.StoppedBy != "stalled" || res.Achieved != 0 {
			t.Fatalf("runRoute = %+v, want StoppedBy=stalled Achieved=0 Completed=false", res)
		}
	})

	t.Run("patrol_dock_after_starts_dock", func(t *testing.T) {
		a := newTestApp(t)
		r := motion.Route{
			Name:      "short",
			DockAfter: true,
			Steps:     []motion.Step{{Motion: control.Motion{}, Seconds: 0.05}},
		}
		if err := a.routes.put(r); err != nil {
			t.Fatalf("put route: %v", err)
		}
		if err := a.Patrol(context.Background(), "short"); err != nil {
			t.Fatalf("Patrol: %v", err)
		}
		d := a.dockManager()
		deadline := time.Now().Add(2 * time.Second)
		for !d.Active() {
			if time.Now().After(deadline) {
				t.Fatal("Patrol with DockAfter did not start docking")
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = d.Cancel(context.Background())
		a.opWG.Wait()
	})
}

func TestApproachDockResultNormalization(t *testing.T) {
	t.Run("already_in_position", func(t *testing.T) {
		a := newTestApp(t)
		t0 := time.Now().Add(-2 * time.Second)
		a.sensors.tracker.Command(control.Motion{Y: 0.2}, t0)
		a.sensors.tracker.Odometry(0.2, 0, t0.Add(20*time.Millisecond))
		a.sensors.tracker.Reset(t0.Add(20 * time.Millisecond))
		for step := 1; step <= 40; step++ {
			a.sensors.tracker.Odometry(motion.DockApproach/0.8, 0, t0.Add(20*time.Millisecond+time.Duration(step*20)*time.Millisecond))
		}
		a.sensors.tracker.Command(control.Motion{}, t0.Add(820*time.Millisecond))
		a.sensors.tracker.Odometry(0, 0, t0.Add(820*time.Millisecond))
		for step := 0; step <= 40; step++ {
			a.sensors.tracker.Gyro(math.Pi/0.8, t0.Add(840*time.Millisecond+time.Duration(step*20)*time.Millisecond))
		}
		if p := a.sensors.tracker.Pose(); len(motion.ApproachPlan(p)) != 0 {
			t.Fatalf("expected empty ApproachPlan at pose %+v", p)
		}
		if err := a.approachDock(context.Background()); err != nil {
			t.Fatalf("approachDock: %v", err)
		}
		snap := a.act.snapshot(a.sensors.tracker.Pose())
		if snap.Last == nil || snap.Last.Kind != "approach" || !snap.Last.Completed || snap.Last.StoppedBy != "" {
			t.Fatalf("Last = %+v, want approach Completed=true StoppedBy=\"\"", snap.Last)
		}
	})

	t.Run("obstacle_handover_marks_completed", func(t *testing.T) {
		a := newTestApp(t)
		now := time.Now()
		a.sensors.setRange(0.10, now.Add(-30*time.Millisecond))
		a.sensors.setRange(0.10, now)

		approachErr := make(chan error, 1)
		nativeStarted := make(chan struct{})
		d := docking.New(a.connContext(), docking.Hooks{
			ShouldApproach: func() bool { return true },
			Approach: func(ctx context.Context) error {
				err := a.approachDock(ctx)
				approachErr <- err
				return err
			},
			Prepare: func(context.Context) error { return nil },
			Start: func(context.Context) error {
				close(nativeStarted)
				return nil
			},
			Cancel: func(context.Context) error { return nil },
			Probe:  func(context.Context) (docking.Power, error) { return docking.Power{}, nil },
		})
		a.setDockManager(d)
		t.Cleanup(func() { _ = d.Cancel(context.Background()) })

		stopGyro := make(chan struct{})
		go func() {
			tk := time.NewTicker(20 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopGyro:
					return
				case now := <-tk.C:
					a.sensors.tracker.Gyro(4.0, now)
				}
			}
		}()
		defer close(stopGyro)

		if _, err := a.startDock(context.Background(), 15*time.Second); err != nil {
			t.Fatalf("startDock: %v", err)
		}
		select {
		case err := <-approachErr:
			if err != nil {
				t.Fatalf("approachDock: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("approachDock did not finish")
		}
		select {
		case <-nativeStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("native docking did not start after obstacle handover")
		}
		snap := a.act.snapshot(a.sensors.tracker.Pose())
		if snap.Last == nil || snap.Last.Kind != "approach" || !snap.Last.Completed || snap.Last.StoppedBy != "" {
			t.Fatalf("Last = %+v, want approach Completed=true StoppedBy=\"\"", snap.Last)
		}
	})
}

func TestStartDockAsyncAndMutualExclusion(t *testing.T) {
	t.Run("approaching_blocks_move_and_transitions_to_native", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", home)
		t.Setenv("AppData", home) // os.UserConfigDir on Windows
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		approachEntered := make(chan struct{})
		releaseApproach := make(chan struct{})
		nativeStarted := make(chan struct{})

		a := &application{
			ctx:        ctx,
			cancel:     cancel,
			connCtx:    ctx,
			connCancel: cancel,
			events:     &events.Log{Dir: t.TempDir()},
		}
		a.ready.Store(true)

		d := docking.New(ctx, docking.Hooks{
			ShouldApproach: func() bool { return true },
			Approach: func(ctx context.Context) error {
				if err := a.driveApproachTick(control.Motion{Y: 0.1}); err != nil {
					return err
				}
				close(approachEntered)
				select {
				case <-releaseApproach:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			Prepare: func(context.Context) error { return nil },
			Start: func(context.Context) error {
				close(nativeStarted)
				return nil
			},
			Cancel: func(context.Context) error { return nil },
			Probe:  func(context.Context) (docking.Power, error) { return docking.Power{}, nil },
		})
		a.setDockManager(d)
		t.Cleanup(func() { _ = d.Cancel(context.Background()) })

		t0 := time.Now()
		raw, err := a.startDock(ctx, 15*time.Second)
		if err != nil {
			t.Fatalf("startDock: %v", err)
		}
		if time.Since(t0) > 200*time.Millisecond {
			t.Fatalf("startDock blocked for %v; expected async approach return", time.Since(t0))
		}
		op, ok := raw.(docking.Operation)
		if !ok || !op.Active || op.State != "approaching" {
			t.Fatalf("startDock op = %#v, want active approaching", raw)
		}
		if d.NativeActive() {
			t.Fatal("NativeActive reported true during pre-native approach")
		}

		<-approachEntered
		if _, err := a.Move(ctx, motion.Goal{Kind: motion.Drive, Target: 0.5}); err == nil || !strings.Contains(err.Error(), "docking") {
			t.Fatalf("Move during approaching error = %v, want docking error", err)
		}
		if _, err := a.startDock(ctx, 15*time.Second); err == nil {
			t.Fatal("expected second startDock call to fail while active")
		}

		close(releaseApproach)
		select {
		case <-nativeStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("native Start hook did not run after approach completed")
		}
		if !d.NativeActive() {
			t.Fatal("NativeActive reported false after native Start began")
		}
	})

	t.Run("stopAll_cancels_pre_native_without_native_cancel_or_nil_panic", func(t *testing.T) {
		a := newTestApp(t)
		ctx := context.Background()
		inApproach := make(chan struct{})
		var nativeCancels atomic.Int32
		d := docking.New(a.connContext(), docking.Hooks{
			ShouldApproach: func() bool { return true },
			Approach: func(ctx context.Context) error {
				close(inApproach)
				<-ctx.Done()
				return ctx.Err()
			},
			Prepare: func(context.Context) error { return nil },
			Start:   func(context.Context) error { return nil },
			Cancel: func(context.Context) error {
				nativeCancels.Add(1)
				return nil
			},
			Probe: func(context.Context) (docking.Power, error) { return docking.Power{}, nil },
		})
		a.setDockManager(d)

		if _, err := a.startDock(ctx, 15*time.Second); err != nil {
			t.Fatalf("startDock: %v", err)
		}
		<-inApproach
		// stopAll cancels docking cleanly and handles nil a.pub without panicking.
		if err := a.stopAll(ctx); err == nil || !strings.Contains(err.Error(), "not connected") {
			t.Fatalf("stopAll with nil pub = %v, want not connected error", err)
		}
		if d.Active() || nativeCancels.Load() != 0 {
			t.Fatalf("after pre-native stopAll: active=%v cancels=%d", d.Active(), nativeCancels.Load())
		}
	})
}

func TestSyncObjectDetectorAndSetGuardRace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("AppData", home) // os.UserConfigDir on Windows

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := &application{
		ctx:        ctx,
		cancel:     cancel,
		connCtx:    ctx,
		connCancel: cancel,
		events:     &events.Log{Dir: t.TempDir()},
		settings:   settings{Guard: GuardSettings{Armed: true, Objects: true}},
	}
	a.syncObjectDetector()
	if a.guard.objSub != nil {
		t.Fatal("expected objSub nil while not ready")
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				switch (id + j) % 5 {
				case 0:
					_ = a.setGuard(GuardSettings{Armed: true, Objects: true, Sensitivity: 50, Cooldown: 10})
				case 1:
					_ = a.setGuard(GuardSettings{Armed: false, Objects: false, Sensitivity: 50, Cooldown: 10})
				case 2:
					a.syncObjectDetector()
				case 3:
					a.closeObjectDetector()
				case 4:
					_ = a.status()
					a.ready.Store((j % 2) == 0)
				}
			}
		}(i)
	}
	wg.Wait()
	if err := a.disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
}

func TestDisconnectConcurrentWithStopAllStartDockAndWatchMaster(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		a := newTestApp(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		a.done = done
		close(done)

		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			a.watchMaster(ctx)
		}()

		var wg sync.WaitGroup
		wg.Add(5)
		go func() { defer wg.Done(); _ = a.disconnect() }()
		go func() { defer wg.Done(); _ = a.stopAll(context.Background()) }()
		go func() { defer wg.Done(); _, _ = a.startDock(context.Background(), 15*time.Second) }()
		go func() { defer wg.Done(); _ = a.cancelDockNative(context.Background()) }()
		go func() { defer wg.Done(); _ = a.publish(control.Motion{}) }()

		wg.Wait()
		cancel()
		<-watchDone
	}
}

func TestRecorderStatusAndSequentialStartFeedStopRace(t *testing.T) {
	installFakeFFmpeg(t, fakePlain)

	t.Run("status_non_blocking_during_audio_wait", func(t *testing.T) {
		media.PutFrame([]byte("jpeg"))
		t.Cleanup(func() { media.PutFrame(nil) })

		var rec recorder
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		outDir := t.TempDir()
		startErr := make(chan error, 1)
		go func() {
			_, err := rec.Start(ctx, outDir)
			startErr <- err
		}()

		deadline := time.Now().Add(time.Second)
		for {
			rec.mu.Lock()
			starting := rec.starting
			rec.mu.Unlock()
			if starting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("recorder did not enter starting phase")
			}
			time.Sleep(5 * time.Millisecond)
		}

		t0 := time.Now()
		st := rec.status()
		if elapsed := time.Since(t0); elapsed > 100*time.Millisecond {
			t.Fatalf("status blocked for %v during audio wait", elapsed)
		}
		if st.Active {
			t.Fatal("status Active = true before ffmpeg started")
		}
		if _, err := rec.Start(ctx, outDir); err == nil || !strings.Contains(err.Error(), "already starting") {
			t.Fatalf("concurrent Start error = %v, want already starting", err)
		}

		cancel()
		select {
		case err := <-startErr:
			if err == nil {
				t.Fatal("expected cancelled error from aborted Start")
			}
		case <-time.After(time.Second):
			t.Fatal("recorder Start did not abort promptly on cancel")
		}
	})

	t.Run("sequential_start_feed_stop_cycles", func(t *testing.T) {
		t.Cleanup(func() { media.PutFrame(nil) })
		var rec recorder
		outDir := t.TempDir()

		for cycle := 0; cycle < 2; cycle++ {
			ctx, cancel := context.WithCancel(context.Background())
			feedDone := make(chan struct{})
			go func() {
				defer close(feedDone)
				tk := time.NewTicker(10 * time.Millisecond)
				defer tk.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tk.C:
						media.PutFrame([]byte("jpeg-frame"))
						media.Audio([]byte{0xff, 0xf1, 0x00})
					}
				}
			}()
			media.PutFrame([]byte("jpeg-frame"))

			path, err := rec.Start(ctx, outDir)
			if err != nil {
				cancel()
				<-feedDone
				t.Fatalf("cycle %d Start: %v", cycle, err)
			}

			deadline := time.Now().Add(2 * time.Second)
			for rec.status().Frames < 2 {
				if time.Now().After(deadline) {
					cancel()
					<-feedDone
					_, _ = rec.Stop()
					t.Fatalf("cycle %d feed did not write frames", cycle)
				}
				time.Sleep(10 * time.Millisecond)
			}

			// Cycle 0 stops at once, possibly before ffmpeg has opened its
			// audio input; cycle 1 first waits until audio has arrived.
			if cycle == 1 {
				deadline := time.Now().Add(15 * time.Second)
				for {
					if st, err := os.Stat(path + ".audio"); err == nil && st.Size() > 0 {
						break
					}
					if time.Now().After(deadline) {
						cancel()
						<-feedDone
						_, _ = rec.Stop()
						t.Fatal("ffmpeg received no audio")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}

			stoppedPath, err := rec.Stop()
			cancel()
			<-feedDone
			if err != nil {
				t.Fatalf("cycle %d Stop: %v (path=%s)", cycle, err, stoppedPath)
			}
			if stoppedPath != path {
				t.Fatalf("cycle %d Stop path = %q, want %q", cycle, stoppedPath, path)
			}
			if st := rec.status(); st.Active {
				t.Fatalf("cycle %d status still active after Stop", cycle)
			}
			if st, err := os.Stat(path + ".audio"); err != nil || st.Size() == 0 {
				t.Fatalf("cycle %d: ffmpeg received no audio (%v)", cycle, err)
			}
			// Different timestamped names per second or ensure next cycle filename differs:
			time.Sleep(1100 * time.Millisecond)
		}
	})
}

// simDrive feeds the tracker a drive (m/s ahead, rad/s left) on its own clock.
func simDrive(a *application, clock *time.Time, v, w float64, d time.Duration) {
	tr := &a.sensors.tracker
	tr.Command(control.Motion{Y: v, Z: w}, *clock)
	for end := clock.Add(d); clock.Before(end); {
		*clock = clock.Add(10 * time.Millisecond)
		tr.Odometry(v, 0, *clock)
		tr.Gyro(w, *clock)
	}
	tr.Command(control.Motion{}, *clock)
	tr.Odometry(0, 0, *clock)
}

func setBattery(t *testing.T, charge int, at time.Time) {
	t.Helper()
	batteryMu.Lock()
	p, c, old, plugged := batteryPercent, batteryChargeState, batteryAt, batteryPluggedAt
	batteryPercent, batteryAt = 80, at
	setChargeState(charge, at)
	batteryMu.Unlock()
	t.Cleanup(func() {
		batteryMu.Lock()
		batteryPercent, batteryChargeState, batteryAt, batteryPluggedAt = p, c, old, plugged
		batteryMu.Unlock()
	})
}

func postPoseReset(t *testing.T, a *application) {
	t.Helper()
	mux := http.NewServeMux()
	a.registerFeatures(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/v1/pose/reset", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"x":0,"y":0,"yaw":0,"odometer_m":0,"turned_rad":0`) {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
}

func TestPoseResetKeepsTheDock(t *testing.T) {
	onDock := func(t *testing.T) (*application, *time.Time) {
		a := newTestApp(t)
		a.audio = &agent.SSHAudio{}
		setBattery(t, 1, time.Now())
		clock := time.Now().Add(-10 * time.Minute)
		a.sensors.tracker.Gyro(0, clock)
		a.startMap(clock)
		a.setOriginAtDock(true)
		return a, &clock
	}
	origin := func(a *application) any { return a.sensorStatus(time.Now())["map_origin"] }

	t.Run("away from the dock", func(t *testing.T) {
		a, clock := onDock(t)
		simDrive(a, clock, 0.3, 0, 10*time.Second)
		postPoseReset(t, a)
		if origin(a) != "start" || a.mapStartsAtDock(time.Now()) {
			t.Fatalf("map origin %v", origin(a))
		}
		simDrive(a, clock, 0.3, 0, 4*time.Second)
		if !a.needsApproach() {
			t.Fatal("assisted docking was switched off")
		}
		for i := 0; i < 12; i++ {
			p, _ := a.sensors.tracker.FromDock()
			plan := motion.ApproachPlan(p)
			if len(plan) == 0 {
				break
			}
			v, w := 0.3, 0.0
			if plan[0].Kind == motion.Turn {
				v, w = 0, math.Copysign(1, plan[0].Target)
			}
			simDrive(a, clock, v, w, time.Duration(math.Abs(plan[0].Target)/(v+math.Abs(w))*float64(time.Second)))
		}
		// 3 m out, so the approach point is 2.4 m behind the new origin.
		if p := a.sensors.tracker.Pose(); math.Hypot(p.X+2.4, p.Y) > 0.12 {
			t.Fatalf("approach ended at %+v", p)
		}
	})

	t.Run("on the dock", func(t *testing.T) {
		a, clock := onDock(t)
		postPoseReset(t, a)
		if origin(a) != "dock" {
			t.Fatal("a reset on the dock lost it")
		}
		simDrive(a, clock, 0.3, 0, 5*time.Second)
		if !a.needsApproach() {
			t.Fatal("no approach after a reset on the dock")
		}
	})

	t.Run("driven back by hand", func(t *testing.T) {
		a, clock := onDock(t)
		simDrive(a, clock, 0.3, 0, 5*time.Second)
		simDrive(a, clock, -0.3, 0, 4*time.Second) // 0.3 m of drift
		setBattery(t, 0, time.Now().Add(-20*time.Second))
		postPoseReset(t, a)
		if origin(a) != "start" {
			t.Fatal("an old battery report moved the dock")
		}
		setBattery(t, 0, time.Now())
		postPoseReset(t, a)
		if p, _ := a.sensors.tracker.FromDock(); origin(a) != "dock" || !p.AtOrigin() || !a.mapStartsAtDock(time.Now()) {
			t.Fatalf("on the charger, but %v %+v", origin(a), p)
		}
	})

	// The robot is back on the charger with 0.3 m of drift; times are ago.
	for _, c := range []struct {
		name            string
		ssh             bool
		stopped, report time.Duration
		charge          int
		now, later      string // map_origin after the reset and after a charging report
	}{
		{"first charging report soon after stopping", true, 1200 * time.Millisecond, 200 * time.Millisecond, 0, "dock", "dock"},
		{"reset before the next battery report", true, 3 * time.Second, 4 * time.Second, 1, "start", "dock"},
		{"without SSH", false, 90 * time.Second, time.Minute, 0, "dock", "dock"},
		{"without SSH, report still to come", false, 90 * time.Second, 2 * time.Minute, 1, "start", "dock"},
		{"still backing up when the charging report came", true, 100 * time.Millisecond, 400 * time.Millisecond, 0, "dock", "dock"},
		{"without SSH, still backing up when it came", false, 10 * time.Second, 10300 * time.Millisecond, 0, "dock", "dock"},
		{"no report since driving off", true, 3 * time.Second, 8 * time.Second, 0, "start", "dock"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, clock := onDock(t)
			if !c.ssh {
				a.audio = nil
			}
			*clock = time.Now().Add(-c.stopped - 9*time.Second)
			simDrive(a, clock, 0.3, 0, 5*time.Second)
			simDrive(a, clock, -0.3, 0, 4*time.Second)
			setBattery(t, c.charge, time.Now().Add(-c.report))
			postPoseReset(t, a)
			if origin(a) != c.now {
				t.Fatalf("after the reset: %v", origin(a))
			}
			setBattery(t, 0, time.Now())
			if origin(a) != c.later {
				t.Fatalf("after the report: %v", origin(a))
			}
			simDrive(a, clock, 0.3, 0, 5*time.Second)
			if p, _ := a.sensors.tracker.FromDock(); math.Abs(p.X-1.5) > 0.05 {
				t.Fatalf("1.5 m out, measured %+v", p)
			}
		})
	}

	// A report during the push counts, although the heading hold of a move or a
	// stick held askew steers a little.
	for _, m := range []control.Motion{{Y: -0.15, Z: 0.05}, {Y: -0.15, Z: -0.4}, {Y: -0.3, X: 0.03}} {
		t.Run(fmt.Sprintf("backing up with corrections %+v", m), func(t *testing.T) {
			a, clock := onDock(t)
			*clock = time.Now().Add(-7100 * time.Millisecond)
			simDrive(a, clock, 0.3, 0, 5*time.Second)
			for i := 0; i < 20; i++ {
				a.sensors.tracker.Command(m, *clock)
				*clock = clock.Add(100 * time.Millisecond)
			}
			a.sensors.tracker.Command(control.Motion{}, *clock)
			setBattery(t, 0, clock.Add(-time.Second))
			postPoseReset(t, a)
			if p, _ := a.sensors.tracker.FromDock(); origin(a) != "dock" || !p.AtOrigin() {
				t.Fatalf("on the charger, but %v %+v", origin(a), p)
			}
		})
	}

	t.Run("after bad odometry", func(t *testing.T) {
		for _, charge := range []int{0, 1} { // on the charger, then away from it
			a, clock := onDock(t)
			*clock = time.Now().Add(-20 * time.Second)
			simDrive(a, clock, 0.3, 0, 5*time.Second)
			simDrive(a, clock, 1e13, 0, 20*time.Millisecond)
			simDrive(a, clock, -0.3, 0, 5*time.Second)
			setBattery(t, charge, time.Now())
			postPoseReset(t, a)
			want := map[int]string{0: "dock", 1: "start"}[charge]
			if origin(a) != want {
				t.Fatalf("charge state %d: %v", charge, origin(a))
			}
			simDrive(a, clock, 0.3, 0, 5*time.Second)
			setBattery(t, 1, time.Now())
			if got := a.needsApproach(); got != (charge == 0) {
				t.Fatalf("charge state %d: approach %v", charge, got)
			}
		}
	})

	t.Run("SSH set but not working", func(t *testing.T) {
		a, clock := onDock(t)
		t.Setenv("PATH", t.TempDir()) // no ssh command, so nothing is contacted
		a.audio, _ = agent.NewSSHAudio("root@192.0.2.1")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { a.watchPower(ctx); close(done) }()
		waitFor(t, "SSH failure", a.batterySSHFails.Load)
		cancel()
		<-done
		simDrive(a, clock, 0.3, 0, 5*time.Second)
		simDrive(a, clock, -0.3, 0, 4*time.Second)
		setBattery(t, 0, time.Now().Add(-time.Minute))
		postPoseReset(t, a)
		if p, _ := a.sensors.tracker.FromDock(); origin(a) != "dock" || !p.AtOrigin() {
			t.Fatalf("on the charger, but %v %+v", origin(a), p)
		}
	})

	t.Run("dock position unknown", func(t *testing.T) {
		a, clock := onDock(t)
		a.audio = nil
		a.setOriginAtDock(false)
		*clock = time.Now().Add(-30 * time.Second)
		simDrive(a, clock, 0.3, 0, 5*time.Second)
		simDrive(a, clock, -0.3, 0, 4*time.Second)
		setBattery(t, 0, clock.Add(3*time.Second))
		for _, want := range []bool{true, false} { // on the charger, then 1.5 m away
			postPoseReset(t, a)
			if got := a.mapStartsAtDock(time.Now()); got != want || origin(a) != "start" {
				t.Fatalf("label DOCK %v, want %v; map origin %v", got, want, origin(a))
			}
			*clock = clock.Add(5 * time.Second)
			simDrive(a, clock, 0.3, 0, 5*time.Second)
		}
	})

	t.Run("charge state lags after driving off", func(t *testing.T) {
		a, clock := onDock(t)
		setBattery(t, 0, time.Now().Add(-5*time.Minute))
		*clock = time.Now().Add(-1500 * time.Millisecond)
		simDrive(a, clock, 0.3, 0, time.Second)
		setBattery(t, 0, time.Now())
		postPoseReset(t, a)
		setBattery(t, 0, time.Now())
		if p, _ := a.sensors.tracker.FromDock(); origin(a) != "start" || math.Abs(p.X-0.3) > 0.05 {
			t.Fatalf("the dock moved: %v %+v", origin(a), p)
		}
	})
}

func TestChargeStateNotesPluggingIn(t *testing.T) {
	setBattery(t, 1, time.Now()) // restores the globals afterwards
	report := func(charge int32) time.Time {
		onBatteryStatus(&status{Status: []int32{charge, 80}})
		return batteryPluggedAt
	}
	first := report(0)
	if first != batteryAt || report(2) != first || report(1) != first || report(0) == first {
		t.Fatal("not the first charging report after one on battery")
	}
}

func TestPoseResetDuringMove(t *testing.T) {
	a := newTestApp(t)
	runLoop(t, a)
	feedGyro(t, a)
	res := startMove(t, a, context.Background(), 0.5)
	waitFor(t, "0.2 m driven", func() bool { return a.sensors.tracker.Travel().Odometer > 0.2 })
	postPoseReset(t, a)
	r := result(t, res, 8*time.Second)
	if d := a.sensors.tracker.Travel().Odometer; !r.Completed || math.Abs(d-0.5) > 0.06 {
		t.Fatalf("drove %.2f m: %+v", d, r)
	}
}

// feedGyro keeps the tracker integrating the commanded velocity.
func feedGyro(t *testing.T, a *application) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-tk.C:
				a.sensors.tracker.Gyro(0, now)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

func TestMoveRightAfterDockingKeepsTheDock(t *testing.T) {
	a := newTestApp(t)
	a.audio = &agent.SSHAudio{}
	setBattery(t, 1, time.Now())
	clock := time.Now().Add(-10 * time.Minute)
	simDrive(a, &clock, 0.3, 0, 3*time.Second) // the old origin is elsewhere
	a.setDockManager(docking.New(a.ctx, docking.Hooks{
		Prepare: func(context.Context) error { a.setOriginAtDock(false); return nil },
		Start:   func(context.Context) error { return nil },
		Cancel:  func(context.Context) error { return nil },
		Probe:   func(context.Context) (docking.Power, error) { return docking.Power{Connected: true}, nil },
		Docked:  func() { a.sensors.tracker.Docked(time.Now()) },
	}))
	runLoop(t, a)
	feedGyro(t, a)
	ctx, cancel := context.WithCancel(a.ctx)
	watching := make(chan struct{})
	a.setOriginAtDock(true) // the watcher clears it once it is running
	go func() { defer close(watching); a.watchDockOrigin(ctx) }()
	defer func() { cancel(); <-watching }()
	waitFor(t, "watcher running", func() bool { return !a.originAtDock() })
	if _, err := a.startDock(a.ctx, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "docked", func() bool { return !a.dockingActive() })
	before := a.sensors.tracker.Travel()
	res := startMove(t, a, context.Background(), 0.5)
	waitFor(t, "map origin at the dock", a.originAtDock)
	if a.act.snapshot(motion.Pose{}).Kind == "" {
		t.Fatal("the move ended before the map was reset")
	}
	r := result(t, res, 8*time.Second)
	time.Sleep(2 * control.Interval)
	if d := a.sensors.tracker.Travel().Odometer - before.Odometer; !r.Completed || math.Abs(d-0.5) > 0.06 {
		t.Fatalf("drove %.2f m: %+v", d, r)
	}
	if p := a.sensors.tracker.Pose(); math.Hypot(p.X-0.5, p.Y) > 0.06 || !a.needsApproach() || !a.mapStartsAtDock(time.Now()) {
		t.Fatalf("%+v approach=%v", p, a.needsApproach())
	}
}

func TestMapLabel(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	label := func(what string, at time.Time, want bool) {
		t.Helper()
		if a.mapStartsAtDock(at) != want {
			t.Fatalf("%s: dock = %v", what, !want)
		}
	}
	setBattery(t, 1, now.Add(-time.Minute))
	a.startMap(now)
	label("no report yet", now.Add(time.Second), true)
	label("no report at all", now.Add(16*time.Second), false)
	setBattery(t, 1, now.Add(time.Second))
	label("on battery", now.Add(2*time.Second), false)
	setBattery(t, 2, now.Add(2*time.Second))
	label("full on the charger", now.Add(time.Minute), true)
	setBattery(t, 1, now.Add(3*time.Second))
	a.setOriginAtDock(false) // what the start of docking does
	label("docking failed", now.Add(time.Minute), true)
	clock := now.Add(-time.Minute)
	simDrive(a, &clock, 0.3, 0, time.Second)
	postPoseReset(t, a)
	label("reset elsewhere", time.Now(), false)
}

// simRobot runs the real velocity loop against a robot that moves at gain
// times the velocity it is sent and, with odometry, reports that. ahead gives
// the free distance in front at a time since the start.
type simRobot struct {
	mu    sync.Mutex
	y     float64 // metres driven forward
	turns int     // ticks with a turn command
}

func startSim(t *testing.T, a *application, gain float64, odometry bool, ahead func(time.Duration) float64) *simRobot {
	r := &simRobot{}
	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now()
	a.sensors.setRange(ahead(0), started.Add(-10*time.Millisecond))
	a.sensors.setRange(ahead(0), started)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(control.Interval)
		defer tick.Stop()
		_ = a.control.Run(ctx, tick.C, func(m control.Motion) error {
			now := time.Now()
			m, _ = motion.Limit(m, a.sensors.rangeReading(), now)
			a.sensors.tracker.Command(m, now)
			r.mu.Lock()
			r.y += m.Y * gain * control.Interval.Seconds()
			if m.Z != 0 {
				r.turns++
			}
			r.mu.Unlock()
			if odometry {
				a.sensors.tracker.Odometry(m.Y*gain, 0, now)
			}
			return nil
		})
	}()
	go func() {
		defer wg.Done()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				a.sensors.setRange(ahead(now.Sub(started)), now)
			}
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
	return r
}

func (r *simRobot) get() (float64, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.y, r.turns
}

func TestFirstPatrolBeforeOdometry(t *testing.T) {
	free := func(time.Duration) float64 { return math.Inf(1) }
	wall := func(time.Duration) float64 { return 0.10 }
	clearsAfter := func(d time.Duration) func(time.Duration) float64 {
		return func(at time.Duration) float64 {
			if at < d {
				return 0.10
			}
			return math.Inf(1)
		}
	}
	fwd := func(v, secs, dist, commanded float64) motion.Step {
		return motion.Step{Motion: control.Motion{Y: v}, Seconds: secs, Distance: dist, Commanded: commanded}
	}
	curve := motion.Step{Motion: control.Motion{Y: 0.2, Z: 0.5}, Seconds: 2, Distance: 0.3, Turn: 1}
	arc := func(v, secs float64) motion.Step {
		return motion.Step{Motion: control.Motion{Y: v, Z: 0.5}, Seconds: secs, Distance: v * secs, Turn: secs / 2}
	}
	var shortCurves []motion.Step
	for range 15 {
		// The tiny run ahead between two of them is not a gap.
		shortCurves = append(shortCurves, arc(0.2, 0.3), fwd(0.2, 0.1, 0.02, 0.02))
	}
	for _, tc := range []struct {
		name       string
		steps      []motion.Step
		gain       float64
		odometry   bool
		ahead      func(time.Duration) float64
		stoppedBy  string
		secs, dist [2]float64
		check      func(*testing.T, *application, int)
	}{
		// Recorded at 0.3 m/s for 1 s, then at 0.1 m/s for 5 s.
		{name: "merged speeds, old route", steps: []motion.Step{fwd(0.3, 6, 0.81, 0)}, gain: 1, odometry: true, ahead: free, secs: [2]float64{2.5, 3.6}, dist: [2]float64{0.75, 0.95}},
		{name: "merged speeds, no odometry", steps: []motion.Step{fwd(0.3, 6, 0.81, 0.8)}, gain: 1, ahead: free, secs: [2]float64{2.5, 3.2}, dist: [2]float64{0.72, 0.92}},
		{name: "constant speed keeps its time", steps: []motion.Step{fwd(0.2, 3, 0.54, 0.6)}, gain: 0.9, odometry: true, ahead: free, secs: [2]float64{2.85, 3.3}, dist: [2]float64{0.48, 0.6}},
		{name: "blocked", steps: []motion.Step{fwd(0.2, 1, 0.2, 0), curve}, gain: 1, odometry: true, ahead: wall, stoppedBy: "obstacle", secs: [2]float64{2.9, 3.6}, dist: [2]float64{0, 0.01}},
		{name: "blocked for a second", steps: []motion.Step{fwd(0.2, 1.5, 0.3, 0)}, gain: 1, odometry: true, ahead: clearsAfter(time.Second), secs: [2]float64{2.4, 4}, dist: [2]float64{0.2, 0.36}},
		{name: "curve that clears", steps: []motion.Step{curve}, gain: 1, odometry: true, ahead: clearsAfter(300 * time.Millisecond), secs: [2]float64{1.9, 2.4}, dist: [2]float64{0.05, 0.32},
			check: func(t *testing.T, a *application, turns int) {
				if turns < 18 || a.act.missed < 0.1 || a.act.missed > 0.35 {
					t.Fatalf("turned for %d ticks, missed %.2f m", turns, a.act.missed)
				}
			}},
		{name: "curve at a wall", steps: []motion.Step{arc(0.2, 5), fwd(0.2, 1, 0.2, 0)}, gain: 1, odometry: true, ahead: wall, stoppedBy: "obstacle", secs: [2]float64{2.9, 3.6}, dist: [2]float64{0, 0.01},
			check: func(t *testing.T, a *application, turns int) {
				if turns < 25 || math.Abs(a.act.missed) > 0.01 {
					t.Fatalf("turned for %d ticks, missed %.2f m", turns, a.act.missed)
				}
			}},
		// As a phone or gamepad records it: one curve in many short steps.
		{name: "short curves at a wall", steps: shortCurves, gain: 1, odometry: true, ahead: wall, stoppedBy: "obstacle", secs: [2]float64{2.9, 5.9}, dist: [2]float64{0, 0.01}},
		// Both conditions are needed: 3 s, and 25 cm.
		{name: "slow curve at a wall", steps: []motion.Step{arc(0.05, 4)}, gain: 1, odometry: true, ahead: wall, secs: [2]float64{3.9, 4.6}, dist: [2]float64{0, 0.01}},
		{name: "fast curve at a wall", steps: []motion.Step{arc(0.3, 2.5)}, gain: 1, odometry: true, ahead: wall, secs: [2]float64{2.4, 3}, dist: [2]float64{0, 0.01}},
		{name: "curves with a gap", steps: []motion.Step{arc(0.2, 5)}, gain: 1, odometry: true,
			ahead: func(at time.Duration) float64 {
				if at > 1500*time.Millisecond && at < 3*time.Second {
					return math.Inf(1)
				}
				return 0.10
			}, secs: [2]float64{4.9, 5.6}, dist: [2]float64{0.05, 0.4}},
		{name: "curves with a turn between", steps: []motion.Step{arc(0.2, 2), {Motion: control.Motion{Z: 0.5}, Seconds: 0.5}, arc(0.2, 2)}, gain: 1, odometry: true, ahead: wall, secs: [2]float64{4.4, 5.2}, dist: [2]float64{0, 0.01}},
		{name: "diagonal at a wall", steps: []motion.Step{{Motion: control.Motion{X: 0.1, Y: 0.2}, Seconds: 4, Distance: 0.8}}, gain: 1, odometry: true, ahead: wall, secs: [2]float64{3.9, 4.6}, dist: [2]float64{0, 0.01}},
		{name: "tiny step at a wall", steps: []motion.Step{fwd(0.2, 0.5, 0.02, 0.1)}, gain: 1, odometry: true, ahead: wall, secs: [2]float64{0.4, 0.9}, dist: [2]float64{0, 0.01}},
		// By time the second step would go 0.6 m.
		{name: "second step is a goal", steps: []motion.Step{fwd(0.2, 1, 0.2, 0), fwd(0.3, 2, 0.3, 0)}, gain: 1, odometry: true, ahead: free, secs: [2]float64{2, 6}, dist: [2]float64{0.42, 0.62}},
	} {
		a := newTestApp(t)
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sim := startSim(t, a, tc.gain, tc.odometry, tc.ahead)
			r := a.runRoute(context.Background(), motion.Route{Name: "r", Steps: tc.steps})
			time.Sleep(2 * control.Interval)
			dist, turns := sim.get()
			if r.StoppedBy != tc.stoppedBy || r.Completed != (tc.stoppedBy == "") {
				t.Fatalf("%+v", r)
			}
			// 18 ticks of 0.02 m add up to 0.36000000000000004.
			if r.Seconds < tc.secs[0] || r.Seconds > tc.secs[1] || dist < tc.dist[0] || dist > tc.dist[1]+1e-9 {
				t.Fatalf("took %.2f s, went %.2f m", r.Seconds, dist)
			}
			if tc.check != nil {
				tc.check(t, a, turns)
			}
		})
	}
}

func recordRoute(t *testing.T, a *application, name string, steps ...control.Motion) time.Time {
	t.Helper()
	if err := a.StartRecording(name); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Duration(len(steps)) * time.Second)
	for _, m := range steps {
		a.routes.sample(m, m, motion.Pose{}, now)
		now = now.Add(time.Second)
	}
	return now
}

func due(r motion.Route) bool {
	return time.Since(r.LastRun) >= time.Duration(r.EveryMinutes)*time.Minute
}

func TestRerecordingKeepsLastRun(t *testing.T) {
	for ago, wantDue := range map[time.Duration]bool{5 * time.Minute: false, 2 * time.Hour: true} {
		a := newTestApp(t)
		old := time.Now().Add(-ago)
		if err := a.routes.put(motion.Route{Name: "r", EveryMinutes: 60, LastRun: old, Steps: []motion.Step{{Seconds: 1}}}); err != nil {
			t.Fatal(err)
		}
		recordRoute(t, a, "r", control.Motion{Y: 0.2})
		// What watchPatrols does when the recording refuses the patrol.
		r, _ := a.routes.Get("r")
		r.LastRun = time.Now()
		_ = a.routes.put(r)
		if r, err := a.FinishRecording(false); err != nil || !r.LastRun.Equal(old) || r.EveryMinutes != 60 || due(r) != wantDue {
			t.Fatalf("%v: %+v %v", ago, r, err)
		}
	}
	a := newTestApp(t)
	recordRoute(t, a, "new", control.Motion{Y: 0.2})
	if r, err := a.FinishRecording(false); err != nil || !r.LastRun.IsZero() {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFailedSaveKeepsRecording(t *testing.T) {
	notRecording := func(err error) bool { return err == nil || !strings.Contains(err.Error(), "recording") }

	a := newTestApp(t)
	for i := 0; i < maxRoutes; i++ {
		if err := a.routes.put(motion.Route{Name: fmt.Sprint("r", i), Steps: []motion.Step{{Seconds: 1}}}); err != nil {
			t.Fatal(err)
		}
	}
	if a.routes.fullNote("new") == "" || a.routes.fullNote("r1") != "" {
		t.Fatal("hint about 50 routes")
	}
	recordRoute(t, a, "new", control.Motion{Y: 0.2}, control.Motion{Z: 1})
	r, err := a.FinishRecording(false)
	if err == nil || err.Error() != "at most 50 routes; delete one first" || r.Name != "new" || a.routes.unsavedRoute() != "new" {
		t.Fatalf("%+v %v", r, err)
	}
	if n, _, _ := a.routes.recordingRoute(); n != "" {
		t.Fatal("still recording")
	}
	if err := a.Patrol(context.Background(), "r1"); !notRecording(err) {
		t.Fatal(err)
	}
	a.act.stop()
	a.opWG.Wait()
	recordRoute(t, a, "other", control.Motion{Y: 0.2}) // neither blocked by the unsaved one nor dropping it
	if _, err := a.FinishRecording(true); err != nil || a.routes.unsavedRoute() != "new" {
		t.Fatal(err)
	}
	if _, err := a.FinishRecording(false); err == nil {
		t.Fatal("saved a 51st route")
	}
	if err := a.routes.Delete("r1"); err != nil {
		t.Fatal(err)
	}
	if r, err := a.FinishRecording(false); err != nil || r.Name != "new" || len(r.Steps) != 2 || a.routes.unsavedRoute() != "" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := a.FinishRecording(false); err == nil || err.Error() != "not recording a route" {
		t.Fatal(err)
	}

	// A failed write leaves the route usable, and Save again writes it.
	a = newTestApp(t)
	path, err := routesPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	recordRoute(t, a, "w", control.Motion{Y: 0.2})
	if _, err := a.FinishRecording(false); err == nil || a.routes.unsavedRoute() != "w" {
		t.Fatal("expected a write error", err)
	}
	if _, ok := a.routes.Get("w"); !ok {
		t.Fatal("not listed")
	}
	if err := a.Patrol(context.Background(), "w"); err != nil {
		t.Fatal(err)
	}
	a.act.stop()
	a.opWG.Wait()
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if r, err := a.FinishRecording(false); err != nil || r.LastRun.IsZero() || a.routes.unsavedRoute() != "" {
		t.Fatalf("%+v %v", r, err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"w"`) {
		t.Fatalf("%s %v", data, err)
	}

	// Discard after a failed write brings back the saved route, also when it
	// was recorded again twice, and removes one with a new name.
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"w", "w", "x"} {
		time.Sleep(time.Millisecond) // another Created
		recordRoute(t, a, name, control.Motion{Y: 0.2}, control.Motion{Z: 1})
		if _, err := a.FinishRecording(false); err == nil {
			t.Fatal("expected a write error")
		}
	}
	if _, err := a.routes.Update("w", 60, true); err == nil {
		t.Fatal("expected a write error")
	}
	for _, name := range []string{"w", "x"} {
		if got := a.routes.unsavedRoute(); got != name {
			t.Fatal(got)
		}
		if r, ok := a.routes.Get(name); !ok || len(r.Steps) != 2 {
			t.Fatalf("not usable before Discard: %+v", r)
		}
		if _, err := a.FinishRecording(true); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := a.routes.put(motion.Route{Name: "y", Steps: []motion.Step{{Seconds: 1}}}); err != nil {
		t.Fatal(err)
	}
	saved := &routeStore{} // reads what is on disk
	w, _ := saved.Get("w")
	if _, ok := saved.Get("x"); ok || len(w.Steps) != 1 || w.EveryMinutes != 60 || !w.DockAfter || w.LastRun.IsZero() {
		t.Fatalf("after Discard: x %v, w %+v", ok, w)
	}

	// A save that works drops every unsaved recording it has written.
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"x", "w"} {
		recordRoute(t, a, name, control.Motion{Y: 0.2}, control.Motion{Z: 1})
		if _, err := a.FinishRecording(false); err == nil {
			t.Fatal("expected a write error")
		}
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	recordRoute(t, a, "w", control.Motion{Y: 0.2})
	if _, err := a.FinishRecording(false); err != nil || a.routes.unsavedRoute() != "" {
		t.Fatal(err, a.routes.unsavedRoute())
	}
}

// The callback of a detection needs guard.mu, and closing the subscriber
// waits for the callback: closing must not hold guard.mu.
func TestCloseObjectDetectorDoesNotNeedGuardLock(t *testing.T) {
	a := newTestApp(t)
	a.guard.mu.Lock()
	defer a.guard.mu.Unlock()
	done := make(chan struct{})
	go func() { a.closeObjectDetector(); a.syncObjectDetector(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waits for guard.mu")
	}
}

// deadMaster is a ROS master that refuses everything; it counts requests.
func deadMaster(t *testing.T) (target, *atomic.Int32) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.WriteHeader(500) }))
	t.Cleanup(s.Close)
	return target{Host: s.Listener.Addr().String(), ROS: s.Listener.Addr().String()}, &hits
}

func TestConnectWaitsForTeardown(t *testing.T) {
	setup := func(t *testing.T) *application {
		a := newTestApp(t)
		a.connCtx, a.connCancel = context.WithCancel(a.ctx)
		a.connPhase, a.lostOnce, a.done = connReady, &sync.Once{}, make(chan struct{})
		return a
	}
	closing := func(t *testing.T, a *application) {
		t.Helper()
		if phase, reason, _ := a.connState(); phase != connClosing || reason != "gone" || a.note() != "hint" {
			t.Fatalf("phase %d, %q, %q", phase, reason, a.note())
		}
	}

	t.Run("last Enter wins", func(t *testing.T) {
		a := setup(t)
		done := a.done
		t1, hits1 := deadMaster(t)
		t2, hits2 := deadMaster(t)
		a.lost("gone", "hint")
		closing(t, a)
		a.startConnect(t1)
		a.refuseAddress(errors.New("bad address"))
		if phase, msg, _ := a.connState(); phase != connClosing || msg != "bad address" {
			t.Fatalf("phase %d, %q", phase, msg)
		}
		a.startConnect(t2)
		time.Sleep(100 * time.Millisecond)
		closing(t, a)
		if a.pendingHost() != t2.Host || hits1.Load()+hits2.Load() != 0 {
			t.Fatal("a connection started during the teardown")
		}
		close(done)
		waitFor(t, "second connection ended", func() bool { p, _, _ := a.connState(); return p == connFailed })
		a.connecting.Wait()
		if _, msg, now := a.connState(); hits1.Load() != 0 || hits2.Load() == 0 || now != t2 || !strings.Contains(msg, t2.ROS) || a.pendingHost() != "" {
			t.Fatalf("%d/%d requests, %+v: %s", hits1.Load(), hits2.Load(), now, msg)
		}
	})
	t.Run("nothing pending", func(t *testing.T) {
		a := setup(t)
		done := a.done
		a.lost("gone", "hint")
		closing(t, a)
		close(done)
		a.connecting.Wait()
		if phase, reason, _ := a.connState(); phase != connFailed || reason != "gone" || a.note() != "hint" {
			t.Fatalf("phase %d, %q", phase, reason)
		}
	})
	t.Run("quit", func(t *testing.T) {
		a := setup(t)
		done := a.done
		t1, hits := deadMaster(t)
		a.lost("gone", "hint")
		a.startConnect(t1)
		a.cancel()
		close(done)
		a.connecting.Wait()
		if phase, _, _ := a.connState(); phase != connFailed || hits.Load() != 0 {
			t.Fatalf("phase %d, %d requests", phase, hits.Load())
		}
	})
	t.Run("lost while connecting", func(t *testing.T) {
		a := setup(t)
		done := a.done
		a.ready.Store(false)
		a.lost("gone", "hint")
		if err := a.reportReady(context.Background()); err == nil || a.ready.Load() {
			t.Fatal("reported ready while closing")
		}
		close(done)
		a.connecting.Wait()
	})
}
