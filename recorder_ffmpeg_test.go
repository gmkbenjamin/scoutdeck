package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// splitADTS cuts an AAC/ADTS stream into its frames.
func splitADTS(b []byte) [][]byte {
	var frames [][]byte
	for len(b) >= 7 && b[0] == 0xff && b[1]&0xf0 == 0xf0 {
		n := int(b[3]&0x03)<<11 | int(b[4])<<3 | int(b[5])>>5
		if n < 7 || n > len(b) {
			break
		}
		frames = append(frames, b[:n])
		b = b[n:]
	}
	return frames
}

// TestRecorderWithRealFFmpeg records synthetic video and sound with the real
// ffmpeg on PATH and checks the file has both streams. It is opt-in because it
// depends on the installed ffmpeg and its encoders.
func TestRecorderWithRealFFmpeg(t *testing.T) {
	if os.Getenv("SCOUTDECK_FFMPEG_TEST") == "" {
		t.Skip("set SCOUTDECK_FFMPEG_TEST=1 to record with the real ffmpeg on PATH")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	// The probe input must be valid on its own, so that a failed probe can
	// only mean the probed option was refused.
	if err := probeFFmpeg(context.Background(), ffmpeg); err != nil {
		t.Fatalf("ffmpeg rejected the probe frame: %v", err)
	}
	t.Logf("ffmpeg takes -thread_queue_size for inputs: %v", inputQueueSupported(context.Background(), ffmpeg))
	t.Run("steady", func(t *testing.T) { recordWithRealFFmpeg(t, "44100", "1", 0, false) })
	// The microphone drops out: the picture goes on after audioGap.
	const long = audioGap + 3500*time.Millisecond
	t.Run("gap", func(t *testing.T) { recordWithRealFFmpeg(t, "16000", "1", long, false) })
	t.Run("gap in stereo", func(t *testing.T) { recordWithRealFFmpeg(t, "44100", "2", long, false) })
	// The packets are held back and then delivered at once.
	t.Run("late", func(t *testing.T) { recordWithRealFFmpeg(t, "16000", "1", 1500*time.Millisecond, true) })
	t.Run("very late", func(t *testing.T) { recordWithRealFFmpeg(t, "16000", "1", long, true) })
}

// recordWithRealFFmpeg records 2.5 s, the microphone being quiet for gap
// after the first second. Its packets of that time are lost, or late.
func recordWithRealFFmpeg(t *testing.T, rate, channels string, gap time.Duration, late bool) {
	adts, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-ar", rate, "-ac", channels, "-c:a", "aac", "-f", "adts", "pipe:1").Output()
	if err != nil {
		t.Fatalf("generating test audio: %v", err)
	}
	packets := splitADTS(adts)
	if len(packets) < 50 {
		t.Fatalf("test audio has only %d packets", len(packets))
	}
	var jpegs [][]byte
	for i := 0; i < 8; i++ {
		img := image.NewGray(image.Rect(0, 0, 320, 240))
		for p := range img.Pix {
			img.Pix[p] = color.Gray{Y: uint8(30 * i)}.Y
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatal(err)
		}
		jpegs = append(jpegs, buf.Bytes())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(func() { media.PutFrame(nil) })
	media.PutFrame(jpegs[0])
	_, packetLength := silentADTS(packets[0])
	var quiet atomic.Bool
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		video := time.NewTicker(40 * time.Millisecond)
		defer video.Stop()
		audio := time.NewTicker(packetLength)
		defer audio.Stop()
		v, a, held := 0, 0, 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-video.C:
				v++
				media.PutFrame(jpegs[v%len(jpegs)])
			case <-audio.C:
				if quiet.Load() {
					if late {
						held++
					}
					continue
				}
				for ; held >= 0 && a < len(packets); held-- {
					media.Audio(packets[a])
					a++
					if held%8 == 0 {
						time.Sleep(time.Millisecond) // the recorder's queue is short
					}
				}
				held = 0
			}
		}
	}()

	var rec recorder
	path, err := rec.Start(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	started := time.Now()
	time.Sleep(time.Second)
	if gap > 0 {
		quiet.Store(true)
		before := rec.status().Frames
		time.Sleep(gap)
		quiet.Store(false)
		// 25 frames a second, less those of the time until silence starts and
		// a second to spare.
		during, want := rec.status().Frames-before, int(25*(gap-audioGap-time.Second).Seconds())
		t.Logf("%d frames in the gap of %v", during, gap)
		if during < want {
			t.Errorf("%d frames in the gap of %v, want %d", during, gap, want)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	length := time.Since(started)
	if _, err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	cancel()
	<-feedDone

	// ffmpeg -i without an output prints the streams and exits non-zero.
	info, _ := exec.Command("ffmpeg", "-hide_banner", "-i", path).CombinedOutput()
	for _, want := range []string{"Video: h264", "Audio: aac"} {
		if !strings.Contains(string(info), want) {
			t.Fatalf("recording lacks %q:\n%s", want, info)
		}
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("the recording does not play: %v\n%s", err, out)
	}
	// There is as much sound as time has passed, or players that go by the
	// amount of sound play the rest too early or too late.
	pcm, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:a", "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	sound := time.Duration(len(pcm)/2) * time.Second / 16000
	t.Logf("%v of sound in %v", sound, length)
	if off := sound - length; off.Abs() > 350*time.Millisecond {
		t.Errorf("the sound is off by %v", off)
	}
}
