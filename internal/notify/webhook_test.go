package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDetectFormat(t *testing.T) {
	cases := map[string]string{
		"https://open.feishu.cn/open-apis/bot/v2/hook/abc":  "feishu",
		"https://oapi.dingtalk.com/robot/send?access_token": "dingtalk",
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send":  "wecom",
		"https://discord.com/api/webhooks/123/abc":          "discord",
		"https://hooks.slack.com/services/T/B/X":            "slack",
		"https://example.com/hook":                          "generic",
	}
	for u, want := range cases {
		if got := DetectFormat(u, "auto"); got != want {
			t.Fatalf("DetectFormat(%q) = %q, want %q", u, got, want)
		}
	}
}

func TestSendWebhook(t *testing.T) {
	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	code, respText, err := Send(context.Background(), WebhookConfig{
		Enabled: true,
		URL:     srv.URL,
		Format:  "feishu",
	}, Payload{
		Event:    "runtime.assigned",
		Title:    "申请成功",
		Message:  "L4 已就绪",
		Endpoint: "m-s-l4",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if code != 200 || respText != `{"ok":true}` {
		t.Fatalf("unexpected response: code=%d text=%q", code, respText)
	}
	if received["msg_type"] != "text" {
		t.Fatalf("expected feishu msg_type=text, got %+v", received)
	}
}
