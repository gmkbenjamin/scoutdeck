//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// newAudioInput gives ffmpeg the microphone on a named pipe: Windows cannot
// hand a child process extra pipe descriptors the way Unix does (pipe:3).
// The pipe has a random name, one instance, and is open to this user only.
func newAudioInput() (*audioInput, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	name := `\\.\pipe\scoutdeck-audio-` + hex.EncodeToString(id[:])
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("audio pipe: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, fmt.Errorf("audio pipe: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	h, err := windows.CreateNamedPipe(namep,
		windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 64<<10, 0, 0, sa)
	if err != nil {
		return nil, fmt.Errorf("audio pipe: %w", err)
	}
	p := &audioPipe{name: name, handle: h, f: os.NewFile(uintptr(h), name),
		ready: make(chan struct{}), gone: make(chan struct{})}
	go p.connect()
	return &audioInput{arg: name, w: p, gone: p.readerGone}, nil
}

// audioOpenGrace is how long Close waits for ffmpeg to open the pipe. ffmpeg
// opens it by name some time after it starts; if the pipe were already gone
// by then (a recording stopped right away), ffmpeg would fail and the
// recording would be lost.
const audioOpenGrace = 10 * time.Second

// audioPendingMax is how much audio is held for ffmpeg before it has opened
// the pipe, like the buffer of a Unix pipe. Writes beyond it wait for ffmpeg.
const audioPendingMax = 64 << 10

// audioPipe is the writing end of the named pipe. It behaves like the write
// end of a Unix pipe whose reader arrives late: early writes are held (up to
// audioPendingMax) and sent once ffmpeg has opened the pipe. Close ends the
// stream: it gives a reader that has not opened the pipe yet audioOpenGrace
// to do so, unless readerGone says none will come, and releases a write that
// is still blocked.
type audioPipe struct {
	name   string
	handle windows.Handle
	f      *os.File

	mu      sync.Mutex
	open    bool   // ffmpeg has the pipe open and pending has been sent
	pending []byte // written before ffmpeg opened the pipe
	err     error  // why the pipe will never be open

	ready     chan struct{} // closed when the wait for ffmpeg ends, either way
	gone      chan struct{} // closed by readerGone
	goneOnce  sync.Once
	closeOnce sync.Once
	closeErr  error
}

// readerGone reports that ffmpeg has exited or never started.
func (p *audioPipe) readerGone() {
	p.goneOnce.Do(func() { close(p.gone) })
}

// connect waits for ffmpeg to open the pipe, then sends what was written
// meanwhile.
func (p *audioPipe) connect() {
	defer close(p.ready)
	fail := func(err error) {
		p.mu.Lock()
		p.err, p.pending = err, nil
		p.mu.Unlock()
	}
	rc, err := p.f.SyscallConn()
	if err != nil {
		fail(err)
		return
	}
	var cerr error
	// Control keeps the handle referenced, so Close cannot free it mid-call.
	if err := rc.Control(func(fd uintptr) {
		cerr = windows.ConnectNamedPipe(windows.Handle(fd), nil)
	}); err != nil {
		fail(err)
		return
	}
	if cerr != nil && !errors.Is(cerr, windows.ERROR_PIPE_CONNECTED) {
		fail(cerr)
		return
	}
	// Holding mu keeps later writes behind the pending bytes. They fit the
	// pipe's own buffer, so this does not wait for ffmpeg to read.
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pending) > 0 {
		if _, err := p.f.Write(p.pending); err != nil {
			p.err, p.pending = err, nil
			return
		}
	}
	p.open, p.pending = true, nil
}

func (p *audioPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	if !p.open && p.err == nil {
		if len(p.pending)+len(b) <= audioPendingMax {
			p.pending = append(p.pending, b...)
			p.mu.Unlock()
			return len(b), nil
		}
		// The buffer is full: wait for ffmpeg, as a full Unix pipe would.
		p.mu.Unlock()
		<-p.ready
		p.mu.Lock()
	}
	err := p.err
	p.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return p.f.Write(b)
}

func (p *audioPipe) Close() error {
	p.closeOnce.Do(func() {
		grace := time.NewTimer(audioOpenGrace)
		select {
		case <-p.ready:
		case <-p.gone:
		case <-grace.C:
		}
		grace.Stop()
		// Abort a write or a wait for ffmpeg that is still blocked.
		_ = windows.CancelIoEx(p.handle, nil)
		select {
		case <-p.ready:
		default:
			// Still waiting for ffmpeg: connect to the pipe ourselves so the
			// wait ends even if the cancel above had nothing to act on yet.
			if namep, err := windows.UTF16PtrFromString(p.name); err == nil {
				if c, err := windows.CreateFile(namep, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0); err == nil {
					_ = windows.CloseHandle(c)
				}
			}
		}
		p.closeErr = p.f.Close()
	})
	return p.closeErr
}
