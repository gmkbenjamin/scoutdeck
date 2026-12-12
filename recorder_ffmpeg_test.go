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
	adts, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-c:a", "aac", "-f", "adts", "pipe:1").Output()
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
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		video := time.NewTicker(40 * time.Millisecond)
		defer video.Stop()
		audio := time.NewTicker(23 * time.Millisecond) // one 1024-sample packet at 44.1 kHz
		defer audio.Stop()
		v, a := 0, 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-video.C:
				v++
				media.PutFrame(jpegs[v%len(jpegs)])
			case <-audio.C:
				if a < len(packets) {
					media.Audio(packets[a])
					a++
				}
			}
		}
	}()

	var rec recorder
	path, err := rec.Start(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(2500 * time.Millisecond)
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
}
