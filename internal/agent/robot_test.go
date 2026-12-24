package agent

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWriteBCBScriptSetsRecoveryCommandOnly(t *testing.T) {
	// The script is written for the robot's Linux; a Windows port of sh
	// (Git's, say) would run it with Windows paths and the real sync.
	if _, err := exec.LookPath("sh"); err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX system to run the robot-side script")
	}
	dir := t.TempDir()
	misc := filepath.Join(dir, "misc.img")
	// Avoid flushing host APFS volumes in tests when the script invokes sync.
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sync"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	img := make([]byte, 4<<20)
	copy(img[0x4344:], "/userdata/ota/update.img") // left by a previous recovery
	copy(img[0x4000:], "stale-command")
	copy(img[0x4020:], "stale-status")
	if err := os.WriteFile(misc, img, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", writeBCBScript)
	cmd.Env = append(os.Environ(), "MISC="+misc, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "written") {
		t.Fatalf("%v: %s", err, out)
	}
	got, _ := os.ReadFile(misc)
	if len(got) != len(img) {
		t.Fatalf("size changed: %d", len(got))
	}
	field := func(off, n int) string { return string(bytes.TrimRight(got[off:off+n], "\x00")) }
	if field(0x4000, 32) != "boot-recovery" || field(0x4020, 32) != "" || field(0x4040, 768) != "recovery\n" {
		t.Fatalf("message: %q %q %q", field(0x4000, 32), field(0x4020, 32), field(0x4040, 768))
	}
	if field(0x4344, 32) != "/userdata/ota/update.img" {
		t.Fatal("bytes outside the message changed")
	}
	got[0x4000], got[0x4040] = 0, 0
	for i := range got {
		if (i < 0x4000 || i >= 0x4000+832) && got[i] != img[i] {
			t.Fatalf("byte %#x changed", i)
		}
	}
}

func TestStageWiFiScriptKeepsTheWorkingNetwork(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX system to run the robot-side script")
	}
	const delay = 2 * time.Second
	type rig struct {
		*testing.T
		dir, script string
	}
	write := func(r rig, name, text string) {
		r.Helper()
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o755); err != nil {
			r.Fatal(err)
		}
	}
	read := func(r rig, name string) string {
		b, err := os.ReadFile(filepath.Join(r.dir, name))
		if err != nil {
			return "-"
		}
		return strings.TrimSuffix(string(b), "\n")
	}
	online := func(r rig, ssid string) {
		write(r, "wpa", "bssid=aa\nssid="+ssid+"\nwpa_state=COMPLETED\n")
		write(r, "addr", "    inet 192.0.2.5/24\n")
	}
	offline := func(r rig) {
		write(r, "wpa", "wpa_state=SCANNING\n")
		write(r, "addr", "")
	}
	home := func(r rig) {
		write(r, "config/wifi", "Home\ngood\n")
		online(r, "Home")
	}
	stage := func(r rig, ssid, key string) {
		r.Helper()
		cmd := exec.Command("sh", "-c", r.script)
		cmd.Env = append(os.Environ(), "SIM="+r.dir, "PATH="+filepath.Join(r.dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader(ssid + "\n" + key + "\n")
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "staged" {
			r.Fatalf("%v: %s", err, out)
		}
		// The watchdog writes its pid first; a later attempt needs it to be there.
		for i := 0; i < 1000 && read(r, "pid") == "-"; i++ {
			time.Sleep(5 * time.Millisecond)
		}
	}
	// settle waits until the last watchdog has run.
	settle := func(r rig) {
		r.Helper()
		for i := 0; i < 1000; i++ {
			if read(r, "pid") == "-" {
				time.Sleep(300 * time.Millisecond)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		r.Fatal("the watchdog did not finish")
	}
	for _, tc := range []struct {
		name             string
		run              func(r rig)
		wifi, prev, boot string
	}{
		{"wrong password", func(r rig) { home(r); stage(r, "New", "bad"); offline(r) }, "Home\ngood", "-", "reboot"},
		{"good change", func(r rig) { home(r); stage(r, "New", "good"); online(r, "New") }, "New\ngood", "-", "-"},
		{"two wrong in a row", func(r rig) { home(r); stage(r, "New", "bad1"); stage(r, "New", "bad2"); offline(r) }, "Home\ngood", "-", "reboot"},
		{"second wrong one later", func(r rig) {
			home(r)
			stage(r, "New", "bad1")
			settle(r)
			if read(r, "config/wifi") != "New\nbad1" || read(r, "config/wifi.scout-prev") != "Home\ngood" {
				r.Error("the saved setting or its backup is gone")
			}
			stage(r, "New", "bad2")
			offline(r)
		}, "Home\ngood", "-", "reboot"},
		{"good then wrong", func(r rig) { home(r); stage(r, "B", "good"); online(r, "B"); stage(r, "C", "bad"); offline(r) }, "B\ngood", "-", "reboot"},
		{"accents and quotes", func(r rig) {
			home(r)
			stage(r, `Café "x" 'y'`, `pa$s\'"word`)
			online(r, `Caf\xc3\xa9 \"x\" 'y'`)
			stage(r, "C", "bad")
			offline(r)
		}, "Café \"x\" 'y'\npa$s\\'\"word", "-", "reboot"},
		{"same name, new password", func(r rig) { home(r); stage(r, "Home", "newpass"); stage(r, "C", "bad"); offline(r) }, "Home\nnewpass", "-", "reboot"},
		{"no wpa_cli", func(r rig) {
			home(r)
			write(r, "bin/wpa_cli", "#!/bin/sh\nexit 127\n")
			stage(r, "New", "bad1")
			stage(r, "New", "bad2")
		}, "New\nbad1", "-", "reboot"},
		{"from the hotspot", func(r rig) {
			online(r, "robot-scout-abc123")
			stage(r, "New", "bad1")
			stage(r, "New", "bad2")
			offline(r)
		}, "-", "-", "reboot"},
		{"set by another app", func(r rig) { home(r); stage(r, "New", "x"); write(r, "config/wifi", "Third\npw\n"); online(r, "Third") }, "Third\npw", "-", "-"},
		{"another app, then a wrong one", func(r rig) {
			home(r)
			stage(r, "New", "x")
			write(r, "config/wifi", "Third\npw\n")
			stage(r, "C", "bad")
			offline(r)
		}, "Third\npw", "-", "reboot"},
		{"prepared for later", func(r rig) { home(r); stage(r, "Later", "pw") }, "Later\npw", "Home\ngood", "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := rig{T: t, dir: t.TempDir()}
			// No part of the real script may reach this computer's own system.
			r.script = strings.NewReplacer(
				"/var/roller_eye/config", r.dir+"/config",
				"/tmp/scout-wifi-watchdog.pid", r.dir+"/pid",
				"sleep 180", fmt.Sprintf("sleep %.1f", delay.Seconds()),
				"setsid sh", "sh",
				"\nreboot\n", "\n: > \"$SIM/reboot\"\n",
			).Replace(stageWiFiScript)
			for _, left := range []string{"/var/", "/tmp/scout", "180", "setsid", "\nreboot"} {
				if strings.Contains(strings.ReplaceAll(r.script, r.dir, ""), left) {
					t.Fatalf("%q is still in the script", left)
				}
			}
			for _, d := range []string{"bin", "config"} {
				if err := os.Mkdir(filepath.Join(r.dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write(r, "bin/wpa_cli", "#!/bin/sh\ncat >/dev/null\ncat \"$SIM/wpa\"\n") // reads its input, as the credentials must survive
			write(r, "bin/ip", "#!/bin/sh\ncat >/dev/null\ncat \"$SIM/addr\"\n")
			for _, n := range []string{"sync", "reboot"} {
				write(r, "bin/"+n, "#!/bin/sh\nexit 0\n")
			}
			tc.run(r)
			settle(r)
			wifi, prev, boot := read(r, "config/wifi"), read(r, "config/wifi.scout-prev"), read(r, "reboot")
			if boot != "-" {
				boot = "reboot"
			}
			if wifi != tc.wifi || prev != tc.prev || boot != tc.boot {
				t.Errorf("wifi %q, backup %q, %q; want %q, %q, %q", wifi, prev, boot, tc.wifi, tc.prev, tc.boot)
			}
		})
	}
}

func TestRestoreChecks(t *testing.T) {
	out := "image:update.tar.xz|1|present\nimage:backup.sh|1|present\nimage:recovery_status|1|present\nota|1|none\nmisc|1|empty\npower|1|on the charger (Charging)\nbattery|1|80%\n"
	checks := parseChecks(out)
	if len(checks) != 7 || !RestoreReady(checks) {
		t.Fatal(checks)
	}
	checks[5].OK = false
	if RestoreReady(checks) {
		t.Fatal("ready with a failed check")
	}
	if RestoreReady(parseChecks("misc|1|empty")) {
		t.Fatal("ready with missing checks")
	}
}
