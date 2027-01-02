package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/api"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/proxy"
)

func TestServerMarksOwnerAuthBeforeStrippingCookiesForProxy(t *testing.T) {
	rooms := agentTestRooms{}
	agents, err := agent.New(rooms, "http://cdp.example.test/room/")
	if err != nil {
		t.Fatal(err)
	}
	defer agents.Shutdown()

	var seenOwnerAuth bool
	var seenCookieHeader string
	proxySpy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenOwnerAuth = proxy.IsOwnerAuthenticated(r.Context())
		seenCookieHeader = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
	})

	cfg := &config.Server{Admin: config.Admin{
		PathPrefix: "",
		AuthMode:   "form",
		Username:   testOwner,
		Password:   testPassword,
	}}
	manager := New(api.New(rooms, nil, agents), &config.Room{PathPrefix: "/room/"}, cfg, proxySpy, agents)
	srv := httptest.NewServer(manager.router)
	defer srv.Close()

	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	h := &adminHarness{
		manager:   manager,
		server:    srv,
		client:    client,
		prefix:    "",
		loginURL:  "/auth/login",
		logoutURL: "/auth/logout",
	}

	// Unauthenticated request: IsOwnerAuthenticated == false
	res, body := h.request(t, "GET", "/room/work/", "", nil, nil)
	expectStatus(t, res, http.StatusOK, body)
	if seenOwnerAuth {
		t.Fatal("unauthenticated request should not be marked owner-authenticated")
	}

	// Authenticated Owner request: IsOwnerAuthenticated == true AND Owner cookie stripped!
	cookie := h.login(t, "/")
	res, body = h.request(t, "GET", "/room/work/", "", nil, cookie)
	expectStatus(t, res, http.StatusOK, body)
	if !seenOwnerAuth {
		t.Fatal("authenticated Owner request was not marked owner-authenticated in proxy context")
	}
	if seenCookieHeader != "" {
		t.Fatalf("Owner cookie leaked to proxy handler: %q", seenCookieHeader)
	}
}
