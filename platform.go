package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gmkbenjamin/scoutdeck/internal/proc"
)

// thisComputer names the machine ScoutDeck runs on in on-screen text
// ("this Mac", "this PC").
func thisComputer() string { return "this " + computerNoun() }

// theComputer is thisComputer for sentences about the app from elsewhere,
// such as the phone web app ("the Mac").
func theComputer() string { return "the " + computerNoun() }

func computerNoun() string {
	switch runtime.GOOS {
	case "darwin":
		return "Mac"
	case "windows":
		return "PC"
	default:
		return "computer"
	}
}

// ffmpegInstallHint says how to get ffmpeg on this platform.
func ffmpegInstallHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "brew install ffmpeg"
	case "windows":
		return "winget install ffmpeg, then close ScoutDeck and start it again from a new window"
	default:
		return "install it with your package manager"
	}
}

// openInOS opens a file, folder or URL with the desktop's default handler.
// The target is passed as one argument, never through a shell.
func openInOS(target string) error {
	if !strings.Contains(target, "://") {
		if abs, err := filepath.Abs(target); err == nil {
			target = abs
		}
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// copyToClipboard puts text on the desktop clipboard.
func copyToClipboard(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "windows":
		cmd = proc.NoWindow(exec.Command("clip"))
	default:
		return fmt.Errorf("copying to the clipboard is not supported on %s", runtime.GOOS)
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// tailscaleFallbackPaths lists where the Tailscale CLI lives when it is not
// on PATH.
func tailscaleFallbackPaths() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/Applications/Tailscale.app/Contents/MacOS/Tailscale"}
	case "windows":
		var paths []string
		for _, key := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
			if dir := os.Getenv(key); dir != "" {
				paths = append(paths, filepath.Join(dir, "Tailscale", "tailscale.exe"))
			}
		}
		return paths
	default:
		return nil
	}
}

// mediaDirLabel describes where local recordings go, for help text.
func mediaDirLabel() string {
	if inAppBundle() {
		return "~/Movies/ScoutDeck"
	}
	return "the current folder"
}

// firewallPromptHint tells the user what to expect when the web app starts
// listening on the home network.
func firewallPromptHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS may ask to allow incoming connections: choose Allow."
	case "windows":
		return "Windows Firewall may ask to allow access: allow it on private networks."
	default:
		return "Allow incoming connections if your firewall asks."
	}
}

// notifyRowLabel and notifyRowHint describe the guard notification setting;
// desktop notifications are only implemented on macOS.
func notifyRowLabel() string {
	if runtime.GOOS == "darwin" {
		return "Mac notifications"
	}
	return "Desktop notifications"
}

func notifyRowHint() string {
	if runtime.GOOS == "darwin" {
		return "Notification Center alert with each event"
	}
	return "Not available on this platform (macOS only)"
}

// isMediaFile reports whether path is a plain video or picture. Files copied
// from the robot keep the name the robot gave them, and handing anything
// else to the desktop's default handler could run it (a script on Windows).
func isMediaFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".jpg", ".jpeg", ".png":
		return true
	}
	return false
}
