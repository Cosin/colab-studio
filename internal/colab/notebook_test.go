package colab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestParseNotebookBytesAndEnvLines(t *testing.T) {
	raw := []byte(`{
		"cells": [
			{"cell_type": "markdown", "source": ["# Doc"]},
			{"cell_type": "code", "source": ["#@title 挂载云盘\n", "print('cell1')\n"]},
			{"cell_type": "code", "source": "   \n"},
			{"cell_type": "code", "source": "print('cell2')"}
		]
	}`)
	nb, err := ParseNotebookBytes("demo.ipynb", "/tmp/demo.ipynb", raw)
	if err != nil {
		t.Fatalf("ParseNotebookBytes: %v", err)
	}
	if len(nb.Cells) != 2 {
		t.Fatalf("expected 2 non-empty code cells, got %d", len(nb.Cells))
	}
	if nb.Cells[0].Title != "挂载云盘" || nb.Cells[1].Title != "print('cell2')" {
		t.Fatalf("unexpected cell titles: %+v", nb.Cells)
	}

	env := ParseEnvLines("# comment\nHF_TOKEN=\"hf_123\"\nAPI_KEY = abc\n")
	if env["HF_TOKEN"] != "hf_123" || env["API_KEY"] != "abc" {
		t.Fatalf("unexpected env vars: %+v", env)
	}
}

func TestRunNotebookMultiCellStreaming(t *testing.T) {
	var executed []string

	rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/kernels" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[{"id":"kern-nb"}]`))
		case r.URL.Path == "/api/kernels/kern-nb/channels":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")

			for {
				_, raw, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var msg jupyterMessage
				_ = json.Unmarshal(raw, &msg)
				code, _ := msg.Content["code"].(string)
				executed = append(executed, code)

				if !strings.Contains(code, "os.environ.update") {
					sMsg := jupyterMessage{
						Header:       jupyterHeader{MsgID: "s", MsgType: "stream"},
						ParentHeader: map[string]any{"msg_id": msg.Header.MsgID},
						Content:      map[string]any{"name": "stdout", "text": "ran:" + code + "\n"},
					}
					sb, _ := json.Marshal(sMsg)
					_ = conn.Write(r.Context(), websocket.MessageText, sb)
				}

				rMsg := jupyterMessage{
					Header:       jupyterHeader{MsgID: "r", MsgType: "execute_reply"},
					ParentHeader: map[string]any{"msg_id": msg.Header.MsgID},
					Content:      map[string]any{"status": "ok"},
				}
				rb, _ := json.Marshal(rMsg)
				_ = conn.Write(r.Context(), websocket.MessageText, rb)
			}
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer rtSrv.Close()

	cli := &Client{
		Domain:     rtSrv.URL,
		Tokens:     stubTokens{token: "tok"},
		HTTPClient: rtSrv.Client(),
	}

	var outBuf strings.Builder
	var cellStarts []int
	err := cli.RunNotebook(context.Background(), NotebookRunOptions{
		Endpoint:   "gpu-t4-1",
		RuntimeURL: rtSrv.URL,
		ProxyToken: "ptok",
		EnvVars:    map[string]string{"MY_VAR": "1"},
		Cells: []NotebookCell{
			{Index: 1, Title: "Step 1", Source: "print(1)"},
			{Index: 2, Title: "Step 2", Source: "print(2)"},
		},
		OnCellStart: func(idx, total int, _ string) {
			cellStarts = append(cellStarts, idx)
		},
		OnOutput: func(_, text string) {
			outBuf.WriteString(text)
		},
	})
	if err != nil {
		t.Fatalf("RunNotebook: %v", err)
	}
	if len(executed) != 3 { // 1 env injection + 2 code cells
		t.Fatalf("expected 3 executions, got %d", len(executed))
	}
	if len(cellStarts) != 2 || cellStarts[0] != 1 || cellStarts[1] != 2 {
		t.Fatalf("unexpected cell starts: %+v", cellStarts)
	}
	if !strings.Contains(outBuf.String(), "ran:print(1)") || !strings.Contains(outBuf.String(), "ran:print(2)") {
		t.Fatalf("missing streamed output: %q", outBuf.String())
	}
}
