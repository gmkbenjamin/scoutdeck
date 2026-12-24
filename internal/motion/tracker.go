package motion

import (
	"math"
	"sync"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/control"
)

// Point is a position in metres in the tracker's world frame. The frame's
// origin is where tracking started or was last reset (the dock, after a
// verified docking), with +X ahead of the robot at that moment and +Y to its left.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Pose is the dead-reckoned position and heading (radians, CCW positive).
type Pose struct {
	X        float64   `json:"x"`
	Y        float64   `json:"y"`
	Yaw      float64   `json:"yaw"`
	Odometer float64   `json:"odometer_m"` // total distance travelled since reset
	Turned   float64   `json:"turned_rad"` // total signed rotation since reset (unwrapped)
	Source   string    `json:"source"`     // "odometry" or "commanded"
	At       time.Time `json:"at"`
}

// bodyVel is a body-frame velocity in standard forward/left coordinates (m/s).
type bodyVel struct {
	X float64 // forward (+) / back (-)
	Y float64 // left (+) / right (-)
}

// Tracker integrates the gyro for heading and wheel odometry (or, until
// odometry has proved itself, the commanded velocity) for translation.
type Tracker struct {
	mu sync.Mutex

	// pose is the travel pose: it runs on from the first sample and is never
	// reset, so moves and recordings measured against it survive a new map
	// origin. The poses below are places in the same frame.
	pose      Pose
	origin    Pose      // the map origin
	originAt  time.Time // when the origin was set
	dock      Pose      // the docked position, if dockKnown
	dockKnown bool
	docked    Pose // where the last docking was verified, if hasDocked
	hasDocked bool

	trail     []Point // in the map frame
	gyroAt    time.Time
	bias      float64 // gyro z bias, learned while stationary
	biasN     int
	still     time.Time // when commanded motion last became zero
	moving    bool
	away      bool      // the command in force can take the robot off the charger
	awayAt    time.Time // when such a command was last in force
	cmd       bodyVel
	cmdAt     time.Time
	odom      bodyVel // latest body-frame velocity from odometry
	odomAt    time.Time
	odomValid bool // odometry has reported motion while commanded to move
	transAt   time.Time
	external  bool // the firmware is driving (docking): treat as moving
}

// External marks whether the firmware is moving the robot itself, so slow
// rotations are tracked rather than mistaken for gyro bias or noise.
func (t *Tracker) External(on bool) {
	t.mu.Lock()
	t.external = on
	t.mu.Unlock()
}

const (
	trailStep  = 0.05 // metres between trail points
	trailMax   = 4000
	gyroMaxGap = 100 * time.Millisecond
	odomFresh  = 400 * time.Millisecond
)

// Reset moves the map origin to the current position and clears the trail.
// The travel pose and the known dock position stay as they are.
func (t *Tracker) Reset(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setOrigin(t.pose, now)
}

// setOrigin moves the map origin to a travel pose. Callers hold t.mu.
func (t *Tracker) setOrigin(p Pose, now time.Time) {
	if !t.pose.plausible() {
		// Every place measured in this frame is lost: start a new one.
		t.pose = Pose{Source: t.pose.Source}
		p, t.dockKnown, t.hasDocked = t.pose, false, false
	}
	t.origin, t.originAt = p, now
	t.pose.At = now
	t.trail = []Point{{}}
}

// Docked notes that the robot is standing on the dock right now. It takes
// effect with ResetToDocked. The firmware drove it there, so a command left
// over from before must not move the estimate any further.
func (t *Tracker) Docked(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.integrate(now)
	if t.moving {
		t.command(control.Motion{}, now)
	}
	t.docked, t.hasDocked = t.pose, true
}

// ResetToDocked makes the position noted by Docked (or, without one, the
// current position) both the dock and the map origin. The robot may already
// have driven on from there.
func (t *Tracker) ResetToDocked(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pose
	if t.hasDocked {
		p, t.hasDocked = t.docked, false
	}
	t.setOrigin(p, now)
	t.dock, t.dockKnown = t.origin, true
}

// DockAtOrigin records that the map origin is the docked position.
func (t *Tracker) DockAtOrigin() {
	t.mu.Lock()
	t.dock, t.dockKnown = t.origin, true
	t.mu.Unlock()
}

// ForgetDock marks the dock's position as unknown.
func (t *Tracker) ForgetDock() {
	t.mu.Lock()
	t.dockKnown = false
	t.mu.Unlock()
}

// FromDock returns the current estimate relative to the docked position,
// wherever the map origin is. ok is false if that position is unknown.
func (t *Tracker) FromDock() (p Pose, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pose.from(t.dock), t.dockKnown
}

// DockOnMap returns the docked position in the map frame, if it is known.
func (t *Tracker) DockOnMap() (p Point, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := t.dock.from(t.origin)
	return Point{d.X, d.Y}, t.dockKnown
}

// OriginAtDock reports whether the map origin is the docked position.
func (t *Tracker) OriginAtDock() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dockKnown && t.origin.from(t.dock).AtOrigin()
}

// OriginAt returns when the map origin was last set.
func (t *Tracker) OriginAt() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.originAt
}

// StillSince reports whether no motion is commanded and since when; the time
// is zero if the robot has not been driven at all.
func (t *Tracker) StillSince() (since time.Time, still bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.still, !t.moving
}

// AwayAt returns when a command that can take the robot off the charger was
// last in force: any but backing up, which presses it into the contacts.
func (t *Tracker) AwayAt() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.awayAt
}

// Command records the velocity sent to the robot.
// Scout's Motion maps Y to forward/back and X to strafe right/left.
func (t *Tracker) Command(m control.Motion, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.integrate(now)
	t.command(m, now)
}

// command switches to a new commanded velocity. Callers hold t.mu.
func (t *Tracker) command(m control.Motion, now time.Time) {
	moving := m != (control.Motion{})
	if !moving && t.moving {
		t.still = now
	}
	if t.away {
		t.awayAt = now
	}
	t.away = moving && !backsUp(m)
	t.moving, t.cmd, t.cmdAt = moving, bodyVel{X: m.Y, Y: -m.X}, now
}

// backsUp reports whether m drives back with no more than small corrections: a
// stick held a little askew, or the heading hold of a Mover, which steers up to
// 0.6 rad/s at any speed from MinSpeed. Turning or strafing with only a trace
// of reverse is not backing up.
func backsUp(m control.Motion) bool {
	turn := 0.6
	if -m.Y < MinSpeed {
		turn = -5 * m.Y
	}
	return m.Y < 0 && math.Abs(m.X) <= -m.Y/2 && math.Abs(m.Z) <= turn
}

// Gyro integrates one IMU angular-velocity sample (rad/s about +Z).
func (t *Tracker) Gyro(z float64, now time.Time) {
	if math.IsNaN(z) || math.IsInf(z, 0) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Learn the bias while the robot has been still for a moment.
	if !t.moving && !t.external && (t.still.IsZero() || now.Sub(t.still) > 700*time.Millisecond) {
		if math.Abs(z) < 0.05 {
			t.biasN = min(t.biasN+1, 2000)
			t.bias += (z - t.bias) / float64(t.biasN)
		}
	}
	if !t.gyroAt.IsZero() {
		dt := now.Sub(t.gyroAt)
		if dt > 0 && dt <= gyroMaxGap {
			w := z - t.bias
			// Ignore noise while the robot is not being driven.
			if !t.moving && !t.external && math.Abs(w) < 0.02 {
				w = 0
			}
			d := w * dt.Seconds()
			t.integrate(now)
			t.pose.Yaw = wrap(t.pose.Yaw + d)
			t.pose.Turned += d
		}
	}
	t.gyroAt = now
}

// Odometry records the body-frame velocity reported by the wheel odometry.
func (t *Tracker) Odometry(vx, vy float64, now time.Time) {
	if math.IsNaN(vx) || math.IsInf(vx, 0) || math.IsNaN(vy) || math.IsInf(vy, 0) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.integrate(now)
	t.odom, t.odomAt = bodyVel{X: vx, Y: vy}, now
	if t.moving && (math.Abs(vx) > 0.01 || math.Abs(vy) > 0.01) {
		t.odomValid = true
	}
}

// integrate advances the position to now using the current velocity source.
// Callers hold t.mu.
func (t *Tracker) integrate(now time.Time) {
	if t.transAt.IsZero() {
		t.transAt = now
		if len(t.trail) == 0 {
			t.trail = []Point{{}}
		}
		return
	}
	dt := now.Sub(t.transAt).Seconds()
	t.transAt = now
	if dt <= 0 || dt > 0.5 {
		return
	}
	v := t.cmd
	t.pose.Source = "commanded"
	if t.odomValid && now.Sub(t.odomAt) < odomFresh {
		v, t.pose.Source = t.odom, "odometry"
	} else if !t.moving {
		v = bodyVel{}
	}
	if v.X == 0 && v.Y == 0 {
		return
	}
	c, s := math.Cos(t.pose.Yaw), math.Sin(t.pose.Yaw)
	dx, dy := (v.X*c-v.Y*s)*dt, (v.X*s+v.Y*c)*dt
	t.pose.X += dx
	t.pose.Y += dy
	t.pose.Odometer += math.Hypot(dx, dy)
	t.pose.At = now
	last, p := t.trail[len(t.trail)-1], t.pose.from(t.origin)
	if math.Hypot(p.X-last.X, p.Y-last.Y) >= trailStep {
		t.trail = append(t.trail, Point{p.X, p.Y})
		if len(t.trail) > trailMax {
			t.trail = append([]Point(nil), t.trail[len(t.trail)-trailMax/2:]...)
		}
	}
}

// Pose returns the current estimate on the map: since the map origin.
func (t *Tracker) Pose() Pose {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pose.from(t.origin)
}

// Travel returns the current estimate in a frame that no reset touches. Use
// it to measure progress, and Pose for positions on the map.
func (t *Tracker) Travel() Pose {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pose
}

// from returns p as seen from o, both in the same frame.
func (p Pose) from(o Pose) Pose {
	r := Pose{Yaw: wrap(p.Yaw - o.Yaw), Odometer: p.Odometer - o.Odometer, Turned: p.Turned - o.Turned, Source: p.Source, At: p.At}
	if dx, dy := p.X-o.X, p.Y-o.Y; dx != 0 || dy != 0 {
		c, s := math.Cos(o.Yaw), math.Sin(o.Yaw)
		r.X, r.Y = dx*c+dy*s, dy*c-dx*s
	}
	return r
}

// plausible reports whether a real drive can have led to p. NaN, infinity and
// values so large that a robot's steps are lost in rounding come from bad
// sensor data.
func (p Pose) plausible() bool {
	for _, v := range [...]float64{p.X, p.Y, p.Yaw, p.Odometer, p.Turned} {
		if !(math.Abs(v) < 1e9) { // also true for NaN
			return false
		}
	}
	return true
}

// AtOrigin reports whether p is the origin of its frame, within the error of
// a robot that was put back in the same place (5 cm, 0.1 rad).
func (p Pose) AtOrigin() bool {
	return math.Hypot(p.X, p.Y) <= 0.05 && math.Abs(p.Yaw) <= 0.1
}

// Trail returns a copy of the breadcrumb trail, oldest first.
func (t *Tracker) Trail() []Point {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Point(nil), t.trail...)
}

// OdometryValid reports whether wheel odometry has been seen tracking motion.
func (t *Tracker) OdometryValid() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.odomValid
}

func wrap(a float64) float64 {
	for a > math.Pi {
		a -= 2 * math.Pi
	}
	for a <= -math.Pi {
		a += 2 * math.Pi
	}
	return a
}
