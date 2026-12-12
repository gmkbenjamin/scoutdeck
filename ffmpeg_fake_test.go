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
// behaviour: fakePlain, fakeNoInputQueue or fakeLateFile.
const fakeFFmpegEnv = "SCOUTDECK_TEST_FAKE_FFMPEG"

const (
	fakePlain        = "plain"
	fakeNoInputQueue = "no-input-queue" // refuse -thread_queue_size, like ffmpeg 9
	fakeLateFile     = "late-file"      // write the output only at the end, like an MP4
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

// feedTestMedia publishes camera frames and microphone packets until the
// returned function is called.
func feedTestMedia(t *testing.T, audioPacket []byte) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	media.PutFrame([]byte("jpeg-frame"))
	go func() {
		defer close(done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				media.PutFrame([]byte("jpeg-frame"))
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
