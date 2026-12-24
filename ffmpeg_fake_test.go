package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFFmpegEnv makes the test binary act as ffmpeg instead of running
// tests, when it is also started under the name ffmpeg. Its value picks the
// behaviour, one of the constants below.
const fakeFFmpegEnv = "SCOUTDECK_TEST_FAKE_FFMPEG"

const (
	fakePlain        = "plain"
	fakeNoInputQueue = "no-input-queue" // refuse -thread_queue_size, like ffmpeg 9
	fakeLateFile     = "late-file"      // write the output only at the end, like an MP4

	// These stop reading after three test frames.
	fakeDiskFull   = "disk-full"   // fail
	fakeEndsEarly  = "ends-early"  // succeed with a file
	fakeKillsSelf  = "kills-self"  // die from a signal, leaving a file without an index
	fakeNoPermit   = "no-permit"   // exit 255 without a file
	fakeInterrupts = "interrupted" // exit 255 with a complete MP4, as after Ctrl-C

	fakeNeverEnds = "never-ends" // keep running after the input has ended
)

func TestMain(m *testing.M) {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if mode := os.Getenv(fakeFFmpegEnv); mode != "" && name == "ffmpeg" {
		os.Exit(fakeFFmpeg(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeFFmpeg stands in for ffmpeg: it copies the video input (stdin) to the
// output file (the last argument) and the audio input, when there is one, to
// <output>.audio. It reads the audio the way ffmpeg would: from the inherited
// descriptor for "pipe:3", otherwise by opening the path (a named pipe on
// Windows), and like ffmpeg only after the first video data has arrived.
func fakeFFmpeg(mode string, args []string) int {
	if len(args) == 0 {
		return 2
	}
	if mode == fakeNoInputQueue && slices.Contains(args, "-thread_queue_size") {
		fmt.Fprintln(os.Stderr, "Option thread_queue_size cannot be applied to input url")
		return 234
	}
	out := args[len(args)-1]
	var inputs []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-i" {
			inputs = append(inputs, args[i+1])
		}
	}
	// ffmpeg opens its inputs in order and reads the start of each first.
	first := make([]byte, 1)
	n, _ := os.Stdin.Read(first)
	stdin := io.MultiReader(bytes.NewReader(first[:n]), os.Stdin)
	var wg sync.WaitGroup
	if len(inputs) > 1 {
		audio := os.NewFile(3, "audio")
		if inputs[1] != "pipe:3" {
			f, err := os.Open(inputs[1])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			audio = f
		}
		side, err := os.Create(out + ".audio")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(side, audio)
			_ = side.Close()
		}()
	}
	if out == "-" { // "-f null -": the capability probe, no file wanted
		_, _ = io.Copy(io.Discard, stdin)
		return 0
	}
	switch mode {
	case fakeDiskFull, fakeEndsEarly, fakeKillsSelf, fakeNoPermit, fakeInterrupts:
		_, _ = io.CopyN(io.Discard, stdin, int64(3*len(testFrame)))
		file, code := "", 0
		switch mode {
		case fakeDiskFull:
			fmt.Fprintln(os.Stderr, "No space left on device")
			code = 1
		case fakeEndsEarly:
			file = "video"
		case fakeKillsSelf:
			file = "\x00\x00\x00\x00mdat no index"
		case fakeNoPermit:
			fmt.Fprintln(os.Stderr, "Operation not permitted")
			code = 255
		case fakeInterrupts:
			file = "\x00\x00\x00\x0cftypisom\x00\x00\x00\x08moov\x00\x00\x00\x09mdatx"
			code = 255
		}
		if file != "" {
			if err := os.WriteFile(out, []byte(file), 0o600); err != nil {
				return 3
			}
		}
		if mode == fakeKillsSelf {
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				_ = p.Kill()
			}
			time.Sleep(time.Minute)
		}
		return code
	case fakeNeverEnds:
		_, _ = io.Copy(io.Discard, stdin)
		time.Sleep(time.Minute)
		return 0
	}
	if mode == fakeLateFile {
		var all bytes.Buffer
		_, _ = io.Copy(&all, stdin)
		wg.Wait()
		if err := os.WriteFile(out, all.Bytes(), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	video, err := os.Create(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = io.Copy(video, stdin)
	_ = video.Close()
	wg.Wait()
	return 0
}

// installFakeFFmpeg puts the test binary first on PATH under the name ffmpeg
// and returns the path the recorder will find it at.
func installFakeFFmpeg(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "ffmpeg")
	if runtime.GOOS == "windows" {
		// Windows has no unprivileged symlinks; copy the binary instead.
		dst += ".exe"
		src, err := os.Open(exe)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, src); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Symlink(exe, dst); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeFFmpegEnv, mode)
	t.Setenv("PATH", filepath.Dir(dst)+string(os.PathListSeparator)+os.Getenv("PATH"))
	found, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// testFrame stands in for a JPEG.
const testFrame = "jpeg-frame"

// feedTestMedia publishes camera frames and microphone packets until the
// returned function is called.
func feedTestMedia(t *testing.T, audioPacket []byte) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	media.PutFrame([]byte(testFrame))
	go func() {
		defer close(done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				media.PutFrame([]byte(testFrame))
				media.Audio(audioPacket)
			}
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
			media.PutFrame(nil)
		})
	}
	t.Cleanup(stop)
	return stop
}

// waitForFrames waits until the recorder has passed n frames to ffmpeg.
func waitForFrames(t *testing.T, rec *recorder, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for rec.status().Frames < n {
		if time.Now().After(deadline) {
			_, _ = rec.Stop()
			t.Fatalf("recorder wrote %d frames, want %d", rec.status().Frames, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRecorderLeavesOutInputQueueOptionWhenRefused(t *testing.T) {
	plain := installFakeFFmpeg(t, fakePlain)
	if !inputQueueSupported(context.Background(), plain) {
		t.Fatal("an ffmpeg that takes -thread_queue_size was reported as refusing it")
	}
	strict := installFakeFFmpeg(t, fakeNoInputQueue)
	if inputQueueSupported(context.Background(), strict) {
		t.Fatal("an ffmpeg that refuses -thread_queue_size was reported as taking it")
	}
	feedTestMedia(t, []byte{0xff, 0xf1, 0x00})
	var rec recorder
	if _, err := rec.Start(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForFrames(t, &rec, 2)
	// The fake exits with an error if the option reached it after all.
	if _, err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// Quitting cancels the app context before the recording is stopped; the
// recording must still be finished properly rather than killed.
func TestRecorderOutlivesCancelledParentUntilStop(t *testing.T) {
	installFakeFFmpeg(t, fakeLateFile)
	feedTestMedia(t, []byte{0xff, 0xf1, 0x00})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var rec recorder
	path, err := rec.Start(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForFrames(t, &rec, 2)
	cancel()
	time.Sleep(200 * time.Millisecond)
	if _, err := rec.Stop(); err != nil {
		t.Fatalf("Stop after the parent was cancelled: %v", err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() == 0 {
		t.Fatalf("recording was not finished: %v", err)
	}
}

// An oversized first microphone packet must not make Start wait for ffmpeg
// while it holds the recorder's lock.
func TestRecorderStartDoesNotBlockOnHugeFirstAudioPacket(t *testing.T) {
	installFakeFFmpeg(t, fakePlain)
	feedTestMedia(t, make([]byte, 300<<10))
	var rec recorder
	started := make(chan error, 1)
	go func() {
		_, err := rec.Start(context.Background(), t.TempDir())
		started <- err
	}()
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Start is stuck on the first audio packet")
	}
	waitForFrames(t, &rec, 2)
	if _, err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// ffmpeg fails on a video input that ends without a frame, so stopping the
// instant a recording has started must still hand it one.
func TestRecorderStoppedAtOnceStillHasAFrame(t *testing.T) {
	installFakeFFmpeg(t, fakePlain)
	feedTestMedia(t, []byte{0xff, 0xf1, 0x00})
	for i := 0; i < 3; i++ {
		var rec recorder
		path, err := rec.Start(context.Background(), t.TempDir())
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := rec.Stop(); err != nil {
			t.Fatalf("Stop right after Start: %v", err)
		}
		if st, err := os.Stat(path); err != nil || st.Size() == 0 {
			t.Fatalf("recording has no video: %v", err)
		}
	}
}

// startTestRecording records with a fake ffmpeg of the given mode. ended
// receives what the recorder reports about a recording that ended by itself.
func startTestRecording(t *testing.T, mode string) (rec *recorder, path string, ended chan error) {
	t.Helper()
	installFakeFFmpeg(t, mode)
	feedTestMedia(t, []byte{0xff, 0xf1, 0x00})
	ended = make(chan error, 8)
	rec = &recorder{onEnd: func(_ string, err error) { ended <- err }}
	path, err := rec.Start(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return rec, path, ended
}

func waitForEnd(t *testing.T, ended chan error) error {
	t.Helper()
	select {
	case err := <-ended:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the recorder did not report that ffmpeg had ended")
		return nil
	}
}

func TestRecordingThatEndsByItself(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{fakeDiskFull, "recording failed: exit status 1 No space left on device"},
		{fakeNoPermit, "recording failed: exit status 255 Operation not permitted"},
		{fakeKillsSelf, "recording failed: "},
		{fakeEndsEarly, ""},
		{fakeInterrupts, ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rec, path, ended := startTestRecording(t, tc.mode)
			check := func(what string, err error) {
				t.Helper()
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
					t.Fatalf("%s: got %v, want %q", what, err, tc.want)
				}
			}
			check("onEnd", waitForEnd(t, ended))
			st := rec.status()
			if st.Active || (st.Error != "") != (tc.want != "") || !strings.HasPrefix(st.Error, tc.want) {
				t.Fatalf("status after the end: %+v", st)
			}
			if !rec.justEnded() {
				t.Fatal("justEnded = false right after the end")
			}
			got, err := rec.Stop()
			check("Stop", err)
			if got != path {
				t.Fatalf("Stop returned %q, want %q", got, path)
			}
			if _, err := rec.Stop(); err != errNotRecording {
				t.Fatalf("second Stop: %v", err)
			}
			if st := rec.status(); st != (RecordingStatus{}) || rec.justEnded() {
				t.Fatalf("status after Stop: %+v", st)
			}
			if len(ended) != 0 {
				t.Fatal("the end was reported twice")
			}
		})
	}
}

// A new recording starts without a stop, forgets the old result and is not
// ended by the old one.
func TestRecordingRestartsAfterFailure(t *testing.T) {
	rec, _, ended := startTestRecording(t, fakeDiskFull)
	waitForEnd(t, ended)
	installFakeFFmpeg(t, fakePlain)
	path, err := rec.Start(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Start after a failure: %v", err)
	}
	waitForFrames(t, rec, 5)
	if st := rec.status(); !st.Active || st.Error != "" {
		t.Fatalf("status of the new recording: %+v", st)
	}
	if got, err := rec.Stop(); err != nil || got != path {
		t.Fatalf("Stop: %q, %v", got, err)
	}
}

// Whenever Stop comes, around the moment ffmpeg fails, it gets the reason.
func TestStopAsRecordingFails(t *testing.T) {
	for i := 0; i < 6; i++ {
		rec, _, _ := startTestRecording(t, fakeDiskFull)
		for deadline := time.Now().Add(20 * time.Second); rec.status().Frames < 3 && rec.status().Active && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(time.Duration(2*i) * time.Millisecond)
		if _, err := rec.Stop(); err == nil || !strings.Contains(err.Error(), "No space left on device") {
			t.Fatalf("Stop %d: %v", i, err)
		}
	}
}

func TestStopReportsFFmpegThatNeverFinishes(t *testing.T) {
	rec, path, ended := startTestRecording(t, fakeNeverEnds)
	rec.stopGrace = 300 * time.Millisecond
	waitForFrames(t, rec, 2)
	want := "recording failed: ffmpeg was stopped before the file was finished: " + path
	if _, err := rec.Stop(); err == nil || err.Error() != want {
		t.Fatalf("Stop: %v, want %s", err, want)
	}
	if len(ended) != 0 {
		t.Fatal("a stopped recording was reported as ended by itself")
	}
}

func TestRecorderStopLimit(t *testing.T) {
	var rec recorder
	longest := rec.stopLimit(&recording{started: time.Now().Add(-MaxRecording)}).Round(time.Second)
	if longest != 75*time.Second {
		t.Fatalf("limit after %v is %v", MaxRecording, longest)
	}
	if longest >= backstopMargin {
		t.Fatalf("ffmpeg is killed %v after the end, before the limit of %v", backstopMargin, longest)
	}
}

// When the microphone goes quiet, ffmpeg gets silence instead, and the real
// packets again when they return.
func TestRecorderFillsMicrophoneGap(t *testing.T) {
	installFakeFFmpeg(t, fakePlain)
	real := []byte{0xff, 0xf1, 0x60, 0x40, 0x01, 0x5f, 0xfc, 'r', 'e', 'a'} // LC, 16 kHz, mono
	silence, length := silentADTS(real)
	if length != 64*time.Millisecond {
		t.Fatalf("a frame at 16 kHz lasts %v", length)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			media.PutFrame([]byte(testFrame))
			time.Sleep(10 * time.Millisecond)
		}
		media.PutFrame(nil)
	}()
	defer func() { cancel(); <-done }()
	media.PutFrame([]byte(testFrame))
	var rec recorder
	go func() {
		// Send the first packet once Start listens.
		for !rec.status().Active && ctx.Err() == nil {
			media.Audio(real)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	path, err := rec.Start(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(audioGap + time.Second)
	media.Audio(real)
	time.Sleep(200 * time.Millisecond)
	if _, err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	sound, err := os.ReadFile(path + ".audio")
	if err != nil {
		t.Fatal(err)
	}
	// The silence lasts as long as the gap, give or take the start and the end.
	if n, want := bytes.Count(sound, silence), int((audioGap+time.Second)/length); n < want-3 || n > want+10 {
		t.Fatalf("%d silent frames in a gap of %v, want about %d", n, audioGap+time.Second, want)
	}
	if !bytes.HasPrefix(sound, real) || !bytes.HasSuffix(sound, append(silence, real...)) {
		t.Fatal("the real packets are not around the silence")
	}
}

// timedBuffer notes the longest time between two writes since the first silence.
type timedBuffer struct {
	bytes.Buffer
	silence []byte
	last    time.Time
	longest time.Duration
}

func (b *timedBuffer) Write(p []byte) (int, error) {
	if !b.last.IsZero() || bytes.Equal(p, b.silence) {
		now := time.Now()
		if !b.last.IsZero() {
			b.longest = max(b.longest, now.Sub(b.last))
		}
		b.last = now
	}
	return b.Buffer.Write(p)
}

// Packets that arrive faster than real sound after a pause were only late, also
// when they come in pieces or slowly, or after another pause. All are kept if
// no silence was sent meanwhile; otherwise it has taken the place of some.
// Either way there is as much sound as time has passed, and once silence was
// sent there is always something for ffmpeg, or the picture would freeze.
func TestFeedAudioKeepsTime(t *testing.T) {
	packet := func(n int) []byte {
		return []byte{0xff, 0xf1, 0x60, 0x40, 0x01, 0x5f, 0xfc, 'p', byte(n >> 8), byte(n)}
	}
	silence, length := silentADTS(packet(0))
	stopCamera, cameraDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(cameraDone)
		for {
			select {
			case <-stopCamera:
				media.PutFrame(nil)
				return
			case <-time.After(10 * time.Millisecond):
				media.PutFrame([]byte(testFrame))
			}
		}
	}()
	t.Cleanup(func() { close(stopCamera); <-cameraDone })
	const from, short, long = 300 * time.Millisecond, 1500 * time.Millisecond, audioGap + 1500*time.Millisecond
	for _, tc := range []struct {
		name   string
		pause  time.Duration
		lost   bool
		pieces bool          // four packets come after the pause, the rest 600 ms later
		speed  float64       // how fast late packets come, if not at once
		again  time.Duration // another pause, 1 s after the first, while late packets still come
		after  time.Duration // from the end of the pause to the end of the recording
	}{
		{name: "late", pause: short, after: time.Second},
		{name: "late in pieces", pause: short, pieces: true, after: 1500 * time.Millisecond},
		{name: "late and slowly", pause: short, speed: 1.3, after: 6 * time.Second},
		{name: "late and slowly in two pauses", pause: 2 * time.Second, speed: 2, again: 2500 * time.Millisecond, after: 7500 * time.Millisecond},
		{name: "very late", pause: long, after: time.Second},
		{name: "very late in pieces", pause: long, pieces: true, after: 1500 * time.Millisecond},
		{name: "very late and slowly", pause: long, speed: 1.3, after: 2 * time.Second},
		{name: "very late at some speed", pause: long, speed: 2.5, after: 4 * time.Second},
		{name: "just too late and slowly", pause: audioGap + 500*time.Millisecond, speed: 1.4, after: 10 * time.Second},
		{name: "lost", pause: short, lost: true, after: time.Second},
		{name: "lost for long", pause: short, lost: true, after: audioGap + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			packets, done, fed := make(chan []byte, 32), make(chan struct{}), make(chan struct{})
			sound := timedBuffer{silence: silence}
			start := time.Now()
			go func() {
				defer close(fed)
				feedAudio(context.Background(), &sound, packet(0), packets, done)
			}()
			const back = 4 // packets in the first piece
			sent, late, caughtUp := 1, 0, false
			for n := 1; ; n++ {
				due := time.Duration(n) * length
				if due > from {
					late++
					at := from + tc.pause
					if tc.speed > 0 {
						at += time.Duration(float64(due-from) / tc.speed)
						if at > from+tc.pause+time.Second {
							at += tc.again
						}
					} else if tc.pieces && late > back {
						at += 600 * time.Millisecond
					}
					if tc.lost && due <= at {
						continue
					}
					caughtUp = at <= due
					due = max(due, at)
				}
				if due > from+tc.pause+tc.after {
					break
				}
				time.Sleep(time.Until(start.Add(due)))
				packets <- packet(n)
				sent++
			}
			time.Sleep(20 * time.Millisecond)
			close(done)
			<-fed
			total := time.Since(start)
			silent := bytes.Count(sound.Bytes(), silence)
			kept := bytes.Count(sound.Bytes(), packet(0)[:8]) + 1 // Start writes the first one itself
			t.Logf("%v: %d silent frames, %d of %d packets", total, silent, kept, sent)
			if off := time.Duration(silent+kept)*length - total; off.Abs() > 200*time.Millisecond {
				t.Errorf("the sound is off by %v", off)
			}
			if tc.pause < audioGap && kept != sent {
				t.Errorf("%d of %d packets kept", kept, sent)
			}
			if tc.pause < audioGap && !tc.lost && silent != 0 {
				t.Errorf("%d silent frames although nothing was lost", silent)
			}
			// Silence takes the place of the pause beyond audioGap, and of little more.
			if over := time.Duration(silent)*length - (tc.pause - audioGap); caughtUp && !tc.lost && tc.pause > audioGap && over > time.Second {
				t.Errorf("%v more silence than the pause called for", over)
			}
			if sound.longest > 500*time.Millisecond {
				t.Errorf("nothing was written for %v after the first silence", sound.longest)
			}
			if tc.after > audioGap && bytes.HasSuffix(sound.Bytes(), silence) {
				t.Error("the silence was only added at the end")
			}
		})
	}
}

func TestMP4Finished(t *testing.T) {
	const ftyp, moov = "\x00\x00\x00\x0cftypisom", "\x00\x00\x00\x0cmoovdata"
	for name, tc := range map[string]struct {
		data string
		want bool
	}{
		"index first":      {ftyp + moov + "\x00\x00\x00\x09mdatx", true},
		"index last":       {ftyp + "\x00\x00\x00\x01mdat\x00\x00\x00\x00\x00\x00\x00\x11x" + moov, true},
		"empty":            {"", false},
		"no index":         {ftyp + "\x00\x00\x00\x00mdatx" + moov, false},
		"index cut off":    {ftyp + moov[:10], false},
		"index half built": {ftyp + "\x00\x00\x00\x00moovdata", false},
		"not an MP4":       {"hello, this is some text", false},
	} {
		path := filepath.Join(t.TempDir(), "x.mp4")
		if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := mp4Finished(path); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestIsMediaFile(t *testing.T) {
	for name, want := range map[string]bool{
		"robot-clip.mp4": true, "robot-snap.JPG": true, "a.jpeg": true, "a.png": true,
		"robot-x.bat": false, "robot-x.mp4.exe": false, "robot-x": false, "x.cmd": false, "x.html": false,
	} {
		if got := isMediaFile(name); got != want {
			t.Errorf("isMediaFile(%q) = %v, want %v", name, got, want)
		}
	}
}
