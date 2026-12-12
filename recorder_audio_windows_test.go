//go:build windows

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"testing"
	"time"
)

// within runs f and fails the test if it takes longer than d or returns an
// error. f runs on another goroutine and must not use t.
func within(t *testing.T, what string, d time.Duration, f func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

func TestAudioPipeDeliversToReader(t *testing.T) {
	in, err := newAudioInput()
	if err != nil {
		t.Fatal(err)
	}
	if in.extra != nil {
		t.Fatal("Windows audio input must not rely on an inherited descriptor")
	}
	// Written before any reader exists: held, not blocking.
	within(t, "early write", time.Second, func() error {
		_, err := in.w.Write([]byte("head"))
		return err
	})
	got := make(chan []byte, 1)
	go func() {
		f, err := os.Open(in.arg)
		if err != nil {
			got <- []byte("open: " + err.Error())
			return
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		got <- b
	}()
	body := bytes.Repeat([]byte("adts"), 50_000) // larger than any buffer involved
	within(t, "write", 5*time.Second, func() error {
		_, err := in.w.Write(body)
		return err
	})
	if err := in.w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	want := append([]byte("head"), body...)
	select {
	case b := <-got:
		if !bytes.Equal(b, want) {
			t.Fatalf("reader got %d bytes, want %d in order", len(b), len(want))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not see the end of the stream")
	}
	if _, err := os.Open(in.arg); err == nil {
		t.Fatal("pipe still exists after Close")
	}
}

// A recording stopped before ffmpeg has opened the pipe must still let
// ffmpeg open it and read what was written, then a clean end of stream.
func TestAudioPipeCloseWaitsForLateReader(t *testing.T) {
	in, err := newAudioInput()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.w.Write([]byte("first packet")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() { defer close(closed); _ = in.w.Close() }()
	time.Sleep(300 * time.Millisecond)
	select {
	case <-closed:
		t.Fatal("Close did not wait for the reader")
	default:
	}
	f, err := os.Open(in.arg)
	if err != nil {
		t.Fatalf("late reader could not open the pipe: %v", err)
	}
	defer f.Close()
	within(t, "Close after the reader connected", 3*time.Second, func() error { <-closed; return nil })
	within(t, "reading to the end of the stream", 3*time.Second, func() error {
		if b, _ := io.ReadAll(f); string(b) != "first packet" {
			return fmt.Errorf("late reader got %q, want the early write", b)
		}
		return nil
	})
}

func TestAudioPipeCloseWhenReaderNeverComes(t *testing.T) {
	in, err := newAudioInput()
	if err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		// More than the pipe holds for a late reader: this one has to wait.
		_, err := in.w.Write(make([]byte, 2*audioPendingMax))
		wrote <- err
	}()
	time.Sleep(100 * time.Millisecond) // let the writer block waiting for a reader
	select {
	case err := <-wrote:
		t.Fatalf("oversized write returned without a reader: %v", err)
	default:
	}
	in.gone()
	within(t, "Close with no reader", 3*time.Second, func() error { _ = in.w.Close(); return nil })
	select {
	case err := <-wrote:
		if err == nil {
			t.Fatal("write succeeded although nothing read the pipe")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer stayed blocked after Close")
	}
	within(t, "second Close", time.Second, func() error { _ = in.w.Close(); return nil })
}

func TestAudioPipeCloseUnblocksStalledWrite(t *testing.T) {
	in, err := newAudioInput()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(in.arg) // connects but never reads
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	wrote := make(chan error, 1)
	go func() {
		_, err := in.w.Write(make([]byte, 4<<20))
		wrote <- err
	}()
	time.Sleep(200 * time.Millisecond) // let the write fill the buffer and block
	within(t, "Close during a stalled write", 3*time.Second, func() error { _ = in.w.Close(); return nil })
	select {
	case err := <-wrote:
		if err == nil {
			t.Fatal("stalled write reported success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled write stayed blocked after Close")
	}
}
