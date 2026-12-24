package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// NotebookCell is a parsed executable code cell from an .ipynb file.
type NotebookCell struct {
	Index  int    `json:"index"` // 1-based code cell index
	Title  string `json:"title"`
	Source string `json:"source"`
}

// ParsedNotebook represents a parsed Jupyter Notebook ready for execution.
type ParsedNotebook struct {
	Name  string         `json:"name"`
	Path  string         `json:"path"`
	Cells []NotebookCell `json:"cells"`
}

// ParseNotebookFile reads and parses a local .ipynb file.
func ParseNotebookFile(path string) (*ParsedNotebook, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("Notebook 文件路径不能为空")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 Notebook 文件失败: %w", err)
	}
	nb, err := ParseNotebookBytes(filepath.Base(path), path, raw)
	if err != nil {
		return nil, err
	}
	return nb, nil
}

// ParseNotebookBytes parses nbformat JSON bytes into executable code cells.
func ParseNotebookBytes(name, path string, raw []byte) (*ParsedNotebook, error) {
	var doc struct {
		Cells []struct {
			CellType string          `json:"cell_type"`
			Source   json.RawMessage `json:"source"`
		} `json:"cells"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 .ipynb JSON 失败（请确认是有效的 Jupyter Notebook）: %w", err)
	}

	cells := make([]NotebookCell, 0, len(doc.Cells))
	for _, c := range doc.Cells {
		if c.CellType != "code" {
			continue
		}
		src := decodeCellSource(c.Source)
		if strings.TrimSpace(src) == "" {
			continue
		}
		idx := len(cells) + 1
		cells = append(cells, NotebookCell{
			Index:  idx,
			Title:  extractCellTitle(src, idx),
			Source: src,
		})
	}
	if len(cells) == 0 {
		return nil, errors.New("该 Notebook 中没有可执行的代码单元（code cell）")
	}
	return &ParsedNotebook{
		Name:  name,
		Path:  path,
		Cells: cells,
	}, nil
}

func decodeCellSource(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return single
	}
	var lines []string
	if json.Unmarshal(raw, &lines) == nil {
		return strings.Join(lines, "")
	}
	return ""
}

func extractCellTitle(source string, idx int) string {
	for _, line := range strings.Split(source, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		// Colab form title marker: #@title ...
		if strings.HasPrefix(s, "#@title") {
			t := strings.TrimSpace(strings.TrimPrefix(s, "#@title"))
			if t != "" {
				return truncate(t, 64)
			}
		}
		if strings.HasPrefix(s, "#") {
			t := strings.TrimSpace(strings.TrimLeft(s, "#"))
			if t != "" && !strings.HasPrefix(t, "@") {
				return truncate(t, 64)
			}
		}
		return truncate(s, 64)
	}
	return fmt.Sprintf("Cell %d", idx)
}

// ParseEnvLines parses multiline KEY=VALUE text (ignoring blank lines and # comments).
func ParseEnvLines(raw string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// NotebookRunOptions configures multi-cell .ipynb execution on a Colab runtime.
type NotebookRunOptions struct {
	Endpoint       string
	RuntimeURL     string
	ProxyToken     string
	Cells          []NotebookCell
	EnvVars        map[string]string
	OnKernelReady  func(kernelID string)
	OnStage        func(stage string)
	OnCellStart    func(cellIndex, totalCells int, title string)
	OnOutput       func(stream, text string)
	OnAuthRequired func(ctx context.Context, authURL string) error
}

// InterruptKernel sends POST /api/kernels/<id>/interrupt to stop a running cell on Colab.
func (c *Client) InterruptKernel(ctx context.Context, runtimeURL, proxyToken, kernelID string) error {
	if runtimeURL == "" || proxyToken == "" || kernelID == "" {
		return nil
	}
	httpClient, err := c.httpClient(15 * time.Second)
	if err != nil {
		return err
	}
	intURL := strings.TrimRight(runtimeURL, "/") + "/api/kernels/" + url.PathEscape(kernelID) + "/interrupt?colab-runtime-proxy-token=" + url.QueryEscape(proxyToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, intURL, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set(RuntimeProxyTokenHeader, proxyToken)
	req.Header.Set(ClientAgentHeader, ClientAgentValue)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	c.logf("info", "已发送 Kernel Interrupt (%s) -> HTTP %d", kernelID, resp.StatusCode)
	return nil
}

// RunNotebook executes all code cells sequentially over a single Jupyter Kernel WebSocket,
// streaming stdout/stderr live and transparently handling Colab Drive mount requests.
func (c *Client) RunNotebook(ctx context.Context, opts NotebookRunOptions) error {
	if opts.Endpoint == "" || opts.RuntimeURL == "" || opts.ProxyToken == "" {
		return errors.New("缺少机器连接信息，请先刷新机器列表")
	}
	if len(opts.Cells) == 0 {
		return errors.New("没有可执行的代码单元")
	}

	reportStage := func(s string) {
		if opts.OnStage != nil {
			opts.OnStage(s)
		}
	}
	emitOut := func(stream, text string) {
		if opts.OnOutput != nil && text != "" {
			opts.OnOutput(stream, text)
		}
	}

	reportStage("正在连接 Colab Runtime Kernel...")
	kernelID, err := c.ensureKernel(ctx, opts.RuntimeURL, opts.ProxyToken)
	if err != nil {
		return err
	}
	if opts.OnKernelReady != nil {
		opts.OnKernelReady(kernelID)
	}

	parsed, err := url.Parse(opts.RuntimeURL)
	if err != nil {
		return fmt.Errorf("无效的 Runtime URL: %w", err)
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
		return err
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
			return errors.New("连接 Kernel WebSocket 鉴权失败（HTTP 401/403），请先点击「刷新」再试")
		}
		return fmt.Errorf("连接 Kernel WebSocket 失败 (HTTP %d): %w", status, err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")
	wsConn.SetReadLimit(8 << 20)

	driveOpts := DriveMountOptions{
		Endpoint:       opts.Endpoint,
		RuntimeURL:     opts.RuntimeURL,
		ProxyToken:     opts.ProxyToken,
		OnStage:        opts.OnStage,
		OnAuthRequired: opts.OnAuthRequired,
	}

	// Inject optional environment variables silently before running Cell 1.
	if len(opts.EnvVars) > 0 {
		reportStage(fmt.Sprintf("正在注入 %d 个自定义环境变量...", len(opts.EnvVars)))
		envJSON, err := json.Marshal(opts.EnvVars)
		if err != nil {
			return err
		}
		setupCode := fmt.Sprintf("import json, os\nos.environ.update(json.loads(%q))", string(envJSON))
		if err := c.runSingleCellOnWS(ctx, wsConn, sessionID, driveOpts, setupCode, true, nil); err != nil {
			return fmt.Errorf("注入环境变量失败: %w", err)
		}
	}

	total := len(opts.Cells)
	for i, cell := range opts.Cells {
		cellNum := i + 1
		if opts.OnCellStart != nil {
			opts.OnCellStart(cellNum, total, cell.Title)
		}
		reportStage(fmt.Sprintf("正在执行 Cell %d/%d：%s", cellNum, total, cell.Title))
		emitOut("meta", fmt.Sprintf("\n===== [Cell %d/%d] %s =====\n", cellNum, total, cell.Title))

		if err := c.runSingleCellOnWS(ctx, wsConn, sessionID, driveOpts, cell.Source, false, emitOut); err != nil {
			if errors.Is(err, context.Canceled) {
				return context.Canceled
			}
			return fmt.Errorf("Cell %d/%d (%s) 执行失败：%w", cellNum, total, cell.Title, err)
		}
	}
	return nil
}

func (c *Client) runSingleCellOnWS(
	ctx context.Context,
	wsConn *websocket.Conn,
	sessionID string,
	driveOpts DriveMountOptions,
	code string,
	silent bool,
	emitOut func(stream, text string),
) error {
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
			"silent":           silent,
			"store_history":    !silent,
			"user_expressions": map[string]any{},
			"allow_stdin":      true,
			"stop_on_error":    true,
		},
		Buffers: []any{},
		Channel: "shell",
	}

	rawReq, err := json.Marshal(execReq)
	if err != nil {
		return err
	}
	if err := wsConn.Write(ctx, websocket.MessageText, rawReq); err != nil {
		return fmt.Errorf("发送 execute_request 失败: %w", err)
	}

	var lastPyError string
	var propErr error

	for {
		msgType, data, err := wsConn.Read(ctx)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			return fmt.Errorf("读取 Kernel 消息中断: %w", err)
		}
		if msgType != websocket.MessageText {
			continue
		}

		var msg jupyterMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		// Transparently handle drive.mount() inside any notebook cell.
		if msg.Header.MsgType == "colab_request" {
			reqObj, _ := msg.Content["request"].(map[string]any)
			authType, _ := reqObj["authType"].(string)
			if authType == "dfs_ephemeral" {
				colabMsgID := msg.Metadata["colab_msg_id"]
				c.logf("info", "Notebook Cell 触发 Colab Drive 认证请求 (dfs_ephemeral)")
				if err := c.handleDrivePropagation(ctx, driveOpts); err != nil {
					propErr = err
					c.logf("error", "Drive 凭据传播失败: %v", err)
				}
				if sendErr := sendColabReply(ctx, wsConn, sessionID, msg.Header, colabMsgID); sendErr != nil {
					return fmt.Errorf("回复 colab_reply 失败: %w", sendErr)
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
			name, _ := msg.Content["name"].(string)
			if text, ok := msg.Content["text"].(string); ok && emitOut != nil {
				emitOut(name, text)
			}
		case "display_data", "execute_result":
			if dataObj, ok := msg.Content["data"].(map[string]any); ok {
				if plain, ok := dataObj["text/plain"].(string); ok && strings.TrimSpace(plain) != "" && emitOut != nil {
					emitOut("stdout", plain+"\n")
				}
			}
		case "error":
			ename, _ := msg.Content["ename"].(string)
			evalue, _ := msg.Content["evalue"].(string)
			lastPyError = strings.TrimSpace(ename + ": " + evalue)
			if emitOut != nil {
				if tb, ok := msg.Content["traceback"].([]any); ok && len(tb) > 0 {
					var sb strings.Builder
					for _, line := range tb {
						if s, ok := line.(string); ok {
							sb.WriteString(stripANSI(s))
							sb.WriteByte('\n')
						}
					}
					emitOut("stderr", sb.String())
				} else if lastPyError != "" {
					emitOut("stderr", lastPyError+"\n")
				}
			}
		case "execute_reply":
			status, _ := msg.Content["status"].(string)
			if status == "ok" {
				return nil
			}
			if propErr != nil {
				return propErr
			}
			if lastPyError == "" {
				ename, _ := msg.Content["ename"].(string)
				evalue, _ := msg.Content["evalue"].(string)
				lastPyError = strings.TrimSpace(ename + ": " + evalue)
			}
			if lastPyError == "" {
				lastPyError = "执行异常（status=" + status + "）"
			}
			return errors.New(lastPyError)
		}
	}
}

// stripANSI removes ANSI CSI color escape sequences from IPython tracebacks for clean UI display.
func stripANSI(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && !((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')) {
				i++
			}
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
