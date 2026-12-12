//go:build !windows

package main

import "os"

// newAudioInput gives ffmpeg the microphone on an inherited pipe (fd 3).
func newAudioInput() (*audioInput, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return &audioInput{arg: "pipe:3", w: w, extra: r}, nil
}
