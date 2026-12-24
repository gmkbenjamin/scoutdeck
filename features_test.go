package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOfflineOK(t *testing.T) {
	for path, ok := range map[string]bool{
		"/v1/status": true, "/v1/events": true, "/v1/events/0123456789abcdef.jpg": true, "/v1/guard": true, "/v1/routes": true,
		"/v1/move": false, "/v1/drive": false, "/v1/camera": false, "/v1/record/start": false,
	} {
		if offlineOK(path) != ok {
			t.Errorf("%s: want %v", path, ok)
		}
	}
}

func postJSON(t *testing.T, h http.Handler, path, body string) string {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("%s %s: %d %s", path, body, w.Code, w.Body)
	}
	return w.Body.String()
}

func TestGuardValuesOutOfRange(t *testing.T) {
	a := newTestApp(t)
	mux := http.NewServeMux()
	a.registerFeatures(mux)
	for _, tc := range []struct {
		body                  string
		sensitivity, cooldown int
	}{
		{`{"sensitivity":9,"cooldown":2}`, 5, 5},
		{`{"cooldown":601}`, 5, 600},
		{`{"sensitivity":0,"cooldown":0}`, 3, 30},
		{`{"sensitivity":-1,"cooldown":-1}`, 3, 30},
		{`{"sensitivity":5,"cooldown":120}`, 5, 120},
		{`{"armed":true}`, 5, 120},
	} {
		var got GuardSettings
		if err := json.Unmarshal([]byte(postJSON(t, mux, "/v1/guard", tc.body)), &got); err != nil {
			t.Fatal(err)
		}
		if got.Sensitivity != tc.sensitivity || got.Cooldown != tc.cooldown || got != a.guardSettings() {
			t.Errorf("%s: %+v", tc.body, got)
		}
	}
}

func TestMenuKeepsMessageOfItsTask(t *testing.T) {
	a := newTestApp(t)
	for _, msg := range []string{"No recordings on the robot", ""} {
		m := &robotMenu{}
		m.load(a, "Listing…", func(context.Context) error {
			if msg != "" {
				m.set(msg, false)
			}
			return nil
		})
		waitFor(t, "task ended", func() bool { _, _, s, _ := m.snapshot(); return !m.feature.busy() && s != "Listing…" })
		time.Sleep(20 * time.Millisecond)
		if _, _, got, _ := m.snapshot(); got != msg {
			t.Errorf("%q, want %q", got, msg)
		}
	}
}
