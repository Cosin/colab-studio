package colab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

func TestMountDriveWithInteractiveConsent(t *testing.T) {
	var sawDryRunTrue atomic.Bool
	var sawDryRunFalse atomic.Bool
	var authPromptCalled atomic.Bool
	var sawColabReply atomic.Bool

	// Mock Colab Tunnel Frontend (credentials-propagation)
	colabSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/tun/m/credentials-propagation/gpu-t4-1") {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"prop-xsrf-1"}`))
			return
		}
		if r.Method == http.MethodPost {
			if r.Header.Get(XSRFTokenHeader) != "prop-xsrf-1" {
				http.Error(w, "bad xsrf", http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("dryrun") == "true" {
				sawDryRunTrue.Store(true)
				_, _ = w.Write([]byte(")]}'\n" + `{"success":false,"unauthorized_redirect_uri":"https://accounts.google.com/o/oauth2/auth?mock=drive"}`))
				return
			}
			if r.URL.Query().Get("dryrun") == "false" {
				sawDryRunFalse.Store(true)
				_, _ = w.Write([]byte(")]}'\n" + `{"success":true}`))
				return
			}
		}
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer colabSrv.Close()

	// Mock Colab Runtime Jupyter Server (/api/kernels + channels WebSocket)
	runtimeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(RuntimeProxyTokenHeader) != "rt-proxy-tok" {
			http.Error(w, "missing proxy token", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/api/kernels" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/kernels" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"kern-42"}`))
		case r.URL.Path == "/api/kernels/kern-42/channels":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")

			// 1. Read execute_request
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var execMsg jupyterMessage
			_ = json.Unmarshal(raw, &execMsg)

			// 2. Send colab_request (dfs_ephemeral)
			reqMsg := jupyterMessage{
				Header: jupyterHeader{MsgID: "req-1", MsgType: "colab_request"},
				Metadata: map[string]any{
					"colab_msg_id": 7,
				},
				Content: map[string]any{
					"request": map[string]any{"authType": "dfs_ephemeral"},
				},
			}
			b, _ := json.Marshal(reqMsg)
			_ = conn.Write(r.Context(), websocket.MessageText, b)

			// 3. Read colab_reply
			_, replyRaw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var replyMsg jupyterMessage
			_ = json.Unmarshal(replyRaw, &replyMsg)
			if replyMsg.Header.MsgType == "input_reply" {
				if val, ok := replyMsg.Content["value"].(map[string]any); ok && val["type"] == "colab_reply" {
					sawColabReply.Store(true)
				}
			}

			// 4. Send stream + execute_reply(ok)
			streamMsg := jupyterMessage{
				Header:       jupyterHeader{MsgID: "s-1", MsgType: "stream"},
				ParentHeader: map[string]any{"msg_id": execMsg.Header.MsgID},
				Content:      map[string]any{"name": "stdout", "text": "Mounted at /content/drive\n"},
			}
			sb, _ := json.Marshal(streamMsg)
			_ = conn.Write(r.Context(), websocket.MessageText, sb)

			doneMsg := jupyterMessage{
				Header:       jupyterHeader{MsgID: "d-1", MsgType: "execute_reply"},
				ParentHeader: map[string]any{"msg_id": execMsg.Header.MsgID},
				Content:      map[string]any{"status": "ok"},
			}
			db, _ := json.Marshal(doneMsg)
			_ = conn.Write(r.Context(), websocket.MessageText, db)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer runtimeSrv.Close()

	cli := &Client{
		Domain:     colabSrv.URL,
		Tokens:     stubTokens{token: "oauth-tok"},
		HTTPClient: colabSrv.Client(),
	}

	res, err := cli.MountDrive(context.Background(), DriveMountOptions{
		Endpoint:   "gpu-t4-1",
		RuntimeURL: runtimeSrv.URL,
		ProxyToken: "rt-proxy-tok",
		MountPath:  "/content/drive",
		OnAuthRequired: func(_ context.Context, authURL string) error {
			if !strings.Contains(authURL, "mock=drive") {
				t.Errorf("unexpected authURL: %q", authURL)
			}
			authPromptCalled.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("MountDrive: %v", err)
	}
	if !sawDryRunTrue.Load() || !authPromptCalled.Load() || !sawDryRunFalse.Load() || !sawColabReply.Load() {
		t.Fatalf("missing handshake step: dryTrue=%v authPrompt=%v dryFalse=%v reply=%v",
			sawDryRunTrue.Load(), authPromptCalled.Load(), sawDryRunFalse.Load(), sawColabReply.Load())
	}
	if !strings.Contains(res.Output, "Mounted at /content/drive") {
		t.Fatalf("unexpected mount output: %q", res.Output)
	}
}
