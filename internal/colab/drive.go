package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const RuntimeProxyTokenHeader = "X-Colab-Runtime-Proxy-Token"

// DriveMountOptions configures Google Drive mounting on a Colab runtime.
type DriveMountOptions struct {
	Endpoint     string
	RuntimeURL   string
	ProxyToken   string
	MountPath    string
	ForceRemount bool
	OnStage      func(stage string)
	// OnAuthRequired is called when Google requires interactive Drive consent in the browser.
	// It must block until the user confirms authorization (return nil) or cancels (return error).
	OnAuthRequired func(ctx context.Context, authURL string) error
}

// DriveMountResult summarizes the outcome of a Drive mount / unmount operation.
type DriveMountResult struct {
	MountPath string `json:"mountPath"`
	Output    string `json:"output"`
}

type jupyterHeader struct {
	MsgID    string `json:"msg_id"`
	Username string `json:"username"`
	Session  string `json:"session"`
	Date     string `json:"date"`
	MsgType  string `json:"msg_type"`
	Version  string `json:"version"`
}

type jupyterMessage struct {
	Header       jupyterHeader          `json:"header"`
	ParentHeader map[string]any         `json:"parent_header"`
	Metadata     map[string]any         `json:"metadata"`
	Content      map[string]any         `json:"content"`
	Buffers      []any                  `json:"buffers,omitempty"`
	Channel      string                 `json:"channel,omitempty"`
}

// MountDrive runs `from google.colab import drive; drive.mount(...)` on the runtime's
// Jupyter kernel and transparently handles Colab's `dfs_ephemeral` credentials propagation handshake.
func (c *Client) MountDrive(ctx context.Context, opts DriveMountOptions) (*DriveMountResult, error) {
	mountPath := strings.TrimSpace(opts.MountPath)
	if mountPath == "" {
		mountPath = "/content/drive"
	}
	if opts.Endpoint == "" || opts.RuntimeURL == "" || opts.ProxyToken == "" {
		return nil, errors.New("缺少机器连接信息，请先刷新机器列表")
	}

	report := func(stage string) {
		if opts.OnStage != nil {
			opts.OnStage(stage)
		}
	}

	report("正在连接 Colab Runtime Kernel...")
	kernelID, err := c.ensureKernel(ctx, opts.RuntimeURL, opts.ProxyToken)
	if err != nil {
		return nil, err
	}

	pyForce := "False"
	if opts.ForceRemount {
		pyForce = "True"
	}
	code := fmt.Sprintf("from google.colab import drive\ndrive.mount(%q, force_remount=%s)", mountPath, pyForce)

	report("正在执行 drive.mount('" + mountPath + "')...")
	output, err := c.executeKernelCode(ctx, opts, kernelID, code)
	if err != nil {
		return nil, err
	}
	return &DriveMountResult{
		MountPath: mountPath,
		Output:    strings.TrimSpace(output),
	}, nil
}

// UnmountDrive flushes and unmounts Google Drive on the Colab runtime.
func (c *Client) UnmountDrive(ctx context.Context, opts DriveMountOptions) (*DriveMountResult, error) {
	if opts.Endpoint == "" || opts.RuntimeURL == "" || opts.ProxyToken == "" {
		return nil, errors.New("缺少机器连接信息，请先刷新机器列表")
	}
	if opts.OnStage != nil {
		opts.OnStage("正在卸载 Google Drive...")
	}
	kernelID, err := c.ensureKernel(ctx, opts.RuntimeURL, opts.ProxyToken)
	if err != nil {
		return nil, err
	}
	code := "from google.colab import drive\ndrive.flush_and_unmount()\nprint('Unmounted Google Drive')"
	output, err := c.executeKernelCode(ctx, opts, kernelID, code)
	if err != nil {
		return nil, err
	}
	return &DriveMountResult{
		MountPath: opts.MountPath,
		Output:    strings.TrimSpace(output),
	}, nil
}

func (c *Client) ensureKernel(ctx context.Context, runtimeURL, proxyToken string) (string, error) {
	httpClient, err := c.httpClient(30 * time.Second)
	if err != nil {
		return "", err
	}

	base := strings.TrimRight(runtimeURL, "/")
	kernelsURL := base + "/api/kernels?colab-runtime-proxy-token=" + url.QueryEscape(proxyToken)

	// 1. Reuse an existing running kernel if present.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, kernelsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set(RuntimeProxyTokenHeader, proxyToken)
	req.Header.Set(ClientAgentHeader, ClientAgentValue)
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("连接 Runtime Kernel API 失败: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", errors.New("Runtime Proxy Token 已失效（HTTP 401/403），请先点击「刷新」再试")
	}
	if resp.StatusCode == http.StatusOK {
		var kernels []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &kernels) == nil && len(kernels) > 0 && kernels[0].ID != "" {
			c.logf("info", "复用已有 Jupyter Kernel: %s", kernels[0].ID)
			return kernels[0].ID, nil
		}
	}

	// 2. Start a new Python3 kernel.
	postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, kernelsURL, strings.NewReader(`{"name":"python3"}`))
	if err != nil {
		return "", err
	}
	postReq.Header.Set(RuntimeProxyTokenHeader, proxyToken)
	postReq.Header.Set(ClientAgentHeader, ClientAgentValue)
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Accept", "application/json")

	postResp, err := httpClient.Do(postReq)
	if err != nil {
		return "", fmt.Errorf("启动 Jupyter Kernel 失败: %w", err)
	}
	postBody, _ := io.ReadAll(io.LimitReader(postResp.Body, 1<<20))
	postResp.Body.Close()

	if postResp.StatusCode < 200 || postResp.StatusCode >= 300 {
		return "", fmt.Errorf("启动 Jupyter Kernel 返回 HTTP %d: %s", postResp.StatusCode, truncate(string(postBody), 200))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(postBody, &created); err != nil || created.ID == "" {
		return "", fmt.Errorf("解析 Kernel ID 失败: %s", truncate(string(postBody), 200))
	}
	c.logf("info", "已启动 Jupyter Kernel: %s", created.ID)
	return created.ID, nil
}

func (c *Client) executeKernelCode(ctx context.Context, opts DriveMountOptions, kernelID, code string) (string, error) {
	parsed, err := url.Parse(opts.RuntimeURL)
	if err != nil {
		return "", fmt.Errorf("无效的 Runtime URL: %w", err)
	}
	wsScheme := "wss"
	if parsed.Scheme == "http" {
		wsScheme = "ws"
	}
	sessionID := newUUIDv4()
	q := url.Values{}
	q.Set("session_id", sessionID)
	q.Set("colab-runtime-proxy-token", opts.ProxyToken)

	wsURL := (&url.URL{
		Scheme:   wsScheme,
		Host:     parsed.Host,
		Path:     "/api/kernels/" + url.PathEscape(kernelID) + "/channels",
		RawQuery: q.Encode(),
	}).String()

	httpClient, err := c.httpClient(0)
	if err != nil {
		return "", err
	}
	headers := http.Header{}
	headers.Set(RuntimeProxyTokenHeader, opts.ProxyToken)
	headers.Set(ClientAgentHeader, ClientAgentValue)

	dialCtx, dialCancel := context.WithTimeout(ctx, 25*time.Second)
	wsConn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: headers,
	})
	dialCancel()
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		if status == 401 || status == 403 {
			return "", errors.New("连接 Kernel WebSocket 鉴权失败（HTTP 401/403），请刷新机器列表后重试")
		}
		return "", fmt.Errorf("连接 Kernel WebSocket 失败 (HTTP %d): %w", status, err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")
	wsConn.SetReadLimit(4 << 20)

	execMsgID := newUUIDv4()
	execReq := jupyterMessage{
		Header: jupyterHeader{
			MsgID:    execMsgID,
			Username: "colab",
			Session:  sessionID,
			Date:     time.Now().UTC().Format(time.RFC3339Nano),
			MsgType:  "execute_request",
			Version:  "5.3",
		},
		ParentHeader: map[string]any{},
		Metadata:     map[string]any{},
		Content: map[string]any{
			"code":             code,
			"silent":           false,
			"store_history":    true,
			"user_expressions": map[string]any{},
			"allow_stdin":      true,
			"stop_on_error":    true,
		},
		Buffers: []any{},
		Channel: "shell",
	}

	rawReq, err := json.Marshal(execReq)
	if err != nil {
		return "", err
	}
	if err := wsConn.Write(ctx, websocket.MessageText, rawReq); err != nil {
		return "", fmt.Errorf("发送 execute_request 失败: %w", err)
	}

	var outputBuf strings.Builder
	var lastPyError string
	var propErr error

	for {
		msgType, data, err := wsConn.Read(ctx)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return "", context.Canceled
			}
			return "", fmt.Errorf("读取 Kernel 消息中断: %w", err)
		}
		if msgType != websocket.MessageText {
			continue
		}

		var msg jupyterMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		// Handle Colab's interactive Drive credential propagation request.
		if msg.Header.MsgType == "colab_request" {
			reqObj, _ := msg.Content["request"].(map[string]any)
			authType, _ := reqObj["authType"].(string)
			if authType == "dfs_ephemeral" {
				colabMsgID := msg.Metadata["colab_msg_id"]
				c.logf("info", "拦截到 Colab Drive 认证请求 (dfs_ephemeral, colab_msg_id=%v)", colabMsgID)
				if err := c.handleDrivePropagation(ctx, opts); err != nil {
					propErr = err
					c.logf("error", "Drive 凭据传播失败: %v", err)
				}
				// Always send colab_reply so the kernel unblocks instead of hanging forever.
				if sendErr := sendColabReply(ctx, wsConn, sessionID, msg.Header, colabMsgID); sendErr != nil {
					return "", fmt.Errorf("回复 colab_reply 失败: %w", sendErr)
				}
				continue
			}
		}

		parentID, _ := msg.ParentHeader["msg_id"].(string)
		if parentID != execMsgID {
			continue
		}

		switch msg.Header.MsgType {
		case "stream":
			if text, ok := msg.Content["text"].(string); ok {
				outputBuf.WriteString(text)
				trimmed := strings.TrimSpace(text)
				if trimmed != "" {
					c.logf("info", "[Drive] %s", truncate(trimmed, 240))
				}
			}
		case "error":
			ename, _ := msg.Content["ename"].(string)
			evalue, _ := msg.Content["evalue"].(string)
			lastPyError = strings.TrimSpace(ename + ": " + evalue)
		case "execute_reply":
			status, _ := msg.Content["status"].(string)
			if status == "ok" {
				return outputBuf.String(), nil
			}
			if propErr != nil {
				return "", propErr
			}
			if lastPyError == "" {
				ename, _ := msg.Content["ename"].(string)
				evalue, _ := msg.Content["evalue"].(string)
				lastPyError = strings.TrimSpace(ename + ": " + evalue)
			}
			if lastPyError == "" {
				lastPyError = "Kernel 执行失败（status=" + status + "）"
			}
			return "", errors.New(lastPyError)
		}
	}
}

func sendColabReply(ctx context.Context, wsConn *websocket.Conn, sessionID string, parent jupyterHeader, colabMsgID any) error {
	parentMap := map[string]any{
		"msg_id":   parent.MsgID,
		"username": parent.Username,
		"session":  parent.Session,
		"date":     parent.Date,
		"msg_type": parent.MsgType,
		"version":  parent.Version,
	}
	reply := jupyterMessage{
		Header: jupyterHeader{
			MsgID:    newUUIDv4(),
			Username: "colab",
			Session:  sessionID,
			Date:     time.Now().UTC().Format(time.RFC3339Nano),
			MsgType:  "input_reply",
			Version:  "5.3",
		},
		ParentHeader: parentMap,
		Metadata:     map[string]any{},
		Content: map[string]any{
			"value": map[string]any{
				"type":         "colab_reply",
				"colab_msg_id": colabMsgID,
			},
		},
		Buffers: []any{},
		Channel: "stdin",
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	return wsConn.Write(ctx, websocket.MessageText, raw)
}

func (c *Client) handleDrivePropagation(ctx context.Context, opts DriveMountOptions) error {
	report := func(stage string) {
		if opts.OnStage != nil {
			opts.OnStage(stage)
		}
	}

	propBase := strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/credentials-propagation/" + url.PathEscape(opts.Endpoint)

	buildParams := func(dryrun bool) url.Values {
		q := url.Values{}
		q.Set("authuser", "0")
		q.Set("authtype", "dfs_ephemeral")
		q.Set("version", "2")
		if dryrun {
			q.Set("dryrun", "true")
		} else {
			q.Set("dryrun", "false")
		}
		q.Set("propagate", "true")
		q.Set("record", "false")
		return q
	}

	// Step 1: GET XSRF token.
	report("正在获取 Google Drive 凭据传播令牌...")
	getURL := propBase + "?" + buildParams(true).Encode()
	status, rawBody, err := c.doPropagationRequest(ctx, http.MethodGet, getURL, "", false)
	if err != nil {
		return err
	}
	data := parsePropagationJSON(rawBody)
	xsrfToken, _ := data["token"].(string)
	if status != http.StatusOK || xsrfToken == "" {
		return fmt.Errorf("获取 Drive 凭据令牌失败（HTTP %d）: %s", status, truncate(string(rawBody), 200))
	}

	// Step 2: POST dryrun=true to check whether Drive consent is already granted or redirect URI is required.
	report("正在检查 Google Drive 授权状态...")
	status, rawBody, err = c.doPropagationRequest(ctx, http.MethodPost, getURL, xsrfToken, true)
	if err != nil {
		return err
	}
	data = parsePropagationJSON(rawBody)
	success, _ := data["success"].(bool)

	if !success {
		authURI, _ := data["unauthorized_redirect_uri"].(string)
		if authURI == "" {
			return explainPropagationFailure(status, data, rawBody)
		}
		c.logf("info", "需要用户在浏览器中批准 Google Drive 访问权限")
		if opts.OnAuthRequired == nil {
			return fmt.Errorf("需要先在浏览器授权 Google Drive：%s", authURI)
		}
		if err := opts.OnAuthRequired(ctx, authURI); err != nil {
			return err
		}
	}

	// Step 3: POST dryrun=false to propagate credentials into the Colab VM.
	report("正在向 Colab 机器下发 Drive 凭据并完成挂载...")
	postURL := propBase + "?" + buildParams(false).Encode()
	status, rawBody, err = c.doPropagationRequest(ctx, http.MethodPost, postURL, xsrfToken, true)
	if err != nil {
		return err
	}
	data = parsePropagationJSON(rawBody)
	if ok, _ := data["success"].(bool); status == http.StatusOK && ok {
		c.logf("success", "Drive 凭据已下发到机器 [%s]，等待挂载完成...", opts.Endpoint)
		return nil
	}
	return explainPropagationFailure(status, data, rawBody)
}

func (c *Client) doPropagationRequest(ctx context.Context, method, rawURL, xsrfToken string, withFileID bool) (int, []byte, error) {
	token, err := c.Tokens.AccessToken(ctx)
	if err != nil {
		return 0, nil, err
	}
	httpClient, err := c.httpClient(30 * time.Second)
	if err != nil {
		return 0, nil, err
	}

	var body io.Reader
	var contentType string
	if withFileID {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("file_id", "empty.ipynb")
		_ = mw.Close()
		body = &buf
		contentType = mw.FormDataContentType()
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set(ClientAgentHeader, ClientAgentValue)
	if xsrfToken != "" {
		req.Header.Set(XSRFTokenHeader, xsrfToken)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("Drive 凭据传播请求失败: %w", err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	c.logf("info", "HTTP %s /tun/m/credentials-propagation -> %d", method, resp.StatusCode)
	return resp.StatusCode, rawBody, nil
}

func parsePropagationJSON(raw []byte) map[string]any {
	text := string(raw)
	candidates := []string{text}
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		candidates = append(candidates, text[idx+1:])
	}
	if idx := strings.LastIndexByte(text, '\n'); idx >= 0 {
		candidates = append(candidates, text[idx+1:])
	}
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(cand), &m) == nil && m != nil {
			return m
		}
	}
	return map[string]any{}
}

func explainPropagationFailure(status int, data map[string]any, raw []byte) error {
	detail, _ := data["error"].(string)
	if detail == "" {
		detail, _ = data["message"].(string)
	}
	if detail != "" {
		return fmt.Errorf("Google Drive 凭据传播失败（HTTP %d）：%s（请确认浏览器中授权的是与当前登录相同的 Google 账号）", status, truncate(detail, 200))
	}
	return fmt.Errorf("Google Drive 凭据传播失败（HTTP %d）：请确认在浏览器中选择了与当前登录一致的 Google 账号并批准了 Drive 权限（响应：%s）", status, truncate(string(raw), 160))
}
