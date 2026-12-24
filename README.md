# ScoutDeck

A Go desktop and headless controller for **Moorebot Scout** with keyboard/Xbox
controls, live HUD, patrol routes, guard mode, a responsive web/phone UI, an
on-device Apple Intelligence voice assistant, and an authenticated local API +
MCP server.

| Desktop HUD | Mobile Web UI |
|---|---|
| <img src="docs/screenshots/hud.png" alt="Desktop HUD (synthetic scene)" width="620"> | <img src="docs/screenshots/mobile.png" alt="Mobile touch web UI (synthetic scene)" width="210"> |

*Synthetic test-studio captures with documentation addresses (`192.0.2.x`). See also [Phone & tablet pairing QR](docs/screenshots/menu-phone.png).*

## Requirements

- **Go 1.25+**
- **Python 3** (for `scripts/build.py` and `scripts/package.py`)
- **`ffmpeg`** on `PATH` (optional for JPEG/MJPEG/AAC; required for H.264 stream,
  MP4 recording and WAV audio)
- **SSH keys** for `root@<host>` (optional; enables speaker playback, live
  battery/health reads, Wi-Fi management, robot clips and verified docking)
- **macOS 26+ on Apple silicon** with Apple Intelligence enabled (optional, for
  `scoutdeck-voice`)

## Build & Run

```sh
python3 scripts/build.py --out dist # builds dist/scoutdeck, dist/scoutdeckctl (+ scoutdeck-voice on Apple Silicon)
./dist/scoutdeck                    # enter the robot IP in the window (saved for next time)
./dist/scoutdeck -host 192.0.2.10   # or pass it once; run ./dist/scoutdeck -h for all flags
```

Or use `go build -trimpath -o dist/scoutdeck .`, or on Windows PowerShell:

```powershell
py scripts\build.py --out dist
.\dist\scoutdeck.exe -host 192.0.2.10
```

To build a release bundle (`dist/ScoutDeck.app` on macOS and `dist/scoutdeck-<os>-<arch>.zip`):

```sh
python3 scripts/package.py --out dist                         # host OS/arch
python3 scripts/package.py --out dist --os windows --arch amd64
```

Without `--out`, both scripts write to `project-builds/scoutdeck/dist` under the
system temp directory and print the paths of what they built. `make build` and
`make package` do the same; pass `DIST_DIR=dist` to build in the source tree.

Pass `--no-voice` to `build.py` or `package.py` on Apple Silicon macOS if
building without the macOS 26 SDK.

## Features

- **Desktop HUD & map:** Live camera feed, battery/SSH/recording status,
  dead-reckoned map with forward obstacle distance, motion/person/pet boxes,
  and an event timeline. Press `M` for the Robot menu (patrols, guard mode,
  camera settings, robot clips, health, obstacle guard, Wi-Fi, Phone & tablet,
  reset, factory restore).
- **Measured moves & obstacle guard:** Closed-loop wheel-odometry moves
  (`/v1/move`), gyro turns (`/v1/turn`), and forward ToF obstacle slowdown/stop
  (always on for moves, patrols and agents; toggleable for manual driving).
- **Assisted & verified docking:** Moves into view in front of the dock when
  mapped, runs firmware QR docking, and verifies charging over SSH (optional
  low-battery auto-dock).
- **Guard mode & patrols:** Motion and on-robot people/pet alerts with
  snapshots (and optional macOS notifications), plus recorded/scheduled patrol
  routes that return to dock. A patrol stops when an obstacle keeps a straight
  section blocked, or blocks a curve for 3 seconds and costs it at least 25 cm of
  the way forward.
- **Voice assistant (`-voice` or `V`):** `scoutdeck-voice` runs on-device speech
  recognition and Apple foundation model tool calling on Apple silicon macOS
  26+, speaking replies via the robot speaker. Supports `--source mac` and
  `--text "…" --dry-run` (wake word: `"Scout, …"`). "Stop" works at any moment
  during a voice move or turn, also without the wake word; other commands wait
  for the move to end.
- **Phone & browser UI (`127.0.0.1:8765`):** Responsive HUD with touch joystick
  and talk/listen controls. Pair from `M` → **Phone & tablet** using Tailscale
  (`tailscale serve`, QR scan) or LAN HTTP (`L` or `-lan`) and the 6-digit
  one-time code.
- **CLI, HTTP API & MCP:** Drive and automate Scout with `scoutdeckctl` or
  expose tools to assistants via `scoutdeckctl mcp` — see [AGENT_API.md](AGENT_API.md).

## Controls

| Action | Keyboard | Xbox controller |
|---|---|---|
| Forward/back and turn | `W`/`S`/`A`/`D` or arrows | Left stick |
| Strafe | `Q`/`E` | Right stick horizontal |
| Stop all / cancel docking | `X` | `B` or `LB` + `RB` |
| Speed `-` / `+` (0.1–0.3 m/s) | `O` / `P` | `LB` / `RB` |
| Dock | `H` | `Y` |
| Screenshot (`~/Pictures/ScoutDeck` in `ScoutDeck.app`) | `Space` | `A` |
| Night vision brightness `-` / `+` | `9` / `0` | D-pad down / up |
| Auto light | Agent API | `X` |
| Record MP4 (`~/Movies/ScoutDeck` in `ScoutDeck.app`) | `R` | — |
| Guard mode on/off | `G` | — |
| Voice assistant on/off | `V` | — |
| Clean HUD / fullscreen / controls | `Tab` / `F` / `?` | — |
| Robot menu / exit | `M` / `Esc` | — / `Menu` |

Stop also works while the Robot menu is open; in its text fields `X` types the
letter, so use the controller there. Switching to another window releases held
driving keys but does not end docking, a move or a patrol. In a browser on a Mac,
releasing `Cmd` also releases them, because the browser does not report a key let
go while `Cmd` was down; press a driving key again to go on.

Run `-input-test` to verify keyboard and gamepad mappings offline (Xbox
controllers pair over Bluetooth on macOS; use `-c keyboard` or `-c gamepad` to
force a mode).

## Platform & Connection Notes

- **Addressing & SSH:** By default `-host <ip>` sets ROS master `<ip>:11311` and
  SSH `root@<ip>` using your existing SSH keys/agent (override with `-r`, `-ssh`,
  `-no-ssh`; press `Tab` on the connect screen to scan the LAN). First connect
  adds the host key to `known_hosts` and refuses changed keys.
- **macOS permissions:** Allow **Local Network** access and incoming ROS
  connections in the macOS firewall. `ScoutDeck.app` is ad-hoc signed, not notarized.
- **Windows firewall:** Allow incoming ROS callbacks on your trusted private
  network (`-ssh` uses Windows OpenSSH Client).
- **Headless / API-only:** Run `-headless` (requires `-api`, default
  `127.0.0.1:8765`; pass `-api off` to disable both API and web UI).

## Tests

```sh
make vet
make test
```

Offline tests use synthetic inputs and loopback mocks (see
[AGENT_API.md](AGENT_API.md)). To also record a short clip with the real
`ffmpeg` on `PATH`, run
`SCOUTDECK_FFMPEG_TEST=1 go test -run TestRecorderWithRealFFmpeg .`
(in PowerShell, set `$env:SCOUTDECK_FFMPEG_TEST = "1"` first).

## Local Data

Settings, saved host/routes/events, and the `0600` `api-token` live in your OS
config directory (`~/Library/Application Support/ScoutDeck/` on macOS; existing
`Scout/` configs migrate automatically on first run). Override the token with
`SCOUTDECK_API_TOKEN` (legacy `SCOUT_API_TOKEN` is also supported). Captures,
logs, keys, local binaries and `.env` files are gitignored.

## Provenance

Based on [Shell-Company/go-scout](https://github.com/Shell-Company/go-scout).
The vendored [goroslib](third_party/goroslib) copy includes transport and
cancellation fixes under its [MIT license](third_party/goroslib/LICENSE).
