package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"colab-gui/internal/auth"
	"colab-gui/internal/colab"

	"github.com/coder/websocket"
)

const (
	SSHPath      = "/colab/ssh"
	PubKeyHeader = "X-Colab-Ssh-Pubkey"
)

// BuildSSHWebSocketURL constructs the Colab runtime /colab/ssh WebSocket URL.
func BuildSSHWebSocketURL(runtimeURL, proxyToken, mode string) (string, error) {
	if strings.TrimSpace(runtimeURL) == "" {
		return "", errors.New("runtime URL 不能为空")
	}
	if strings.TrimSpace(proxyToken) == "" {
		return "", errors.New("runtime proxy token 不能为空")
	}
	if mode == "" {
		mode = "proxy"
	}
	parsed, err := url.Parse(runtimeURL)
	if err != nil {
		return "", fmt.Errorf("无效的 runtime URL %q: %w", runtimeURL, err)
	}
	scheme := "wss"
	if parsed.Scheme == "http" {
		scheme = "ws"
	}
	q := url.Values{}
	q.Add("colab-runtime-proxy-token", proxyToken)
	q.Add("colab-client-agent", colab.ClientAgentValue)
	q.Add("colab-client-agent", "ssh-mode-"+mode)

	wsURL := url.URL{
		Scheme:   scheme,
		Host:     parsed.Host,
		Path:     SSHPath,
		RawQuery: q.Encode(),
	}
	return wsURL.String(), nil
}

// DialSSHWebSocket opens an authenticated WebSocket to Colab's /colab/ssh endpoint
// and wraps it as a standard net.Conn carrying the raw SSH byte stream.
func DialSSHWebSocket(
	ctx context.Context,
	runtimeURL string,
	proxyToken string,
	pubKeyLine string,
	mode string,
) (net.Conn, error) {
	wsURL, err := BuildSSHWebSocketURL(runtimeURL, proxyToken, mode)
	if err != nil {
		return nil, err
	}

	httpClient := auth.NewHTTPClient(0)

	// IMPORTANT: Do NOT send an Origin header; Colab runtime rejects any upgrade
	// containing Origin with HTTP 403 as a cross-origin browser request.
	headers := http.Header{}
	headers.Set(PubKeyHeader, strings.TrimSpace(pubKeyLine))
	headers.Set(colab.ClientAgentHeader, colab.ClientAgentValue)

	dialCtx, dialCancel := context.WithTimeout(ctx, 25*time.Second)
	defer dialCancel()

	wsConn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: headers,
	})
	if err != nil {
		return nil, explainWSHandshakeError(err, resp)
	}

	// Allow large SSH packets over WebSocket without hitting default 32KB read limit.
	wsConn.SetReadLimit(4 << 20)

	// NetConn lifetime is tied to connCtx, so use a fresh cancelable context
	// instead of the short dialCtx.
	connCtx, connCancel := context.WithCancel(context.Background())
	nc := websocket.NetConn(connCtx, wsConn, websocket.MessageBinary)
	return &cancelOnCloseConn{
		Conn:   nc,
		cancel: connCancel,
	}, nil
}

type cancelOnCloseConn struct {
	net.Conn
	once   sync.Once
	cancel context.CancelFunc
}

func (c *cancelOnCloseConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		c.cancel()
	})
	return err
}

func explainWSHandshakeError(err error, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("连接 Colab SSH WebSocket 失败（请检查网络/代理）: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	snippet := strings.TrimSpace(string(raw))

	switch resp.StatusCode {
	case 400:
		if strings.Contains(snippet, "unsupported key type") {
			return errors.New("SSH 公钥类型不被接受（HTTP 400）：Colab 仅支持 Ed25519 / ECDSA，不支持 RSA")
		}
		return fmt.Errorf("Colab 拒绝了 SSH 公钥（HTTP 400）: %s", snippet)
	case 401:
		return errors.New("Runtime Proxy Token 已过期或无效（HTTP 401），请先点击「刷新列表」更新凭据后重试")
	case 403:
		return errors.New("无权连接 SSH 通道（HTTP 403），请刷新机器状态后重试")
	case 404:
		return errors.New("该机器未开启 /colab/ssh 端点（HTTP 404），请新申请一台机器")
	case 429:
		var parsed struct {
			Error string `json:"error"`
			Limit int    `json:"limit"`
		}
		if json.Unmarshal(raw, &parsed) == nil && parsed.Limit > 0 {
			return fmt.Errorf("SSH 并发会话已满（HTTP 429，上限 %d 个）：请关闭其他终端/IDE 连接后重试（端口转发共用单条连接不占额外名额）", parsed.Limit)
		}
		return errors.New("SSH 并发会话已达上限（HTTP 429）：请关闭其他 SSH 连接或稍后重试")
	case 502:
		return errors.New("机器内部 sshd 不可达（HTTP 502）：容器可能尚未就绪或异常，请稍候重试")
	default:
		return fmt.Errorf("SSH WebSocket 握手失败（HTTP %d）: %s (%v)", resp.StatusCode, snippet, err)
	}
}
