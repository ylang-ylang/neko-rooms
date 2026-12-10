package room

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestLocalStorageCaptureScopesOutProtectedExtensionTargets(t *testing.T) {
	for _, failWebAttach := range []bool{false, true} {
		t.Run(map[bool]string{false: "native multi-page mixture", true: "web attach failure remains fatal"}[failWebAttach], func(t *testing.T) {
			attached := []string{}
			streamClosed := make(chan struct{})
			manager := &RoomManagerCtx{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/json/version" {
					json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				defer close(streamClosed)
				for {
					var request struct {
						ID      int             `json:"id"`
						Method  string          `json:"method"`
						Session string          `json:"sessionId"`
						Params  json.RawMessage `json:"params"`
					}
					if conn.ReadJSON(&request) != nil {
						return
					}
					result := any(map[string]any{})
					failure := false
					switch request.Method {
					case "Target.getBrowserContexts":
						result = map[string]any{"browserContextIds": []string{}}
					case "Target.getTargets":
						result = map[string]any{"targetInfos": []any{
							map[string]any{"targetId": "extension", "type": "page", "url": "chrome-extension://protected-extension/options.html", "attached": false},
							map[string]any{"targetId": "blank", "type": "page", "url": "about:blank", "attached": false},
							map[string]any{"targetId": "chrome", "type": "page", "url": "chrome://newtab/", "attached": false},
							map[string]any{"targetId": "web", "type": "page", "url": "https://private.example/account?private-query", "attached": true},
						}}
					case "Target.attachToTarget":
						var params struct {
							ID string `json:"targetId"`
						}
						json.Unmarshal(request.Params, &params)
						attached = append(attached, params.ID)
						failure = params.ID == "extension" || (params.ID == "web" && failWebAttach)
						result = map[string]string{"sessionId": params.ID}
					case "Page.getFrameTree":
						origin := "https://private.example"
						if request.Session == "blank" {
							origin = "https://inherited-popup.example"
						}
						if request.Session == "chrome" {
							origin = "://"
						}
						result = map[string]any{"frameTree": map[string]any{"frame": map[string]string{"id": request.Session, "securityOrigin": origin}}}
					case "Storage.getStorageKeyForFrame":
						result = map[string]string{"storageKey": request.Session + "-storage-key"}
					case "DOMStorage.getDOMStorageItems":
						result = map[string]any{"entries": [][]string{{"identity", "buffered-marker"}}}
					}
					response := map[string]any{"id": request.ID, "result": result}
					if failure {
						response = map[string]any{"id": request.ID, "error": map[string]any{"code": -32000, "message": "Not allowed: private-query must not appear in API errors"}}
					}
					if conn.WriteJSON(response) != nil {
						return
					}
				}
			}))
			defer server.Close()
			manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			pages, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
			<-streamClosed // Synchronize observations with the websocket handler.
			if failWebAttach {
				if err == nil || !strings.Contains(err.Error(), "Target.attachToTarget") || strings.Contains(err.Error(), "private-query") {
					t.Fatal("a required web attach failure was hidden or exposed private protocol details")
				}
			} else {
				if err != nil || len(pages) != 3 {
					t.Fatalf("protected extension page prevented web storage capture: %v", err)
				}
				if len(pages[0].Entries) == 0 || len(pages[2].Entries) == 0 || len(pages[1].Entries) != 0 {
					t.Fatal("inherited about:blank or existing-attached web page storage was lost")
				}
			}
			for _, id := range attached {
				if id == "extension" {
					t.Fatal("capture attempted debugger attachment outside its web-storage scope")
				}
			}
		})
	}
}

func startFakeRestoreServer(t *testing.T) (*RoomManagerCtx, *[]string, *map[string]string, *int) {
	t.Helper()
	navigated := []string{}
	fulfilled := map[string]string{}
	createdTargets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/target"})
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		pendingURLs := map[string]string{}
		nextReq := 0
		for {
			var request struct {
				ID      int             `json:"id"`
				Method  string          `json:"method"`
				Session string          `json:"sessionId"`
				Params  json.RawMessage `json:"params"`
			}
			if conn.ReadJSON(&request) != nil {
				return
			}
			switch request.Method {
			case "Target.createTarget":
				createdTargets++
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]string{"targetId": "restore-target"}}) != nil {
					return
				}
			case "Target.attachToTarget":
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]string{"sessionId": "restore-session"}}) != nil {
					return
				}
			case "Page.enable", "Fetch.enable", "Target.closeTarget":
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]any{}}) != nil {
					return
				}
			case "Page.navigate":
				var params struct {
					URL string `json:"url"`
				}
				json.Unmarshal(request.Params, &params)
				navigated = append(navigated, params.URL)
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]string{"frameId": "root"}}) != nil {
					return
				}
				nextReq++
				reqID := "req-root"
				pendingURLs[reqID] = params.URL
				if conn.WriteJSON(map[string]any{
					"method":    "Fetch.requestPaused",
					"sessionId": request.Session,
					"params": map[string]any{
						"requestId": reqID,
						"request":   map[string]string{"url": params.URL},
					},
				}) != nil {
					return
				}
			case "Fetch.fulfillRequest":
				var params struct {
					RequestID string `json:"requestId"`
					Body      string `json:"body"`
				}
				json.Unmarshal(request.Params, &params)
				decoded, _ := base64.StdEncoding.DecodeString(params.Body)
				htmlBody := string(decoded)
				url := pendingURLs[params.RequestID]
				fulfilled[url] = htmlBody
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]any{}}) != nil {
					return
				}
				// Drive child iframe fetches embedded in the fulfilled document.
				rest := htmlBody
				for {
					idx := strings.Index(rest, `<iframe src="`)
					if idx < 0 {
						break
					}
					rest = rest[idx+len(`<iframe src="`):]
					end := strings.Index(rest, `"`)
					if end < 0 {
						break
					}
					childURL := rest[:end]
					rest = rest[end+1:]
					nextReq++
					childReqID := "req-child-" + childURL
					pendingURLs[childReqID] = childURL
					if conn.WriteJSON(map[string]any{
						"method":    "Fetch.requestPaused",
						"sessionId": request.Session,
						"params": map[string]any{
							"requestId": childReqID,
							"request":   map[string]string{"url": childURL},
						},
					}) != nil {
						return
					}
				}
				delete(pendingURLs, params.RequestID)
				if len(pendingURLs) == 0 {
					if conn.WriteJSON(map[string]any{
						"method":    "Page.loadEventFired",
						"sessionId": request.Session,
						"params":    map[string]any{},
					}) != nil {
						return
					}
				}
			case "Runtime.evaluate":
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]any{"result": map[string]any{"value": true}}}) != nil {
					return
				}
			default:
				if conn.WriteJSON(map[string]any{"id": request.ID, "result": map[string]any{}}) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	manager := &RoomManagerCtx{
		cdpDial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	return manager, &navigated, &fulfilled, &createdTargets
}

func TestLocalStorageCaptureAndRestoreSkipsSandboxedOpaqueIframe(t *testing.T) {
	domStorageRequested := []string{}
	streamClosed := make(chan struct{})
	manager := &RoomManagerCtx{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(streamClosed)
		for {
			var request struct {
				ID      int             `json:"id"`
				Method  string          `json:"method"`
				Session string          `json:"sessionId"`
				Params  json.RawMessage `json:"params"`
			}
			if conn.ReadJSON(&request) != nil {
				return
			}
			var response map[string]any
			switch request.Method {
			case "Target.getBrowserContexts":
				response = map[string]any{"id": request.ID, "result": map[string]any{"browserContextIds": []string{}}}
			case "Target.getTargets":
				response = map[string]any{"id": request.ID, "result": map[string]any{"targetInfos": []any{
					map[string]any{"targetId": "chatgpt", "type": "page", "url": "https://chatgpt.com/"},
					map[string]any{"targetId": "sibling", "type": "iframe", "url": "https://sibling.example/embed"},
					map[string]any{"targetId": "sandboxed", "type": "iframe", "url": "https://cdn.platform.openai.com/sandbox"},
				}}}
			case "Target.attachToTarget":
				var params struct {
					ID string `json:"targetId"`
				}
				json.Unmarshal(request.Params, &params)
				response = map[string]any{"id": request.ID, "result": map[string]string{"sessionId": params.ID}}
			case "Page.getFrameTree":
				switch request.Session {
				case "chatgpt":
					response = map[string]any{"id": request.ID, "result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]string{"id": "chatgpt-frame", "securityOrigin": "https://chatgpt.com"},
						},
					}}
				case "sibling":
					response = map[string]any{"id": request.ID, "result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]string{"id": "sibling-frame", "parentId": "chatgpt-frame", "securityOrigin": "https://sibling.example"},
						},
					}}
				case "sandboxed":
					response = map[string]any{"id": request.ID, "result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]string{"id": "sandboxed-frame", "parentId": "chatgpt-frame", "securityOrigin": "https://cdn.platform.openai.com"},
						},
					}}
				}
			case "Storage.getStorageKeyForFrame":
				var params struct {
					FrameID string `json:"frameId"`
				}
				json.Unmarshal(request.Params, &params)
				if params.FrameID == "sandboxed-frame" {
					response = map[string]any{"id": request.ID, "error": map[string]any{
						"code":    -32000,
						"message": "Frame corresponds to an opaque origin and its storage key cannot be serialized",
					}}
				} else {
					response = map[string]any{"id": request.ID, "result": map[string]string{"storageKey": params.FrameID + "-key"}}
				}
			case "DOMStorage.getDOMStorageItems":
				var params struct {
					StorageID struct {
						Key string `json:"storageKey"`
					} `json:"storageId"`
				}
				json.Unmarshal(request.Params, &params)
				domStorageRequested = append(domStorageRequested, params.StorageID.Key)
				entries := [][]string{{"k", params.StorageID.Key + "-value"}}
				response = map[string]any{"id": request.ID, "result": map[string]any{"entries": entries}}
			}
			if conn.WriteJSON(response) != nil {
				return
			}
		}
	}))
	defer server.Close()
	manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}

	pages, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
	<-streamClosed
	if err != nil {
		t.Fatalf("sandboxed opaque iframe aborted snapshot: %v", err)
	}
	if len(pages) != 1 || len(pages[0].Children) != 2 {
		t.Fatalf("unexpected merged frame topology: pages=%d", len(pages))
	}
	if string(pages[0].Entries) != `[["k","chatgpt-frame-key-value"]]` {
		t.Fatalf("parent localStorage was not captured: %s", string(pages[0].Entries))
	}
	var siblingFrame, sandboxedFrame *cloneFrame
	for _, child := range pages[0].Children {
		switch child.Frame.ID {
		case "sibling-frame":
			siblingFrame = child
		case "sandboxed-frame":
			sandboxedFrame = child
		}
	}
	if siblingFrame == nil || string(siblingFrame.Entries) != `[["k","sibling-frame-key-value"]]` {
		t.Fatalf("sibling iframe localStorage was not captured")
	}
	if sandboxedFrame == nil || sandboxedFrame.Frame.Origin != "://" || len(sandboxedFrame.Entries) != 0 {
		t.Fatalf("sandboxed opaque iframe was not normalized to opaque without entries: %+v", sandboxedFrame)
	}
	for _, key := range domStorageRequested {
		if strings.Contains(key, "sandboxed") {
			t.Fatalf("DOMStorage.getDOMStorageItems was called for opaque iframe: %s", key)
		}
	}

	restoreManager, _, fulfilled, createdTargets := startFakeRestoreServer(t)
	if err := restoreManager.restoreLocalStorage(context.Background(), "target-room:9223", pages); err != nil {
		t.Fatalf("restoreLocalStorage failed with sandboxed opaque iframe: %v", err)
	}
	if *createdTargets != 1 || len(*fulfilled) != 2 {
		t.Fatalf("expected 1 target and 2 restored documents (parent + sibling), got targets=%d docs=%d", *createdTargets, len(*fulfilled))
	}
	var parentHTML, siblingHTML string
	for docURL, body := range *fulfilled {
		if strings.Contains(docURL, "cdn.platform.openai.com") || strings.Contains(body, "cdn.platform.openai.com") {
			t.Fatalf("opaque sandboxed origin leaked into restore documents: url=%s", docURL)
		}
		if strings.HasPrefix(docURL, "https://chatgpt.com/.neko-clone/") {
			parentHTML = body
		}
		if strings.HasPrefix(docURL, "https://sibling.example/.neko-clone/") {
			siblingHTML = body
		}
	}
	if !strings.Contains(parentHTML, "chatgpt-frame-key-value") || !strings.Contains(parentHTML, "let remaining=1;") {
		t.Fatalf("parent restore document missing entries or wrong child count: %s", parentHTML)
	}
	if !strings.Contains(siblingHTML, "sibling-frame-key-value") || !strings.Contains(siblingHTML, "let remaining=0;") {
		t.Fatalf("sibling restore document missing entries: %s", siblingHTML)
	}
}

func TestLocalStorageOpaqueIframeChildHandling(t *testing.T) {
	t.Run("opaque iframe with nested opaque children is skipped", func(t *testing.T) {
		streamClosed := make(chan struct{})
		manager := &RoomManagerCtx{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
				return
			}
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			defer close(streamClosed)
			for {
				var request struct {
					ID      int             `json:"id"`
					Method  string          `json:"method"`
					Session string          `json:"sessionId"`
					Params  json.RawMessage `json:"params"`
				}
				if conn.ReadJSON(&request) != nil {
					return
				}
				var response map[string]any
				switch request.Method {
				case "Target.getBrowserContexts":
					response = map[string]any{"id": request.ID, "result": map[string]any{"browserContextIds": []string{}}}
				case "Target.getTargets":
					response = map[string]any{"id": request.ID, "result": map[string]any{"targetInfos": []any{
						map[string]any{"targetId": "parent", "type": "page", "url": "https://chatgpt.com/"},
					}}}
				case "Target.attachToTarget":
					response = map[string]any{"id": request.ID, "result": map[string]string{"sessionId": "parent"}}
				case "Page.getFrameTree":
					response = map[string]any{"id": request.ID, "result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]string{"id": "parent", "securityOrigin": "https://chatgpt.com"},
							"childFrames": []any{
								map[string]any{
									"frame": map[string]string{"id": "sandbox-outer", "parentId": "parent", "securityOrigin": "https://cdn.platform.openai.com"},
									"childFrames": []any{
										map[string]any{
											"frame": map[string]string{"id": "blank-inner", "parentId": "sandbox-outer", "securityOrigin": "://"},
										},
										map[string]any{
											"frame": map[string]string{"id": "sandbox-inner", "parentId": "sandbox-outer", "securityOrigin": "https://nested.example"},
										},
									},
								},
							},
						},
					}}
				case "Storage.getStorageKeyForFrame":
					var params struct {
						FrameID string `json:"frameId"`
					}
					json.Unmarshal(request.Params, &params)
					if params.FrameID == "sandbox-outer" || params.FrameID == "sandbox-inner" {
						response = map[string]any{"id": request.ID, "error": map[string]any{
							"code":    -32000,
							"message": "Frame corresponds to an opaque origin and its storage key cannot be serialized",
						}}
					} else {
						response = map[string]any{"id": request.ID, "result": map[string]string{"storageKey": "parent-key"}}
					}
				case "DOMStorage.getDOMStorageItems":
					response = map[string]any{"id": request.ID, "result": map[string]any{"entries": [][]string{{"a", "1"}}}}
				}
				if conn.WriteJSON(response) != nil {
					return
				}
			}
		}))
		defer server.Close()
		manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		pages, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
		<-streamClosed
		if err != nil {
			t.Fatalf("nested opaque iframe aborted snapshot: %v", err)
		}
		restoreManager, _, fulfilled, createdTargets := startFakeRestoreServer(t)
		if err := restoreManager.restoreLocalStorage(context.Background(), "target-room:9223", pages); err != nil {
			t.Fatalf("restoreLocalStorage rejected opaque iframe with only opaque children: %v", err)
		}
		if *createdTargets != 1 || len(*fulfilled) != 1 {
			t.Fatalf("expected only parent document to be restored, got targets=%d docs=%d", *createdTargets, len(*fulfilled))
		}
	})

	for _, tc := range []struct {
		name         string
		opaqueOrigin string
		topLevel     bool
	}{
		{name: "explicit opaque iframe with storable child fails fast", opaqueOrigin: "://"},
		{name: "sandboxed https iframe with storable child fails fast", opaqueOrigin: "https://sandbox.example"},
		{name: "top-level sandboxed opaque page with storable child fails fast", opaqueOrigin: "https://sandbox-page.example", topLevel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamClosed := make(chan struct{})
			manager := &RoomManagerCtx{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/json/version" {
					json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				defer close(streamClosed)
				for {
					var request struct {
						ID      int             `json:"id"`
						Method  string          `json:"method"`
						Session string          `json:"sessionId"`
						Params  json.RawMessage `json:"params"`
					}
					if conn.ReadJSON(&request) != nil {
						return
					}
					var response map[string]any
					switch request.Method {
					case "Target.getBrowserContexts":
						response = map[string]any{"id": request.ID, "result": map[string]any{"browserContextIds": []string{}}}
					case "Target.getTargets":
						response = map[string]any{"id": request.ID, "result": map[string]any{"targetInfos": []any{
							map[string]any{"targetId": "root", "type": "page", "url": "https://parent.example/"},
						}}}
					case "Target.attachToTarget":
						response = map[string]any{"id": request.ID, "result": map[string]string{"sessionId": "root"}}
					case "Page.getFrameTree":
						var tree map[string]any
						if tc.topLevel {
							tree = map[string]any{
								"frame": map[string]string{"id": "opaque-frame", "securityOrigin": tc.opaqueOrigin},
								"childFrames": []any{
									map[string]any{"frame": map[string]string{"id": "storable-child", "parentId": "opaque-frame", "securityOrigin": "https://child.example"}},
								},
							}
						} else {
							tree = map[string]any{
								"frame": map[string]string{"id": "parent-frame", "securityOrigin": "https://parent.example"},
								"childFrames": []any{
									map[string]any{
										"frame": map[string]string{"id": "opaque-frame", "parentId": "parent-frame", "securityOrigin": tc.opaqueOrigin},
										"childFrames": []any{
											map[string]any{"frame": map[string]string{"id": "storable-child", "parentId": "opaque-frame", "securityOrigin": "https://child.example"}},
										},
									},
								},
							}
						}
						response = map[string]any{"id": request.ID, "result": map[string]any{"frameTree": tree}}
					case "Storage.getStorageKeyForFrame":
						var params struct {
							FrameID string `json:"frameId"`
						}
						json.Unmarshal(request.Params, &params)
						if params.FrameID == "opaque-frame" {
							response = map[string]any{"id": request.ID, "error": map[string]any{
								"code":    -32000,
								"message": "Frame corresponds to an opaque origin and its storage key cannot be serialized",
							}}
						} else {
							response = map[string]any{"id": request.ID, "result": map[string]string{"storageKey": params.FrameID + "-key"}}
						}
					case "DOMStorage.getDOMStorageItems":
						response = map[string]any{"id": request.ID, "result": map[string]any{"entries": [][]string{{"k", "v"}}}}
					}
					if conn.WriteJSON(response) != nil {
						return
					}
				}
			}))
			defer server.Close()
			manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			pages, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
			<-streamClosed
			if err != nil {
				t.Fatalf("unexpected snapshot error: %v", err)
			}
			restoreManager, _, _, createdTargets := startFakeRestoreServer(t)
			err = restoreManager.restoreLocalStorage(context.Background(), "target-room:9223", pages)
			if err == nil || !strings.Contains(err.Error(), "active opaque frame storage topology cannot be cloned") {
				t.Fatalf("expected opaque topology failure on restore, got: %v", err)
			}
			if *createdTargets != 0 {
				t.Fatalf("restore created target before validating opaque frame topology")
			}
		})
	}

	t.Run("top-level sandboxed opaque page without storable children is skipped", func(t *testing.T) {
		streamClosed := make(chan struct{})
		manager := &RoomManagerCtx{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
				return
			}
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			defer close(streamClosed)
			for {
				var request struct {
					ID      int             `json:"id"`
					Method  string          `json:"method"`
					Session string          `json:"sessionId"`
					Params  json.RawMessage `json:"params"`
				}
				if conn.ReadJSON(&request) != nil {
					return
				}
				var response map[string]any
				switch request.Method {
				case "Target.getBrowserContexts":
					response = map[string]any{"id": request.ID, "result": map[string]any{"browserContextIds": []string{}}}
				case "Target.getTargets":
					response = map[string]any{"id": request.ID, "result": map[string]any{"targetInfos": []any{
						map[string]any{"targetId": "sandbox-page", "type": "page", "url": "https://sandbox-page.example/"},
					}}}
				case "Target.attachToTarget":
					response = map[string]any{"id": request.ID, "result": map[string]string{"sessionId": "sandbox-page"}}
				case "Page.getFrameTree":
					response = map[string]any{"id": request.ID, "result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]string{"id": "sandbox-page", "securityOrigin": "https://sandbox-page.example"},
						},
					}}
				case "Storage.getStorageKeyForFrame":
					response = map[string]any{"id": request.ID, "error": map[string]any{
						"code":    -32000,
						"message": "Frame corresponds to an opaque origin and its storage key cannot be serialized",
					}}
				}
				if conn.WriteJSON(response) != nil {
					return
				}
			}
		}))
		defer server.Close()
		manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		pages, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
		<-streamClosed
		if err != nil {
			t.Fatalf("top-level sandboxed opaque page aborted snapshot: %v", err)
		}
		restoreManager, _, _, createdTargets := startFakeRestoreServer(t)
		if err := restoreManager.restoreLocalStorage(context.Background(), "target-room:9223", pages); err != nil {
			t.Fatalf("restoreLocalStorage failed on top-level opaque page: %v", err)
		}
		if *createdTargets != 0 {
			t.Fatalf("restore unexpectedly created a target for top-level opaque page")
		}
	})
}

func TestLocalStorageGetStorageKeyNonOpaqueErrorFailsFast(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		message string
	}{
		{name: "frame not found", code: -32000, message: "No frame for given id found: secret-token"},
		{name: "wrong error code", code: -32602, message: "Invalid parameters: opaque origin storage key secret-token"},
		{name: "not allowed", code: -32000, message: "Not allowed: secret-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamClosed := make(chan struct{})
			manager := &RoomManagerCtx{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/json/version" {
					json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/default"})
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				defer close(streamClosed)
				for {
					var request struct {
						ID      int             `json:"id"`
						Method  string          `json:"method"`
						Session string          `json:"sessionId"`
						Params  json.RawMessage `json:"params"`
					}
					if conn.ReadJSON(&request) != nil {
						return
					}
					var response map[string]any
					switch request.Method {
					case "Target.getBrowserContexts":
						response = map[string]any{"id": request.ID, "result": map[string]any{"browserContextIds": []string{}}}
					case "Target.getTargets":
						response = map[string]any{"id": request.ID, "result": map[string]any{"targetInfos": []any{
							map[string]any{"targetId": "web", "type": "page", "url": "https://private.example/"},
						}}}
					case "Target.attachToTarget":
						response = map[string]any{"id": request.ID, "result": map[string]string{"sessionId": "web"}}
					case "Page.getFrameTree":
						response = map[string]any{"id": request.ID, "result": map[string]any{
							"frameTree": map[string]any{
								"frame": map[string]string{"id": "web-frame", "securityOrigin": "https://private.example"},
							},
						}}
					case "Storage.getStorageKeyForFrame":
						response = map[string]any{"id": request.ID, "error": map[string]any{
							"code":    tc.code,
							"message": tc.message,
						}}
					}
					if conn.WriteJSON(response) != nil {
						return
					}
				}
			}))
			defer server.Close()
			manager.cdpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}

			_, err := manager.snapshotLocalStorage(context.Background(), "owned-room:9223")
			<-streamClosed
			if err == nil || !strings.Contains(err.Error(), "Storage.getStorageKeyForFrame") {
				t.Fatalf("expected non-opaque Storage.getStorageKeyForFrame error to fail fast, got: %v", err)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("CDP error leaked private protocol details: %v", err)
			}
		})
	}
}
