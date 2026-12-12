package main

import (
	"bytes"
	"context"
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
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/proc"
)

// recorder saves the camera (and robot microphone) to a local MP4 with
// ffmpeg. Frames arrive as JPEGs; audio as AAC/ADTS packets. Both inputs use
// wall-clock timestamps so they stay in sync without a fixed frame rate.
type recorder struct {
	mu       sync.Mutex
	starting bool
	cmd      *exec.Cmd
	video    io.WriteCloser
	audio    io.WriteCloser
	path     string
	started  time.Time
	frames   int
	cancel   context.CancelFunc
	done     chan struct{}
	helpers  *sync.WaitGroup
	waited   chan struct{} // closed when ffmpeg exits
	first    chan struct{} // closed once ffmpeg has been sent a frame, or never will be
	err      error
}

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

// maxEarlyAudio is the largest first audio packet Start writes itself. It is
// far below every platform's pipe buffer, so that write cannot block.
const maxEarlyAudio = 4 << 10

// RecordingStatus is the recording section of /v1/status.
type RecordingStatus struct {
	Active  bool    `json:"active"`
	File    string  `json:"file,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	Frames  int     `json:"frames,omitempty"`
}

func (r *recorder) status() RecordingStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == nil {
		return RecordingStatus{}
	}
	return RecordingStatus{Active: true, File: filepath.Base(r.path), Seconds: time.Since(r.started).Seconds(), Frames: r.frames}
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
	if r.cmd != nil {
		r.mu.Unlock()
		return "", fmt.Errorf("already recording %s", filepath.Base(r.path))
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), MaxRecording+15*time.Second)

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
	var stderr strings.Builder
	cmd.Stderr = &stderr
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
	done := make(chan struct{})
	var helpers sync.WaitGroup
	r.cmd, r.video, r.path, r.started, r.frames, r.cancel, r.err = cmd, video, path, time.Now(), 0, cancel, nil
	r.done = done
	r.helpers = &helpers
	waited := make(chan struct{})
	r.waited = waited
	first := make(chan struct{})
	r.first = first
	if audioW != nil {
		r.audio = audioW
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
		helpers.Add(1)
		go func(done <-chan struct{}, wg *sync.WaitGroup) {
			defer wg.Done()
			defer unsub()
			if early != nil {
				if _, err := audioW.Write(early); err != nil {
					return
				}
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-done:
					return
				case p := <-audioCh:
					if _, err := audioW.Write(p); err != nil {
						return
					}
				}
			}
		}(done, &helpers)
	}
	helpers.Add(1)
	go func(done <-chan struct{}, wg *sync.WaitGroup) {
		defer wg.Done()
		r.feed(ctx, video, done, first)
	}(done, &helpers)
	go func() {
		defer close(waited)
		err := cmd.Wait()
		if audioIn != nil {
			// ffmpeg is gone: release an audio writer still blocked on it.
			audioIn.abandon()
		}
		r.mu.Lock()
		if err != nil && !strings.Contains(err.Error(), "signal") {
			r.err = fmt.Errorf("recording failed: %v %s", err, strings.TrimSpace(stderr.String()))
			log.Print(r.err)
		}
		r.mu.Unlock()
	}()
	log.Printf("recording to %s", path)
	return path, nil
}

// feed writes each new camera frame to ffmpeg until stopped, starting with
// the one Start saw. It closes first after the first frame is written, or
// when it ends without writing one.
func (r *recorder) feed(ctx context.Context, w io.Writer, done <-chan struct{}, first chan<- struct{}) {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	var last time.Time
	limit := time.NewTimer(MaxRecording)
	defer limit.Stop()
	var firstOnce sync.Once
	sent := func() { firstOnce.Do(func() { close(first) }) }
	defer sent()
	for {
		if f := media.Frame(); !f.At.Equal(last) && len(f.Data) != 0 {
			last = f.At
			if _, err := w.Write(f.Data); err != nil {
				return
			}
			r.mu.Lock()
			r.frames++
			r.mu.Unlock()
			sent()
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-limit.C:
			go func() { _, _ = r.Stop() }()
			return
		case <-t.C:
		}
	}
}

// Stop finishes the file and returns its path.
func (r *recorder) Stop() (string, error) {
	r.mu.Lock()
	cmd, video, audio, path, cancel, done, helpers, waited, first := r.cmd, r.video, r.audio, r.path, r.cancel, r.done, r.helpers, r.waited, r.first
	if cmd == nil {
		r.mu.Unlock()
		return "", fmt.Errorf("not recording")
	}
	r.cmd, r.video, r.audio, r.done, r.helpers = nil, nil, nil, nil, nil
	r.mu.Unlock()
	// A recording stopped the instant it started has no frame yet, and ffmpeg
	// fails on a video input that ends empty: give the first frame a moment.
	select {
	case <-first:
	case <-waited:
	case <-time.After(2 * time.Second):
	}
	close(done)
	_ = video.Close()
	// Closing the audio end can wait for ffmpeg (Windows gives it time to
	// open the pipe), so it must not hold up the kill timer below. Once
	// ffmpeg has exited the close returns at once.
	audioClosed := make(chan struct{})
	go func() {
		defer close(audioClosed)
		if audio != nil {
			_ = audio.Close()
		}
	}()
	select {
	case <-waited:
	case <-time.After(15 * time.Second):
		cancel()
		<-waited
	}
	cancel()
	<-audioClosed
	if helpers != nil {
		helpers.Wait()
	}
	r.mu.Lock()
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return path, err
	}
	if st, statErr := os.Stat(path); statErr != nil || st.Size() == 0 {
		return path, fmt.Errorf("recording produced no file")
	}
	log.Printf("recording saved: %s", path)
	return path, nil
}

// toggleRecording starts or stops a local recording from the window.
func (a *application) toggleRecording() {
	go func() {
		if a.rec.status().Active {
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
