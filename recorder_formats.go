package main

import (
	"encoding/binary"
	"io"
	"os"
	"time"
)

var adtsRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// silentADTS returns one AAC/ADTS frame of silence in the format of packet
// (same profile, sample rate and channels), and how long it lasts. It returns
// nil if packet does not start with an ADTS header it can follow.
func silentADTS(packet []byte) ([]byte, time.Duration) {
	if len(packet) < 7 || packet[0] != 0xff || packet[1]&0xf6 != 0xf0 {
		return nil, 0
	}
	rate, channels := int(packet[2]>>2&0x0f), packet[2]&1<<2|packet[3]>>6
	if rate >= len(adtsRates) || channels == 0 {
		return nil, 0
	}
	// The elements of a frame, in order: single channel (0), pair (1), LFE (3).
	elements := [][]uint32{1: {0}, 2: {1}, 3: {0, 1}, 4: {0, 1, 0}, 5: {0, 1, 1}, 6: {0, 1, 1, 3}, 7: {0, 1, 1, 1, 3}}[channels]
	var body []byte
	bits := 0
	put := func(v uint32, n int) {
		for n--; n >= 0; n-- {
			if bits%8 == 0 {
				body = append(body, 0)
			}
			body[bits/8] |= byte(v>>n&1) << (7 - bits%8)
			bits++
		}
	}
	var tags [4]uint32
	for _, id := range elements {
		put(id, 3)
		put(tags[id], 4)
		tags[id]++
		streams := 1
		if id == 1 {
			put(0, 1) // no common window
			streams = 2
		}
		for ; streams > 0; streams-- {
			// Gain, one long window without any band, and no pulse, TNS or
			// gain control data: every coefficient is zero.
			put(0, 8+11+3)
		}
	}
	put(7, 3) // end of frame
	n := 7 + len(body)
	head := []byte{0xff, packet[1] | 1, packet[2], packet[3]&0xc0 | byte(n>>11), byte(n >> 3), byte(n<<5) | 0x1f, 0xfc}
	return append(head, body...), 1024 * time.Second / time.Duration(adtsRates[rate])
}

// adtsFrames counts the AAC/ADTS frames in packet, which is at least one.
func adtsFrames(packet []byte) int {
	n := 0
	for len(packet) >= 7 && packet[0] == 0xff && packet[1]&0xf6 == 0xf0 {
		n++
		size := int(packet[3]&0x03)<<11 | int(packet[4])<<3 | int(packet[5])>>5
		if size < 7 || size > len(packet) {
			break
		}
		packet = packet[size:]
	}
	return max(n, 1)
}

// mp4Finished reports whether path is an MP4 with a complete index ("moov").
// ffmpeg writes that last, and fills in its size once all of it is there, so
// a file without it was cut off and cannot be played.
func mp4Finished(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	for at, left := int64(0), st.Size(); left >= 8; {
		var head [16]byte
		if _, err := f.ReadAt(head[:min(left, 16)], at); err != nil && err != io.EOF {
			return false
		}
		size, least := int64(binary.BigEndian.Uint32(head[:4])), int64(8)
		if size == 1 {
			size, least = int64(binary.BigEndian.Uint64(head[8:])), 16
		}
		if size < least || size > left {
			return false
		}
		if string(head[4:8]) == "moov" {
			return true
		}
		at, left = at+size, left-size
	}
	return false
}
