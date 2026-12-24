package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/control"
)

func testAPI() *API {
	return &API{Token: "test-secret", Control: &control.Controller{}, Media: &control.Media{}, Status: func() any { return map[string]bool{"ok": true} }, Action: func(context.Context, string, int) error { return errors.New("service rejected request") }, Shutdown: func() {}}
}
func request(a *API, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

func TestAuthAndDriveValidation(t *testing.T) {
	a := testAPI()
	for _, tc := range []struct {
		body, token string
		status      int
	}{
		{`{"linear_y":0.2,"ttl_ms":100}`, "", 401},
		{`{"linear_y":0.2,"ttl_ms":100}`, "wrong", 401},
		{`{"linear_y":0.2,"ttl_ms":100}`, a.Token, 200},
		{`{"linear_y":2}`, a.Token, 409},
		{`{"ttl_ms":501}`, a.Token, 409},
		{`{"linear_yy":0.2}`, a.Token, 400},
		{`{} {}`, a.Token, 400},
	} {
		if got := request(a, "POST", "/v1/drive", tc.body, tc.token).Code; got != tc.status {
			t.Fatalf("%s: %d", tc.body, got)
		}
	}
	r := httptest.NewRequest("POST", "/v1/stop", nil)
	r.Header.Set("Authorization", "Bearer "+a.Token)
	r.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	if got := request(a, "GET", "/v1/stop", "", a.Token).Code; got != http.StatusMethodNotAllowed {
		t.Fatal(got)
	}
}

func TestScreenshotAndServiceFailure(t *testing.T) {
	a := testAPI()
	if got := request(a, "GET", "/v1/screenshot.jpg", "", a.Token).Code; got != 503 {
		t.Fatal(got)
	}
	a.Media.PutFrame([]byte{1, 2, 3})
	w := request(a, "GET", "/v1/screenshot.jpg", "", a.Token)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), []byte{1, 2, 3}) {
		t.Fatal(w.Code, w.Body)
	}
	w = request(a, "POST", "/v1/home", "", a.Token)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "service rejected") {
		t.Fatal("service failure hidden", w.Code, w.Body)
	}
}

func testWAV() []byte {
	w := make([]byte, 48)
	copy(w, "RIFF")
	binary.LittleEndian.PutUint32(w[4:], 40)
	copy(w[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(w[16:], 16)
	binary.LittleEndian.PutUint16(w[20:], 1)
	binary.LittleEndian.PutUint16(w[22:], 1)
	binary.LittleEndian.PutUint32(w[24:], 16000)
	binary.LittleEndian.PutUint32(w[28:], 32000)
	binary.LittleEndian.PutUint16(w[32:], 2)
	binary.LittleEndian.PutUint16(w[34:], 16)
	copy(w[36:], "data")
	binary.LittleEndian.PutUint32(w[40:], 4)
	return w
}

func TestWAVValidation(t *testing.T) {
	w := testWAV()
	if pcm, err := PCM16Mono(w); err != nil || len(pcm) != 4 {
		t.Fatal(err)
	}
	for _, index := range []int{0, 4, 8, 20, 22, 24, 28, 32, 34, 40} {
		bad := append([]byte(nil), w...)
		bad[index] ^= 0xff
		if _, err := PCM16Mono(bad); err == nil {
			t.Fatal("accepted corrupt WAV at", index)
		}
	}
	for n := 0; n < len(w); n++ {
		if _, err := PCM16Mono(w[:n]); err == nil {
			t.Fatal("accepted truncated WAV", n)
		}
	}
	for _, dest := range []string{"-oProxyCommand=bad", "root@host;id", "root@$(id)", "root@host\ncommand"} {
		if _, err := NewSSHAudio(dest); err == nil {
			t.Fatal(dest)
		}
	}
}

func TestDockOperationAPI(t *testing.T) {
	a := testAPI()
	a.StartDock = func(seconds int) (any, error) {
		if seconds != 20 {
			t.Errorf("timeout %d", seconds)
		}
		return map[string]any{"state": "starting", "active": true}, nil
	}
	a.DockStatus = func() any { return map[string]string{"state": "searching"} }
	a.Stop = func(context.Context) error { return errors.New("native cancel failed") }
	a.Drive = func(control.Motion, time.Duration) error { return errors.New("docking owns movement") }
	for _, path := range []string{"/v1/dock", "/v1/home"} {
		w := request(a, "POST", path, `{"timeout_seconds":20}`, a.Token)
		if w.Code != 202 || !strings.Contains(w.Body.String(), "starting") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if w := request(a, "POST", "/v1/dock", `{"timeout_seconds":601}`, a.Token); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/v1/dock", "", a.Token); w.Code != 200 || !strings.Contains(w.Body.String(), "searching") {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(a, "POST", "/v1/drive", `{"linear_y":0.1}`, a.Token); w.Code != 409 {
		t.Fatal(w.Code)
	}
	for _, path := range []string{"/v1/stop", "/v1/dock/cancel"} {
		if w := request(a, "POST", path, "", a.Token); w.Code != 502 {
			t.Fatal(w.Code)
		}
	}
	a.StartDock = func(int) (any, error) { return nil, errors.New("already active") }
	if w := request(a, "POST", "/v1/dock", `{}`, a.Token); w.Code != 409 {
		t.Fatal(w.Code)
	}
}

func TestWebSessionCookie(t *testing.T) {
	a := testAPI()
	call := func(method, path, cookie string, hdr map[string]string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"command":4}`))
		r.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w.Code
	}
	good := SessionValue(a.Token)
	if c := call("GET", "/v1/status", good, map[string]string{"Origin": "https://mac.example.ts.net"}); c != 200 {
		t.Fatal("cookie GET", c)
	}
	if c := call("GET", "/v1/status", "forged", nil); c != 401 {
		t.Fatal("forged cookie", c)
	}
	if c := call("POST", "/v1/stop", good, map[string]string{"Sec-Fetch-Site": "cross-site"}); c != 403 {
		t.Fatal("cross-site POST", c)
	}
	if c := call("POST", "/v1/stop", good, nil); c != 403 {
		t.Fatal("POST without origin evidence", c)
	}
	if c := call("POST", "/v1/stop", good, map[string]string{"Sec-Fetch-Site": "same-origin"}); c != 200 {
		t.Fatal("same-origin POST", c)
	}
	if c := call("POST", "/v1/stop", good, map[string]string{"Origin": "http://evil.test"}); c != 403 {
		t.Fatal("origin mismatch", c)
	}
	if c := call("POST", "/v1/shutdown", good, map[string]string{"Sec-Fetch-Site": "same-origin"}); c != 403 {
		t.Fatal("web shutdown", c)
	}

	// Non-loopback peers cannot spoof X-Forwarded-Host or scheme; loopback proxy peers can.
	spoof := httptest.NewRequest("POST", "/v1/stop", nil)
	spoof.RemoteAddr = "192.0.2.50:1234"
	spoof.AddCookie(&http.Cookie{Name: SessionCookie, Value: good})
	spoof.Header.Set("Origin", "https://mac.example.ts.net")
	spoof.Header.Set("X-Forwarded-Host", "mac.example.ts.net")
	spoof.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, spoof)
	if w.Code != 403 {
		t.Fatalf("spoofed forwarded host accepted from remote peer: %d", w.Code)
	}
	proxied := spoof.Clone(spoof.Context())
	proxied.RemoteAddr = "127.0.0.1:54321"
	w = httptest.NewRecorder()
	a.Handler().ServeHTTP(w, proxied)
	if w.Code != 200 {
		t.Fatalf("loopback tailscale proxy origin rejected: %d", w.Code)
	}
	wrongScheme := proxied.Clone(proxied.Context())
	wrongScheme.Header.Set("Origin", "http://mac.example.ts.net")
	w = httptest.NewRecorder()
	a.Handler().ServeHTTP(w, wrongScheme)
	if w.Code != 403 {
		t.Fatalf("scheme downgrade accepted: %d", w.Code)
	}
}

func TestWebDriveOnlyForSessionRequests(t *testing.T) {
	a := testAPI()
	var token, web int
	a.Drive = func(control.Motion, time.Duration) error { token++; return nil }
	drive := func(session bool) int {
		r := httptest.NewRequest("POST", "/v1/drive", strings.NewReader(`{"linear_y":0.1}`))
		r.Header.Set("Content-Type", "application/json")
		if session {
			r.AddCookie(&http.Cookie{Name: SessionCookie, Value: SessionValue(a.Token)})
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		} else {
			r.Header.Set("Authorization", "Bearer "+a.Token)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if drive(true) != 200 || token != 1 {
		t.Fatal("session drive without WebDrive", token)
	}
	a.WebDrive = func(control.Motion, time.Duration) error { web++; return nil }
	if drive(true) != 200 || drive(false) != 200 || token != 2 || web != 1 {
		t.Fatal("wrong handler", token, web)
	}
}
