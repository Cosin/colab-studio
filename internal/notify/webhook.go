package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"colab-gui/internal/auth"
)

// WebhookConfig stores user notification webhook settings.
type WebhookConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
	Format  string `json:"format"` // auto | generic | feishu | dingtalk | wecom | discord | slack
}

// Payload carries structured notification data for webhook delivery.
type Payload struct {
	Event      string `json:"event"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Endpoint   string `json:"endpoint,omitempty"`
	Alias      string `json:"alias,omitempty"`
	Hardware   string `json:"hardware,omitempty"`
	Shape      string `json:"shape,omitempty"`
	Attempts   int    `json:"attempts,omitempty"`
	ElapsedSec int64  `json:"elapsedSec,omitempty"`
	Timestamp  string `json:"timestamp"`
}

// DetectFormat determines the webhook payload format from explicit config or URL host.
func DetectFormat(rawURL, format string) string {
	f := strings.ToLower(strings.TrimSpace(format))
	if f != "" && f != "auto" {
		return f
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "generic"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case strings.Contains(host, "feishu.cn") || strings.Contains(host, "larksuite.com"):
		return "feishu"
	case strings.Contains(host, "dingtalk.com"):
		return "dingtalk"
	case strings.Contains(host, "weixin.qq.com"):
		return "wecom"
	case strings.Contains(host, "discord.com") || strings.Contains(host, "discordapp.com"):
		return "discord"
	case strings.Contains(host, "slack.com"):
		return "slack"
	default:
		return "generic"
	}
}

// BuildBody builds the JSON request body according to the target webhook format.
func BuildBody(format string, p Payload) ([]byte, error) {
	if p.Timestamp == "" {
		p.Timestamp = time.Now().Format("2006-01-02 15:04:05")
	}
	fullText := p.Title
	if p.Message != "" {
		fullText = p.Title + "\n" + p.Message
	}

	var body any
	switch format {
	case "feishu":
		body = map[string]any{
			"msg_type": "text",
			"content": map[string]string{
				"text": fullText,
			},
		}
	case "dingtalk":
		body = map[string]any{
			"msgtype": "text",
			"text": map[string]string{
				"content": fullText,
			},
		}
	case "wecom":
		body = map[string]any{
			"msgtype": "text",
			"text": map[string]string{
				"content": fullText,
			},
		}
	case "discord":
		body = map[string]any{
			"content": fullText,
		}
	case "slack":
		body = map[string]any{
			"text": fullText,
		}
	default:
		body = map[string]any{
			"event":      p.Event,
			"title":      p.Title,
			"message":    p.Message,
			"text":       fullText,
			"content":    fullText,
			"body":       p.Message,
			"endpoint":   p.Endpoint,
			"alias":      p.Alias,
			"hardware":   p.Hardware,
			"shape":      p.Shape,
			"attempts":   p.Attempts,
			"elapsedSec": p.ElapsedSec,
			"timestamp":  p.Timestamp,
		}
	}
	return json.Marshal(body)
}

// Send dispatches a JSON POST to the configured Webhook URL.
func Send(ctx context.Context, cfg WebhookConfig, p Payload) (int, string, error) {
	target := strings.TrimSpace(cfg.URL)
	if target == "" {
		return 0, "", errors.New("Webhook URL 不能为空")
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return 0, "", errors.New("Webhook URL 必须以 http:// 或 https:// 开头")
	}

	format := DetectFormat(target, cfg.Format)
	rawBody, err := BuildBody(format, p)
	if err != nil {
		return 0, "", err
	}

	httpClient := auth.NewHTTPClient(15 * time.Second)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(rawBody))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "ColabStudio-Webhook/0.1")

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("Webhook 请求失败: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	respText := strings.TrimSpace(string(respBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, respText, fmt.Errorf("Webhook 返回 HTTP %d: %s", resp.StatusCode, respText)
	}
	return resp.StatusCode, respText, nil
}
