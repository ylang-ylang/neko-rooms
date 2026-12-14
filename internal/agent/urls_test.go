package agent

import (
	"crypto/tls"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicRoomURLAndDiscoveryUseTheSamePrefix(t *testing.T) {
	for _, test := range []struct {
		name, configured, forwarded, proto, host, want string
		tls                                            bool
	}{
		{name: "request", want: "http://internal.example/rooms/stable/"},
		{name: "TLS", tls: true, want: "https://internal.example/rooms/stable/"},
		{name: "x-forwarded", proto: "https, http", host: "cdp.example.test:9443, internal", want: "https://cdp.example.test:9443/rooms/stable/"},
		{name: "Forwarded", forwarded: `for=192.0.2.1;proto=https;host="cdp.example.test:9443"`, want: "https://cdp.example.test:9443/rooms/stable/"},
		{name: "configured", configured: "http://cdp.example.test/rooms/", proto: "https", host: "ignored.example", want: "http://cdp.example.test/rooms/stable/"},
		{name: "configured proxy prefix", configured: "https://cdp.example.test/cdp/rooms", want: "https://cdp.example.test/cdp/rooms/stable/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, err := New(nil, test.configured)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Shutdown()
			r := httptest.NewRequest("GET", "http://internal.example/rooms/stable/json/version", nil)
			if test.tls {
				r.TLS = &tls.ConnectionState{}
			}
			r.Header.Set("Forwarded", test.forwarded)
			r.Header.Set("X-Forwarded-Proto", test.proto)
			r.Header.Set("X-Forwarded-Host", test.host)
			base, err := manager.roomURL(r, "stable")
			if err != nil || base.String() != test.want {
				t.Fatalf("room URL %v: %v, want %s", base, err, test.want)
			}
			version := map[string]any{"webSocketDebuggerUrl": "ws://internal-container:9222/devtools/browser/existing"}
			if err := rewriteDebuggerURLs(version, base); err != nil {
				t.Fatal(err)
			}
			wantWS := "ws" + strings.TrimPrefix(test.want, "http") + "devtools/browser/existing"
			if version["webSocketDebuggerUrl"] != wantWS {
				t.Fatalf("HTTP/WS public routes differ: %v, want %s", version, wantWS)
			}
		})
	}
}

func TestInvalidPublicURLFailsExplicitly(t *testing.T) {
	for _, value := range []string{"cdp.example/rooms/", "ftp://cdp.example/rooms/", "http://", "http://user:password@cdp.example/rooms/", "http://cdp.example/rooms/?key=secret", "http://cdp.example/rooms/#secret", "://bad"} {
		if manager, err := New(nil, value); err == nil {
			manager.Shutdown()
			t.Errorf("accepted invalid public prefix %q", value)
		}
	}
}

func TestApprovalURLMatchesPublicPrefixAndAdminPrefix(t *testing.T) {
	for _, test := range []struct {
		name, configured, adminPrefix, proto, host, room, want string
	}{
		{
			name: "forwarded https with /manage",
			adminPrefix: "/manage", proto: "https", host: "neko.cn.csylang.uk", room: "ylangs",
			want: "https://neko.cn.csylang.uk/manage/?agent=ylangs",
		},
		{
			name: "lan http with /manage/",
			adminPrefix: "/manage/", proto: "http", host: "192.168.202.11:22222", room: "work",
			want: "http://192.168.202.11:22222/manage/?agent=work",
		},
		{
			name: "root admin prefix",
			adminPrefix: "/", proto: "https", host: "neko.example", room: "stable",
			want: "https://neko.example/?agent=stable",
		},
		{
			name: "configured proxy prefix with /manage",
			configured: "https://cdp.example.test/cdp/rooms", adminPrefix: "/manage", room: "my.room-1",
			want: "https://cdp.example.test/cdp/manage/?agent=my.room-1",
		},
		{
			name: "configured /rooms/ with nested admin prefix",
			configured: "https://cdp.example.test/rooms/", adminPrefix: "/nested/owner", room: "stable",
			want: "https://cdp.example.test/nested/owner/?agent=stable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, err := New(nil, test.configured, test.adminPrefix)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Shutdown()
			r := httptest.NewRequest("POST", "http://internal.example/rooms/"+test.room+"/agent/requests", nil)
			if test.proto != "" {
				r.Header.Set("X-Forwarded-Proto", test.proto)
			}
			if test.host != "" {
				r.Header.Set("X-Forwarded-Host", test.host)
			}
			base, err := manager.roomURL(r, test.room)
			if err != nil {
				t.Fatal(err)
			}
			if got := manager.approvalURLFromRoomBase(base, test.room); got != test.want {
				t.Fatalf("approvalURL = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUnifiedRoomURLMatchesPublicPrefixAndRoomPathPrefix(t *testing.T) {
	for _, test := range []struct {
		name, configured, roomPrefix, proto, host, room, want, wantApproval string
	}{
		{
			name: "truenas production /room/ prefix with canonical public_url",
			configured: "https://neko.cn.csylang.uk/room/", roomPrefix: "/room/", room: "ylangs",
			want:         "https://neko.cn.csylang.uk/room/ylangs/",
			wantApproval: "https://neko.cn.csylang.uk/manage/?agent=ylangs",
		},
		{
			name: "truenas production /room/ prefix normalizes legacy /rooms/ public_url",
			configured: "https://neko.cn.csylang.uk/rooms/", roomPrefix: "/room/", room: "ylangs",
			want:         "https://neko.cn.csylang.uk/room/ylangs/",
			wantApproval: "https://neko.cn.csylang.uk/manage/?agent=ylangs",
		},
		{
			name: "forwarded https with /room",
			roomPrefix: "/room", proto: "https", host: "neko.cn.csylang.uk", room: "work",
			want:         "https://neko.cn.csylang.uk/room/work/",
			wantApproval: "https://neko.cn.csylang.uk/manage/?agent=work",
		},
		{
			name: "lan http with /room/",
			roomPrefix: "/room/", proto: "http", host: "192.168.202.11:22222", room: "work",
			want:         "http://192.168.202.11:22222/room/work/",
			wantApproval: "http://192.168.202.11:22222/manage/?agent=work",
		},
		{
			name: "root room path prefix",
			roomPrefix: "/", proto: "https", host: "neko.example", room: "stable",
			want:         "https://neko.example/stable/",
			wantApproval: "https://neko.example/manage/?agent=stable",
		},
		{
			name: "configured proxy prefix with canonical /room",
			configured: "https://cdp.example.test/cdp/room", roomPrefix: "/room", room: "my.room-1",
			want:         "https://cdp.example.test/cdp/room/my.room-1/",
			wantApproval: "https://cdp.example.test/cdp/manage/?agent=my.room-1",
		},
		{
			name: "configured proxy prefix with legacy /rooms normalized to /room",
			configured: "https://cdp.example.test/cdp/rooms", roomPrefix: "/room", room: "my.room-1",
			want:         "https://cdp.example.test/cdp/room/my.room-1/",
			wantApproval: "https://cdp.example.test/cdp/manage/?agent=my.room-1",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, err := NewWithOptions(nil, Options{
				PublicURL:       test.configured,
				AdminPathPrefix: "/manage",
				RoomPathPrefix:  test.roomPrefix,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Shutdown()
			r := httptest.NewRequest("POST", "http://internal.example/room/"+test.room+"/agent/requests", nil)
			if test.proto != "" {
				r.Header.Set("X-Forwarded-Proto", test.proto)
			}
			if test.host != "" {
				r.Header.Set("X-Forwarded-Host", test.host)
			}
			base, err := manager.roomURL(r, test.room)
			if err != nil {
				t.Fatal(err)
			}
			if base.String() != test.want {
				t.Fatalf("roomURL = %q, want %q", base.String(), test.want)
			}
			if got := manager.viewerURLFromRoomBase(base, test.room); got != test.want {
				t.Fatalf("viewerURLFromRoomBase = %q, want %q", got, test.want)
			}
			if got := manager.viewerURLFromCDPURL(base.String(), test.room); got != test.want {
				t.Fatalf("viewerURLFromCDPURL = %q, want %q", got, test.want)
			}
			if got := manager.approvalURLFromRoomBase(base, test.room); got != test.wantApproval {
				t.Fatalf("approvalURLFromRoomBase = %q, want %q", got, test.wantApproval)
			}
			version := map[string]any{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/existing",
				"devtoolsFrontendUrl":  "/devtools/inspector.html?ws=127.0.0.1:9222/devtools/page/p1",
			}
			if err := rewriteDebuggerURLs(version, base); err != nil {
				t.Fatal(err)
			}
			wantWS := "ws" + strings.TrimPrefix(test.want, "http") + "devtools/browser/existing"
			if version["webSocketDebuggerUrl"] != wantWS {
				t.Fatalf("webSocketDebuggerUrl = %q, want %q", version["webSocketDebuggerUrl"], wantWS)
			}
		})
	}

	// Relative fallback when CDP URL has no host
	manager, err := NewWithOptions(nil, Options{RoomPathPrefix: "/room/"})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Shutdown()
	if got := manager.viewerURLFromCDPURL("/rooms/stable/", "stable"); got != "/room/stable/" {
		t.Fatalf("relative viewerURLFromCDPURL = %q, want /room/stable/", got)
	}
}
