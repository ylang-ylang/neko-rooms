package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRoomNotFoundReturns404WithHTMLBody(t *testing.T) {
	for _, tc := range []struct {
		name        string
		waitEnabled bool
		wantSnippet string
	}{
		{
			name:        "wait disabled",
			waitEnabled: false,
			wantSnippet: `<meta http-equiv="refresh" content="60">`,
		},
		{
			name:        "wait enabled",
			waitEnabled: true,
			wantSnippet: `fetch("?wait")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm := New(nil, tc.waitEnabled)
			req := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/nonexistent/", nil)
			rec := httptest.NewRecorder()

			pm.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("expected status %d, got %d", http.StatusNotFound, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Fatalf("expected text/html Content-Type, got %q", ct)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "Room not found!") {
				t.Fatalf("expected Room not found! HTML body, got: %s", body)
			}
			if !strings.Contains(body, tc.wantSnippet) {
				t.Fatalf("expected body to contain %q, got: %s", tc.wantSnippet, body)
			}
		})
	}
}

func TestOtherLobbyStatesKeep200Status(t *testing.T) {
	pm := New(nil, false)
	pm.handlers.Insert("/room/stopped", &entry{id: "1", running: false, ready: false})
	pm.handlers.Insert("/room/paused", &entry{id: "2", running: false, paused: true})
	pm.handlers.Insert("/room/starting", &entry{id: "3", running: true, ready: false})
	pm.handlers.Insert("/room/ready", &entry{id: "4", running: true, ready: true, handler: nil})

	cases := []struct {
		path      string
		wantTitle string
	}{
		{path: "/room/stopped/", wantTitle: "Room is not running!"},
		{path: "/room/paused/", wantTitle: "Room is paused!"},
		{path: "/room/starting/", wantTitle: "Room is not ready, yet!"},
		{path: "/room/ready/", wantTitle: "Room is ready!"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://neko.example.test"+tc.path, nil)
			rec := httptest.NewRecorder()
			pm.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s: expected status 200, got %d", tc.path, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), tc.wantTitle) {
				t.Fatalf("%s: expected body to contain %q, got: %s", tc.path, tc.wantTitle, rec.Body.String())
			}
		})
	}
}
