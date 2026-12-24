package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/agent"
)

func TestPairingSetsSessionOnlyForTheRightToken(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := Handler("secret-token-0123456789abcdef0123456789", nil, api)
	post := func(body string, hdr map[string]string, remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/web/pair", strings.NewReader(body))
		if remote != "" {
			r.RemoteAddr = remote
		}
		r.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	same := map[string]string{"Sec-Fetch-Site": "same-origin", "X-Forwarded-Proto": "https"}
	if w := post(`{"token":"wrong"}`, same, "127.0.0.1:1234"); w.Code != 401 || len(w.Result().Cookies()) != 0 {
		t.Fatal("wrong token", w.Code)
	}
	if w := post(`{"token":"secret-token-0123456789abcdef0123456789"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}, "127.0.0.1:1234"); w.Code != 403 {
		t.Fatal("cross-site pairing", w.Code)
	}
	if w := post(`{"token":"secret-token-0123456789abcdef0123456789"}`, same, "192.0.2.10:1234"); w.Code != 204 || len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].Secure {
		t.Fatal("non-loopback peer must not be able to spoof X-Forwarded-Proto")
	}
	w := post(`{"token":"secret-token-0123456789abcdef0123456789"}`, same, "127.0.0.1:1234")
	if w.Code != 204 {
		t.Fatal("pair", w.Code)
	}
	c := w.Result().Cookies()
	if len(c) != 1 || c[0].Name != agent.SessionCookie || c[0].Value != agent.SessionValue("secret-token-0123456789abcdef0123456789") ||
		!c[0].HttpOnly || !c[0].Secure || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie %+v", c)
	}
}

func TestStaticAppAndAPIRouting(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := Handler("t", nil, api)
	for path, want := range map[string]int{"/": 200, "/app.js": 200, "/app.css": 200, "/manifest.webmanifest": 200, "/v1/status": 299} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s: %d", path, w.Code)
		}
		if path == "/" && !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Error("missing CSP")
		}
	}
}

func TestOneTimeCodePairsOnceAndExpires(t *testing.T) {
	now := time.Now()
	codes := &OneTimeCodes{now: func() time.Time { return now }}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := Handler("long-secret-token-0123456789abcdef", codes, api)
	post := func(code string) int {
		r := httptest.NewRequest("POST", "/web/pair", strings.NewReader(`{"token":"`+code+`"}`))
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	code, _ := codes.New()
	if c := post(code[:3] + " " + code[3:]); c != 204 {
		t.Fatal("code with a space", c)
	}
	if c := post(code); c != 401 {
		t.Fatal("code reused", c)
	}
	code, _ = codes.New()
	now = now.Add(CodeLifetime + time.Second)
	if c := post(code); c != 401 {
		t.Fatal("expired code accepted", c)
	}
	now = time.Now()
	codes.now = func() time.Time { return now }
	code, _ = codes.New()
	for i := 0; i < codeMaxFails; i++ {
		post("000000")
		if code == "000000" {
			t.Skip("unlucky code")
		}
	}
	if c := post(code); c != 401 {
		t.Fatal("code survived too many wrong guesses", c)
	}
	if c := post("long-secret-token-0123456789abcdef"); c != 204 {
		t.Fatal("full token stopped working", c)
	}
}

// Runs the page's keyboard section in Node with a stub page around it.
func TestReleasingCmdReleasesTheDrivingKeys(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	page, err := os.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	_, keys, ok := strings.Cut(string(page), "// ---------- Keyboard ----------")
	keys, _, end := strings.Cut(keys, "// ---------- Gamepad")
	if !ok || !end {
		t.Fatal("app.js has no keyboard section")
	}
	const run = `
const page = (platform) => {
  const on = {}, state = { keys: new Set() }, talk = { active: false };
  const talkStart = () => { talk.active = talk.byKey = true; talk.started = Date.now(); }, talkStop = () => { talk.active = false; };
  const none = () => {}, El = class {};
  new Function("window", "navigator", "setInterval", "HTMLInputElement", "HTMLSelectElement", "state", "talk", "talkStart", "talkStop", "TALK_LIMIT", "$",
    "stopAll", "toggleDock", "snapshot", "toggleRec", "toggleGuard", "setSpeed", "light", process.env.KEYS)(
    { addEventListener: (type, f) => { on[type] = f; } }, { platform }, none, El, El, state, talk, talkStart, talkStop, 1e9, () => ({ hidden: true }),
    none, none, none, none, none, none, none);
  const send = (type) => (key, more) => on[type]({ key, timeStamp: 0, preventDefault: none, ...more });
  return { down: send("keydown"), up: send("keyup"), talk, driving: () => [...state.keys].join(" ") };
};
const is = (what, got, want) => { if (got !== want) { console.log(what + ": got '" + got + "', want '" + want + "'"); process.exitCode = 1; } };

const mac = page("MacIntel");
mac.down("w"); mac.down("ArrowLeft"); mac.down("t"); mac.down("Meta", { metaKey: true });
is("Cmd is down", mac.driving(), "w arrowleft");
mac.up("Meta");
is("Cmd was released", mac.driving(), "");
is("talking goes on", mac.talk.active, true);
mac.down("w", { repeat: true });
is("still held, so it repeats", mac.driving(), "w");
mac.up("w");
is("released", mac.driving(), "");

const pc = page("Win32");
pc.down("w"); pc.down("Meta", { metaKey: true }); pc.up("Meta");
is("not a Mac", pc.driving(), "w");
`
	cmd := exec.Command(node, "-e", run)
	cmd.Env = append(os.Environ(), "KEYS="+keys)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
