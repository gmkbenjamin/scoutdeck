package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/proc"
)

// recorder saves the camera (and robot microphone) to a local MP4 with
// ffmpeg. Frames arrive as JPEGs; audio as AAC/ADTS packets. Both inputs use
// wall-clock timestamps so they stay in sync without a fixed frame rate.
type recorder struct {
	mu       sync.Mutex
	starting bool
	cur      *recording // being made; nil when there is none
	// last is a recording whose ffmpeg exited without being asked to. It is
	// kept until Stop collects its result or a new recording starts.
	last *recording

	// onEnd is told the result of a recording that ended by itself. Set it
	// before the first Start.
	onEnd func(path string, err error)
	// stopGrace replaces defaultStopGrace if it is set (tests).
	stopGrace time.Duration
}

// recording is one run of ffmpeg.
type recording struct {
	video   io.WriteCloser
	audio   io.WriteCloser // nil without sound
	fed     chan struct{}  // closed when nothing more will be written to audio
	path    string
	started time.Time
	frames  int // guarded by recorder.mu
	cancel  context.CancelFunc
	killed  atomic.Bool // we killed ffmpeg: it took too long to finish
	done    chan struct{}
	helpers sync.WaitGroup
	waited  chan struct{} // closed when ffmpeg exits
	first   chan struct{} // closed once ffmpeg has been sent a frame, or never will be
	stderr  strings.Builder
	exitErr error // how ffmpeg exited; read it after waited is closed

	// For a recording that ended by itself: err and endedAt are set before
	// finished is closed.
	finished chan struct{}
	err      error
	endedAt  time.Time
}

var errNotRecording = errors.New("not recording")

// audioInput is ffmpeg's second input, carrying the robot microphone.
type audioInput struct {
	arg   string         // what ffmpeg opens with -i
	w     io.WriteCloser // our end; closing it ends the audio stream
	gone  func()         // tells w that ffmpeg will not read it (any more); may be nil
	extra *os.File       // read end ffmpeg inherits as fd 3, or nil (Windows)
}

// abandon releases the input when ffmpeg is not, or no longer, there to read it.
func (in *audioInput) abandon() {
	if in.gone != nil {
		in.gone()
	}
	_ = in.w.Close()
}

// MaxRecording bounds one local recording.
const MaxRecording = 30 * time.Minute

// Stop gives ffmpeg defaultStopGrace to finish the file, plus
// stopGracePerMinute for every minute recorded: at the end ffmpeg moves the
// index to the front, which rewrites the whole file. backstopMargin has to
// stay above the longest such wait, that of a MaxRecording long file.
const (
	defaultStopGrace   = 15 * time.Second
	stopGracePerMinute = 2 * time.Second
	backstopMargin     = 90 * time.Second
)

// audioGap is how long the microphone may be quiet before the recording gets
// silence instead. ffmpeg holds the video back until there is sound to go
// with it, so without that the picture would freeze. On weak Wi-Fi packets
// are often late rather than lost; up to this long all of them are kept. After
// a shorter pause, packets count as lost once none of those still missing has
// come for this long, not counting further pauses.
const audioGap = 3 * time.Second

const (
	// audioPause is the shortest pause after which feedAudio checks whether
	// packets were lost.
	audioPause = 500 * time.Millisecond
	// audioAgain is the shortest further pause that may hold back more packets
	// while some are still missing.
	audioAgain = 250 * time.Millisecond
	// audioSettle is how long it waits for more late packets once silence has
	// been sent.
	audioSettle = 300 * time.Millisecond
	// audioSlow is how long the packets that come after silence may take to
	// gain another one on real time. If they do not, they are not late, and
	// those still missing count as lost.
	audioSlow = time.Second
	// audioSpare is how long after silence was sent packets may still turn up
	// whose time it has taken.
	audioSpare = time.Minute
)

// maxEarlyAudio is the largest first audio packet Start writes itself. It is
// far below every platform's pipe buffer, so that write cannot block.
const maxEarlyAudio = 4 << 10

// RecordingStatus is the recording section of /v1/status.
type RecordingStatus struct {
	Active  bool    `json:"active"`
	File    string  `json:"file,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	Frames  int     `json:"frames,omitempty"`
	// Error says why the last recording ended by itself, until a stop has
	// reported it or a new recording starts.
	Error string `json:"error,omitempty"`
}

func (r *recorder) status() RecordingStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.cur
	if rec == nil && r.last != nil {
		select {
		case <-r.last.finished:
			if r.last.err != nil {
				return RecordingStatus{Error: r.last.err.Error()}
			}
		default:
			rec = r.last // its result is known in a moment
		}
	}
	if rec == nil {
		return RecordingStatus{}
	}
	return RecordingStatus{Active: true, File: filepath.Base(rec.path), Seconds: time.Since(rec.started).Seconds(), Frames: rec.frames}
}

// justEnded reports whether a recording ended by itself a moment ago and
// nobody has asked for its result yet.
func (r *recorder) justEnded() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil || r.last == nil {
		return false
	}
	select {
	case <-r.last.finished:
		return time.Since(r.last.endedAt) < 2*time.Second
	default:
		return true
	}
}

func videoEncoder() []string {
	if runtime.GOOS == "darwin" {
		return []string{"-c:v", "h264_videotoolbox", "-b:v", "6M", "-allow_sw", "1"}
	}
	return []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "23"}
}

// probeFFmpeg runs ffmpeg over one tiny JPEG with the given input options
// and reports whether it accepted them.
func probeFFmpeg(ctx context.Context, ffmpeg string, inputOpts ...string) error {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		return err
	}
	args := append([]string{"-hide_banner", "-loglevel", "error"}, inputOpts...)
	args = append(args, "-f", "mjpeg", "-i", "pipe:0", "-frames:v", "1", "-f", "null", "-")
	cmd := proc.NoWindow(exec.CommandContext(ctx, ffmpeg, args...))
	cmd.Stdin = &frame
	return cmd.Run()
}

var inputQueue struct {
	mu     sync.Mutex
	byPath map[string]bool
}

// inputQueueSupported reports whether this ffmpeg takes -thread_queue_size
// as an input option. Older releases do, and the recorder uses it to keep
// the two live inputs from stalling each other; newer ones (seen with 9.1)
// accept it for outputs only and refuse to start. The answer is remembered
// per ffmpeg binary, and asked again when that file changes (an upgrade).
func inputQueueSupported(parent context.Context, ffmpeg string) bool {
	key := ffmpeg
	if st, err := os.Stat(ffmpeg); err == nil {
		key = fmt.Sprintf("%s|%d|%d", ffmpeg, st.Size(), st.ModTime().UnixNano())
	}
	inputQueue.mu.Lock()
	ok, seen := inputQueue.byPath[key]
	inputQueue.mu.Unlock()
	if seen {
		return ok
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	err := probeFFmpeg(ctx, ffmpeg, "-thread_queue_size", "8")
	if parent.Err() != nil {
		return false // the caller gave up, so this is not an answer
	}
	// A probe that timed out counts as "no": leaving the option out works
	// with every ffmpeg, and asking again would cost each recording 5 s.
	inputQueue.mu.Lock()
	if inputQueue.byPath == nil {
		inputQueue.byPath = map[string]bool{}
	}
	inputQueue.byPath[key] = err == nil
	inputQueue.mu.Unlock()
	return err == nil
}

// Start begins recording to dir. It returns the file path.
func (r *recorder) Start(parent context.Context, dir string) (string, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("recording needs ffmpeg (%s)", ffmpegInstallHint())
	}
	r.mu.Lock()
	if r.cur != nil {
		defer r.mu.Unlock()
		return "", fmt.Errorf("already recording %s", filepath.Base(r.cur.path))
	}
	if r.starting {
		r.mu.Unlock()
		return "", fmt.Errorf("recording is already starting")
	}
	if f := media.Frame(); len(f.Data) == 0 || time.Since(f.At) > 3*time.Second {
		r.mu.Unlock()
		return "", fmt.Errorf("no live video to record")
	}
	r.starting = true
	r.mu.Unlock()

	path := filepath.Join(dir, "scoutdeck-"+time.Now().Format("2006-01-02-150405")+".mp4")
	// ffmpeg is not tied to parent being cancelled: when the app shuts down
	// its context ends first, and killing ffmpeg then would leave an MP4
	// that cannot be played. Stop ends it properly; the timeout is a backstop.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), MaxRecording+backstopMargin)

	// Wait briefly for microphone packets without holding r.mu (status polls lock r.mu).
	audioCh, unsub := media.SubscribeAudio()
	var firstAudio []byte
	timer := time.NewTimer(1500 * time.Millisecond)
	select {
	case firstAudio = <-audioCh:
	case <-parent.Done():
	case <-timer.C:
	}
	timer.Stop()
	if firstAudio == nil {
		unsub()
	}
	queued := parent.Err() == nil && inputQueueSupported(parent, ffmpeg)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.starting = false
	startedAudio := false
	defer func() {
		if firstAudio != nil && !startedAudio {
			unsub()
		}
	}()
	if parent.Err() != nil {
		cancel()
		return "", parent.Err()
	}

	var audioIn *audioInput
	if firstAudio != nil {
		in, err := newAudioInput()
		if err != nil {
			cancel()
			return "", err
		}
		audioIn = in
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y"}
	if queued {
		args = append(args, "-thread_queue_size", "64")
	}
	args = append(args, "-use_wallclock_as_timestamps", "1", "-f", "mjpeg", "-i", "pipe:0")
	if audioIn != nil {
		if queued {
			args = append(args, "-thread_queue_size", "512")
		}
		args = append(args, "-use_wallclock_as_timestamps", "1", "-f", "aac", "-i", audioIn.arg, "-map", "0:v", "-map", "1:a", "-c:a", "copy")
	}
	args = append(args, videoEncoder()...)
	args = append(args, "-pix_fmt", "yuv420p", "-fps_mode", "vfr", "-movflags", "+faststart", path)
	cmd := proc.NoWindow(exec.CommandContext(ctx, ffmpeg, args...))
	cmd.WaitDelay = 5 * time.Second
	rec := &recording{path: path, cancel: cancel, done: make(chan struct{}), waited: make(chan struct{}), first: make(chan struct{})}
	cmd.Stderr = &rec.stderr
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		if err == nil {
			rec.killed.Store(true)
		}
		return err
	}
	var audioW io.WriteCloser
	if audioIn != nil {
		audioW = audioIn.w
		if audioIn.extra != nil {
			cmd.ExtraFiles = []*os.File{audioIn.extra}
			defer audioIn.extra.Close()
		}
	}
	video, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		if audioIn != nil {
			audioIn.abandon()
		}
		return "", err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		if audioIn != nil {
			audioIn.abandon()
		}
		return "", fmt.Errorf("ffmpeg: %w", err)
	}
	rec.video, rec.started = video, time.Now()
	r.cur, r.last = rec, nil
	if audioW != nil {
		rec.audio, rec.fed = audioW, make(chan struct{})
		startedAudio = true
		// Send the first packet now, so that even a recording stopped at once
		// has sound: ffmpeg gives up on an audio input that ends without any
		// data. A normal packet is well under 1 KiB and fits the pipe's
		// buffer without waiting for ffmpeg; an oversized one could block
		// here, so it is left to the goroutine below.
		early := firstAudio
		if len(early) <= maxEarlyAudio {
			_, _ = audioW.Write(early)
			early = nil
		}
		rec.helpers.Add(1)
		go func() {
			defer rec.helpers.Done()
			defer close(rec.fed)
			defer unsub()
			if early != nil {
				if _, err := audioW.Write(early); err != nil {
					return
				}
			}
			feedAudio(ctx, audioW, firstAudio, audioCh, rec.done)
		}()
	}
	rec.helpers.Add(1)
	go func() {
		defer rec.helpers.Done()
		r.feed(ctx, rec)
	}()
	go func() {
		err := cmd.Wait()
		if audioIn != nil {
			// ffmpeg is gone: release an audio writer still blocked on it.
			audioIn.abandon()
		}
		rec.exitErr = err
		close(rec.waited)
		// Unless a stop is under way, ffmpeg has exited by itself.
		r.mu.Lock()
		alone := r.cur == rec
		if alone {
			rec.finished = make(chan struct{})
			r.cur, r.last = nil, rec
		}
		r.mu.Unlock()
		if !alone {
			return
		}
		rec.err = rec.finish(0)
		rec.endedAt = time.Now()
		close(rec.finished)
		if r.onEnd != nil {
			r.onEnd(rec.path, rec.err)
		}
	}()
	log.Printf("recording to %s", path)
	return path, nil
}

// feedAudio passes microphone packets to ffmpeg until stopped. While none
// arrive for a long time but the camera goes on, it sends silence in the
// format of the first one at the pace of real sound.
//
// Many players place sound by how much of it came before, so its total length
// has to match the time that has passed. After a pause the packets may have
// been lost or only be late, and late ones may come in pieces or slowly. As
// long as no silence was sent they are passed on at once, and silence is added
// when the rest seems to be lost. After silence was sent they are collected
// until those whose time it has taken are here, which are left out.
func feedAudio(ctx context.Context, w io.Writer, first []byte, packets <-chan []byte, done <-chan struct{}) {
	silence, length := silentADTS(first)
	quiet := time.NewTimer(audioGap)
	defer quiet.Stop()
	settle := time.NewTimer(audioSettle)
	settle.Stop()
	defer settle.Stop()
	var next time.Time // when the next silent frame is due; zero while there is sound
	warned := false
	cameraOut := false             // the camera paused too, before any silence was sent
	heard := time.Now()            // up to when the sound is complete, going by how much was sent
	var spare time.Duration        // silence sent for packets that may still come
	var spareAt time.Time          // when the last of it was sent
	behind := false                // sound is missing since a pause, and may be late or lost
	var least time.Duration        // the least that was missing since then
	var leastAt time.Time          // when that was
	var low time.Duration          // the same, whatever later pauses held back
	var atLow time.Duration        // how long sound has come without getting below it
	came := heard                  // when the last packet came
	var late [][]byte              // packets collected after silence
	var lateFor time.Duration      // their length
	var lateFrom, lateAt time.Time // when the first and the last of them came
	var before time.Duration       // lateFor when settle was last started
	var most time.Duration         // the most they were ahead of real sound since lateFrom
	var mostAt time.Time           // when that was

	// fill sends silence in place of missing sound.
	fill := func(missing time.Duration) error {
		if missing < length*3/2 {
			return nil // the next packet is about to arrive
		}
		for ; missing >= length; missing -= length {
			if _, err := w.Write(silence); err != nil {
				return err
			}
			heard, spare = heard.Add(length), spare+length
		}
		spareAt = time.Now()
		return nil
	}
	// stopped reports whether packets came after silence but then stopped again.
	// It is false once they have been held for long.
	stopped := func(now time.Time) bool {
		n := time.Duration(adtsFrames(late[len(late)-1])) * length
		return now.Sub(lateAt) > audioSettle/2+n && now.Sub(lateFrom) < audioGap
	}
	// await starts the wait for packets that may still come after a pause.
	await := func(now time.Time) {
		behind, least, leastAt, came = true, now.Sub(heard), now, now
		low, atLow = least, 0
	}
	// leaveOut drops the oldest collected packet if silence has taken its time.
	leaveOut := func() bool {
		if len(late) == 0 {
			return false
		}
		n := time.Duration(adtsFrames(late[0])) * length
		if spare < n {
			return false
		}
		spare, lateFor, late = spare-n, lateFor-n, late[1:]
		return true
	}
	// send passes on what was collected.
	send := func() error {
		for _, p := range late {
			if _, err := w.Write(p); err != nil {
				return err
			}
		}
		log.Print("recording: the microphone is back")
		settle.Stop()
		quiet.Reset(audioGap)
		heard, next, late, lateFor = heard.Add(lateFor), time.Time{}, nil, 0
		return nil
	}
	// catchUp sends what was collected, so that the sound is complete again.
	catchUp := func() error {
		now := time.Now()
		if err := fill(now.Sub(heard) - lateFor); err != nil {
			return err
		}
		for heard.Add(lateFor).Sub(now) >= length && leaveOut() {
		}
		return send()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			if late != nil {
				_ = catchUp()
			} else if behind {
				_ = fill(time.Since(heard))
			}
			return
		case p := <-packets:
			cameraOut = false
			now := time.Now()
			if silence == nil {
				heard = now
				if _, err := w.Write(p); err != nil {
					return
				}
				silence, length = silentADTS(p)
				quiet.Reset(audioGap)
				continue
			}
			n := time.Duration(adtsFrames(p)) * length
			if !next.IsZero() {
				quiet.Stop()
				if late == nil || stopped(now) {
					if late == nil {
						lateFrom = now
					}
					before = lateFor
					most, mostAt = lateFor+n-now.Sub(lateFrom), now
					settle.Reset(audioSettle)
				}
				late, lateFor, lateAt = append(late, p), lateFor+n, now
				continue
			}
			if now.Sub(spareAt) > audioSpare {
				spare = 0
			}
			if spare >= n && heard.Add(n).Sub(now) > 2*length {
				spare -= n // late after all, but silence has taken its time
				quiet.Reset(audioGap)
				continue
			}
			gap := now.Sub(came)
			came = now
			again := behind && gap > audioAgain
			if again {
				// What this pause held back may still come too.
				least, leastAt = least+gap-n, leastAt.Add(gap)
			} else if !behind && now.Sub(heard) > audioPause {
				await(now)
			}
			heard = heard.Add(n)
			if behind {
				missing := now.Sub(heard)
				if missing <= low-length {
					low, atLow = missing, 0
				} else if !again && missing < low+length {
					atLow += gap
				}
				switch {
				case missing < length*3/2:
					behind = false // only late, and all here
				case missing <= least-length:
					least, leastAt = missing, now
				case now.Sub(leastAt) > audioGap || atLow > audioGap:
					if fill(missing) != nil {
						return
					}
					behind = false
				}
			}
			if !behind && spare == 0 {
				heard = now
			}
			if _, err := w.Write(p); err != nil {
				return
			}
			quiet.Reset(audioGap)
		case now := <-settle.C:
			if ahead := lateFor - now.Sub(lateFrom); ahead >= most+length {
				most, mostAt = ahead, now
			}
			if stopped(now) && now.Sub(heard)-lateFor >= length*3/2 {
				// They stopped again before all were here: on with the silence.
				before, next = lateFor, now
				settle.Reset(audioSettle)
				quiet.Reset(0)
				continue
			}
			if now.Sub(heard)+spare-lateFor >= length*3/2 && now.Sub(mostAt) < audioSlow {
				// Not all are here, and the others may still come.
				if before == 0 || lateFor < spare || !mostAt.Equal(now) {
					// A silent frame now and then, or the picture would freeze.
					if _, err := w.Write(silence); err != nil {
						return
					}
					heard, spare, spareAt = heard.Add(length), spare+length, now
					before = lateFor
					settle.Reset(audioSettle)
					continue
				}
				// Faster than real sound, so they are late, and all whose time
				// silence has taken are here. The rest can go on as it comes.
				for leaveOut() {
				}
				if send() != nil {
					return
				}
				await(now)
				continue
			}
			if catchUp() != nil {
				return
			}
		case now := <-quiet.C:
			if silence == nil {
				if !warned {
					log.Print("recording: no sound from the microphone, and its format is unknown")
				}
				warned = true
				continue
			}
			if now.Sub(media.Frame().At) > audioPause {
				// The camera is quiet too. ffmpeg waits for both, and silence
				// sent now would all be read in one go when they return.
				cameraOut = next.IsZero()
				quiet.Reset(length)
				continue
			}
			if cameraOut {
				// The camera is back first: the sound is probably on its way.
				cameraOut = false
				quiet.Reset(audioGap)
				continue
			}
			if next.IsZero() {
				log.Print("recording: no sound from the microphone, recording silence until it returns")
				next, behind = now, false
			}
			if _, err := w.Write(silence); err != nil {
				return
			}
			heard, spare, spareAt = heard.Add(length), spare+length, now
			next = next.Add(length)
			if now = time.Now(); next.Before(now) {
				next = now
			}
			quiet.Reset(next.Sub(now))
		}
	}
}

// feed writes each new camera frame to ffmpeg until stopped, starting with
// the one Start saw. It closes rec.first after the first frame is written, or
// when it ends without writing one.
func (r *recorder) feed(ctx context.Context, rec *recording) {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	var last time.Time
	limit := time.NewTimer(MaxRecording)
	defer limit.Stop()
	var firstOnce sync.Once
	sent := func() { firstOnce.Do(func() { close(rec.first) }) }
	defer sent()
	for {
		if f := media.Frame(); !f.At.Equal(last) && len(f.Data) != 0 {
			last = f.At
			if _, err := rec.video.Write(f.Data); err != nil {
				return
			}
			r.mu.Lock()
			rec.frames++
			r.mu.Unlock()
			sent()
		}
		select {
		case <-ctx.Done():
			return
		case <-rec.done:
			return
		case <-limit.C:
			go func() {
				if r.take(rec) {
					_ = rec.finish(r.stopLimit(rec))
				}
			}()
			return
		case <-t.C:
		}
	}
}

// take makes the caller the one that finishes rec. It is false if somebody
// else does so already.
func (r *recorder) take(rec *recording) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != rec {
		return false
	}
	r.cur = nil
	return true
}

func (r *recorder) grace() time.Duration {
	if r.stopGrace > 0 {
		return r.stopGrace
	}
	return defaultStopGrace
}

// stopLimit is how long ffmpeg may take to finish rec.
func (r *recorder) stopLimit(rec *recording) time.Duration {
	return r.grace() + time.Duration(time.Since(rec.started).Minutes()*float64(stopGracePerMinute))
}

// Stop finishes the file and returns its path. If the recording ended by
// itself since the last Start, it returns the result of that, once.
func (r *recorder) Stop() (string, error) {
	return r.stop(r.stopLimit)
}

// stopForExit is Stop with a fixed limit however long the recording is, so
// that a slow disk does not hold up quitting.
func (r *recorder) stopForExit() (string, error) {
	return r.stop(func(*recording) time.Duration { return r.grace() })
}

func (r *recorder) stop(limit func(*recording) time.Duration) (string, error) {
	r.mu.Lock()
	rec, last := r.cur, r.last
	r.cur = nil
	r.mu.Unlock()
	if rec != nil {
		return rec.path, rec.finish(limit(rec))
	}
	if last == nil {
		return "", errNotRecording
	}
	<-last.finished
	r.mu.Lock()
	if r.last == last {
		r.last = nil
	}
	r.mu.Unlock()
	return last.path, last.err
}

// finish ends the inputs, waits up to limit for ffmpeg to complete the file
// and reports whether that worked. Only one caller may finish a recording.
func (rec *recording) finish(limit time.Duration) error {
	// A recording stopped the instant it started has no frame yet, and ffmpeg
	// fails on a video input that ends empty: give the first frame a moment.
	select {
	case <-rec.first:
	case <-rec.waited:
	case <-time.After(2 * time.Second):
	}
	close(rec.done)
	_ = rec.video.Close()
	// Closing the audio end can wait for ffmpeg (Windows gives it time to
	// open the pipe), so it must not hold up the kill timer below. Once
	// ffmpeg has exited the close returns at once.
	audioClosed := make(chan struct{})
	go func() {
		defer close(audioClosed)
		if rec.audio != nil {
			// Packets that feedAudio still holds belong in the file.
			select {
			case <-rec.fed:
			case <-time.After(time.Second):
			}
			_ = rec.audio.Close()
		}
	}()
	select {
	case <-rec.waited:
	case <-time.After(limit):
		rec.cancel()
		<-rec.waited
	}
	rec.cancel()
	<-audioClosed
	rec.helpers.Wait()
	if err := rec.result(); err != nil {
		log.Print(err)
		return err
	}
	log.Printf("recording saved: %s", rec.path)
	return nil
}

// result reports whether ffmpeg, which has exited, left a usable file.
func (rec *recording) result() error {
	err, text := rec.exitErr, strings.TrimSpace(rec.stderr.String())
	if err == nil {
		if st, statErr := os.Stat(rec.path); statErr != nil || st.Size() == 0 {
			return fmt.Errorf("recording produced no file")
		}
		return nil
	}
	// After a signal the exit status says nothing about the file: on Ctrl-C
	// ffmpeg completes it and exits with 255, which it also does when it could
	// not write at all. -1 stands for a signal that ended ffmpeg.
	killed := rec.killed.Load()
	var exit *exec.ExitError
	if killed || errors.As(err, &exit) && (exit.ExitCode() == 255 || exit.ExitCode() == -1) {
		if mp4Finished(rec.path) {
			log.Printf("ffmpeg ended with %v after completing the recording %s", err, text)
			return nil
		}
	}
	if killed {
		if text != "" {
			text = ": " + text
		}
		return fmt.Errorf("recording failed: ffmpeg was stopped before the file was finished: %s%s", rec.path, text)
	}
	return fmt.Errorf("recording failed: %v %s", err, text)
}

// toggleRecording starts or stops a local recording from the window.
func (a *application) toggleRecording() {
	go func() {
		// Whoever presses stop just as a recording fails wants its result, not
		// a new recording.
		if a.rec.status().Active || a.rec.justEnded() {
			path, err := a.rec.Stop()
			if err != nil {
				a.notices.add(err.Error(), noticeBad)
				return
			}
			a.notices.add("Recording saved: "+path, noticeGood)
			return
		}
		path, err := a.rec.Start(a.ctx, mediaDir())
		if err != nil {
			a.notices.add(err.Error(), noticeBad)
			return
		}
		a.notices.add("Recording to "+filepath.Base(path)+" - press R to stop", noticeInfo)
	}()
}
