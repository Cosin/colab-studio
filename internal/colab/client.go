package colab

import (
	"bytes"
	"context"
	"crypto/rand"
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

const (
	DefaultColabDomain = "https://colab.research.google.com"
	TunnelEndpoint     = "/tun/m"
	XSSIPrefix         = ")]}'\n"
	ClientAgentHeader  = "X-Colab-Client-Agent"
	ClientAgentValue   = "colab-cli"
	XSRFTokenHeader    = "X-Goog-Colab-Token"
	TunnelHeader       = "X-Colab-Tunnel"
	TunnelHeaderValue  = "Google"
)

// TokenProvider provides a valid Google OAuth2 Bearer access token.
type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
}

// Accelerator represents supported Colab hardware accelerators.
type Accelerator string

const (
	AccNONE Accelerator = "NONE"
	AccT4   Accelerator = "T4"
	AccL4   Accelerator = "L4"
	AccG4   Accelerator = "G4"
	AccA100 Accelerator = "A100"
	AccH100 Accelerator = "H100"
	AccV5E1 Accelerator = "V5E1"
	AccV6E1 Accelerator = "V6E1"
)

// Variant represents Colab runtime variant.
type Variant string

const (
	VariantDefault Variant = "DEFAULT"
	VariantGPU     Variant = "GPU"
	VariantTPU     Variant = "TPU"
)

// SupportsHighRAM reports whether an accelerator supports shape=hm on /tun/m/assign.
// Other accelerators only have a single shape and reject shape=hm with HTTP 400.
func SupportsHighRAM(acc Accelerator) bool {
	switch acc {
	case "", AccNONE, AccT4, AccA100:
		return true
	default:
		return false
	}
}

// RuntimeProxyInfo holds the proxy URL and short-lived proxy token for a runtime.
type RuntimeProxyInfo struct {
	Token                 string    `json:"token"`
	TokenExpiresInSeconds int       `json:"tokenExpiresInSeconds"`
	URL                   string    `json:"url"`
	ExpiresAt             time.Time `json:"expiresAt,omitempty"`
}

// Assignment represents an active Colab runtime assignment.
type Assignment struct {
	Endpoint         string           `json:"endpoint"`
	Accelerator      string           `json:"accelerator"`
	Variant          int              `json:"variant"`
	MachineShape     int              `json:"machineShape"`
	RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
}

// VariantLabel returns a human-readable variant name.
func (a Assignment) VariantLabel() string {
	switch a.Variant {
	case 1:
		return "GPU"
	case 2:
		return "TPU"
	default:
		return "CPU"
	}
}

// HardwareLabel returns a human-readable hardware name.
func (a Assignment) HardwareLabel() string {
	if a.Accelerator == "" || a.Accelerator == string(AccNONE) {
		return "CPU"
	}
	return a.Accelerator
}

// ShapeLabel returns Standard or High-RAM.
func (a Assignment) ShapeLabel() string {
	if a.MachineShape == 1 {
		return "High-RAM"
	}
	return "Standard"
}

// CCUInfo represents Google Colab Compute Units balance, burn rate, and hardware eligibility
// from GET /tun/m/ccu-info. Note: Google Colab's API does not expose paid CCU expiration dates.
type CCUInfo struct {
	CurrentBalance        float64  `json:"currentBalance"`
	ConsumptionRateHourly float64  `json:"consumptionRateHourly"`
	AssignmentsCount      int      `json:"assignmentsCount"`
	EligibleGpus          []string `json:"eligibleGpus,omitempty"`
	IneligibleGpus        []string `json:"ineligibleGpus,omitempty"`
	EligibleTpus          []string `json:"eligibleTpus,omitempty"`
	IneligibleTpus        []string `json:"ineligibleTpus,omitempty"`
}

// AssignOptions configures a new runtime allocation request.
type AssignOptions struct {
	Variant          Variant                                       `json:"variant"`
	Accelerator      Accelerator                                   `json:"accelerator"`
	HighRAM          bool                                          `json:"highRam"`
	Persistent       bool                                          `json:"persistent"`
	RetryIntervalSec int                                           `json:"retryIntervalSec"`
	OnStage          func(stage string)                            `json:"-"`
	OnProgress       func(attempt int, stage string, lastErr string) `json:"-"`
}

// RequestError represents a non-2xx HTTP response from Colab API.
type RequestError struct {
	Method     string
	URL        string
	StatusCode int
	Status     string
	Body       string
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("Colab API %s %s 返回 HTTP %d (%s)", e.Method, e.URL, e.StatusCode, e.Status)
}

// Client interacts directly with Google Colab's Tunnel Frontend HTTP API.
type Client struct {
	Domain     string
	Tokens     TokenProvider
	HTTPClient *http.Client // optional override for testing
	Logger     func(level, message string)
}

func (c *Client) logf(level, format string, args ...any) {
	if c.Logger != nil {
		c.Logger(level, fmt.Sprintf(format, args...))
	}
}

// NewClient constructs a Colab API client targeting prod Colab domain.
func NewClient(tokens TokenProvider) *Client {
	return &Client{
		Domain: DefaultColabDomain,
		Tokens: tokens,
	}
}

func (c *Client) httpClient(timeout time.Duration) (*http.Client, error) {
	if c.HTTPClient != nil {
		return c.HTTPClient, nil
	}
	return auth.NewHTTPClient(timeout), nil
}

func (c *Client) doRequest(
	ctx context.Context,
	method string,
	rawURL string,
	extraHeaders map[string]string,
	timeout time.Duration,
) ([]byte, error) {
	token, err := c.Tokens.AccessToken(ctx)
	if err != nil {
		return nil, err
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	if q.Get("authuser") == "" {
		q.Set("authuser", "0")
	}
	u.RawQuery = q.Encode()

	var bodyReader io.Reader
	if strings.EqualFold(method, http.MethodPost) {
		// Google frontend edges may reject body-less POSTs with 411 Length Required.
		bodyReader = bytes.NewReader([]byte("{}"))
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set(ClientAgentHeader, ClientAgentValue)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	client, err := c.httpClient(timeout)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		c.logf("error", "HTTP %s %s 失败 (%s): %v", method, u.Path, elapsed, err)
		return nil, fmt.Errorf("请求 Colab 失败（请检查网络/代理）: %w", err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		c.logf("error", "HTTP %s %s 读取响应失败 (%s): %v", method, u.Path, elapsed, err)
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		cleanBody := strings.TrimSpace(string(StripXSSIPrefix(rawBody)))
		c.logf("error", "HTTP %s %s?%s -> %d (%s) body=%s", method, u.Path, u.RawQuery, resp.StatusCode, elapsed, truncate(cleanBody, 500))
		return nil, &RequestError{
			Method:     method,
			URL:        u.Path,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       cleanBody,
		}
	}

	c.logf("info", "HTTP %s %s -> %d (%s)", method, u.Path, resp.StatusCode, elapsed)
	return StripXSSIPrefix(rawBody), nil
}

// StripXSSIPrefix removes Google's anti-XSSI prefix ")]}'\n" when present.
func StripXSSIPrefix(b []byte) []byte {
	prefix := []byte(XSSIPrefix)
	if bytes.HasPrefix(b, prefix) {
		return b[len(prefix):]
	}
	alt := []byte(")]}'\r\n")
	if bytes.HasPrefix(b, alt) {
		return b[len(alt):]
	}
	return b
}

// ListAssignments fetches all active Colab runtimes for the signed-in account.
func (c *Client) ListAssignments(ctx context.Context) ([]Assignment, error) {
	endpointURL := strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/assignments"
	body, err := c.doRequest(ctx, http.MethodGet, endpointURL, nil, 30*time.Second)
	if err != nil {
		return nil, ExplainError(err, "")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return []Assignment{}, nil
	}
	var resp struct {
		Assignments []Assignment `json:"assignments"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析机器列表响应失败: %w", err)
	}
	now := time.Now()
	for i := range resp.Assignments {
		if sec := resp.Assignments[i].RuntimeProxyInfo.TokenExpiresInSeconds; sec > 0 {
			resp.Assignments[i].RuntimeProxyInfo.ExpiresAt = now.Add(time.Duration(sec) * time.Second)
		}
	}
	if resp.Assignments == nil {
		return []Assignment{}, nil
	}
	return resp.Assignments, nil
}

// GetCCUInfo fetches Colab compute units balance, hourly burn rate, and accelerator eligibility.
func (c *Client) GetCCUInfo(ctx context.Context) (*CCUInfo, error) {
	endpointURL := strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/ccu-info"
	body, err := c.doRequest(ctx, http.MethodGet, endpointURL, nil, 20*time.Second)
	if err != nil {
		return nil, ExplainError(err, "")
	}
	var info CCUInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("解析 CCU 配额失败: %w", err)
	}
	return &info, nil
}

// KeepAlive sends a Tunnel Frontend keep-alive HTTP ping to reset runtime idle timer.
func (c *Client) KeepAlive(ctx context.Context, endpoint string) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return errors.New("endpoint 不能为空")
	}
	keepAliveURL := strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/" + url.PathEscape(endpoint) + "/keep-alive/"
	_, err := c.doRequest(ctx, http.MethodGet, keepAliveURL, map[string]string{
		TunnelHeader: TunnelHeaderValue,
	}, 20*time.Second)
	if err != nil {
		return ExplainError(err, "")
	}
	return nil
}

// Assign provisions a new Colab runtime using the two-phase XSRF /tun/m/assign protocol.
func (c *Client) Assign(ctx context.Context, opts AssignOptions) (*Assignment, error) {
	variant := opts.Variant
	acc := opts.Accelerator
	if variant == "" {
		switch acc {
		case "", AccNONE:
			variant = VariantDefault
			acc = AccNONE
		case AccV5E1, AccV6E1:
			variant = VariantTPU
		default:
			variant = VariantGPU
		}
	}
	if acc == "" {
		acc = AccNONE
	}
	useHighRAM := opts.HighRAM && SupportsHighRAM(acc)

	nbh := UUIDToWebSafeBase64(newUUIDv4())
	assignURL := c.buildAssignURL(nbh, variant, acc, useHighRAM)
	reportProgress := func(attempt int, stage string, lastErrText string) {
		if opts.OnStage != nil {
			opts.OnStage(stage)
		}
		if opts.OnProgress != nil {
			opts.OnProgress(attempt, stage, lastErrText)
		}
	}

	retryInterval := opts.RetryIntervalSec
	if retryInterval <= 0 {
		retryInterval = 15
	}
	if retryInterval < 5 {
		retryInterval = 5
	}
	if retryInterval > 300 {
		retryInterval = 300
	}

	// Snapshot currently active endpoints so we can detect an orphan VM if POST hits GFE's ~30s 503 timeout.
	preExisting := make(map[string]bool)
	if existingList, listErr := c.ListAssignments(ctx); listErr == nil {
		for _, item := range existingList {
			preExisting[item.Endpoint] = true
		}
	}

	// Phase 1: GET /tun/m/assign to obtain XSRF token (or existing assignment).
	var xsrfToken string
	var existing *Assignment
	for getAttempt := 1; ; getAttempt++ {
		reportProgress(getAttempt, "正在获取 Colab 分配令牌 (Phase 1/2)...", "")
		var err error
		xsrfToken, existing, err = c.getAssignToken(ctx, assignURL)
		if err == nil {
			break
		}
		if !opts.Persistent || !isRetryableAssignError(err) {
			return nil, ExplainError(err, string(acc))
		}
		brief := shortErrorSummary(err)
		reportProgress(getAttempt, fmt.Sprintf("获取令牌失败（%s），%d 秒后继续重试...", brief, retryInterval), brief)
		c.logf("warn", "持续申请 Phase 1 遇到 %s，%d 秒后重试（第 %d 次）", brief, retryInterval, getAttempt)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(retryInterval) * time.Second):
		}
	}
	if existing != nil {
		return existing, nil
	}

	// Phase 2: POST /tun/m/assign with X-Goog-Colab-Token header.
	// In persistent mode, keep retrying indefinitely (no expiry) until assigned or canceled by user.
	const finiteMaxRetries = 5
	backoffSchedule := []int{5, 10, 15, 20, 30}
	var lastErr error
	var lastBrief string

	for attempt := 1; ; attempt++ {
		if attempt == 1 {
			reportProgress(attempt, "正在向 Colab 请求分配计算节点 (Phase 2/2)...", "")
		} else if opts.Persistent {
			reportProgress(attempt, fmt.Sprintf("持续申请中：正在发起第 %d 次分配请求...", attempt), lastBrief)
		} else {
			reportProgress(attempt, fmt.Sprintf("正在重新提交分配请求（第 %d/%d 次）...", attempt, finiteMaxRetries+1), lastBrief)
		}

		body, err := c.doRequest(ctx, http.MethodPost, assignURL, map[string]string{
			XSRFTokenHeader: xsrfToken,
		}, 120*time.Second)
		if err == nil {
			var assigned struct {
				Assignment
				Outcome int `json:"outcome"`
			}
			if err := json.Unmarshal(body, &assigned); err != nil {
				return nil, fmt.Errorf("解析申请机器响应失败: %w", err)
			}
			if assigned.Endpoint == "" {
				// outcome=4 (temporary quota/capacity) or outcome=2 can be retried in persistent mode;
				// outcome=5 (denylist) must NEVER be retried.
				if opts.Persistent && assigned.Outcome != 5 && assigned.Outcome != 0 {
					lastErr = explainAssignOutcome(assigned.Outcome, string(body))
					lastBrief = fmt.Sprintf("outcome=%d", assigned.Outcome)
					reportProgress(attempt, fmt.Sprintf("暂未分配到机器（%s），%d 秒后继续第 %d 次尝试...", lastBrief, retryInterval, attempt+1), lastBrief)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(time.Duration(retryInterval) * time.Second):
					}
					continue
				}
				return nil, explainAssignOutcome(assigned.Outcome, string(body))
			}
			res := assigned.Assignment
			if sec := res.RuntimeProxyInfo.TokenExpiresInSeconds; sec > 0 {
				res.RuntimeProxyInfo.ExpiresAt = time.Now().Add(time.Duration(sec) * time.Second)
			}
			if useHighRAM {
				res.MachineShape = 1
			}
			return &res, nil
		}

		lastErr = err
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		var reqErr *RequestError
		if errors.As(err, &reqErr) && isNonRetryableAssignBody(reqErr.Body) {
			c.logf("warn", "检测到不可重试的 Colab 响应，已立即停止重试以避免触发风控")
			break
		}
		if !isRetryableAssignError(err) {
			break
		}

		// Orphan-VM guard: check if the backend actually finished creating a matching runtime despite 503/timeout.
		lastBrief = shortErrorSummary(err)
		reportProgress(attempt, fmt.Sprintf("第 %d 次请求返回 %s，正在检查后端是否已创建成功...", attempt, lastBrief), lastBrief)
		if recovered := c.findNewMatchingAssignment(ctx, preExisting, acc); recovered != nil {
			c.logf("success", "虽收到 %s，但后端已成功分配 %s (%s)，已自动接管！", lastBrief, recovered.Endpoint, recovered.HardwareLabel())
			return recovered, nil
		}

		if !opts.Persistent && attempt > finiteMaxRetries {
			break
		}

		waitSec := retryInterval
		if !opts.Persistent {
			waitSec = backoffSchedule[min(attempt-1, len(backoffSchedule)-1)]
		} else if reqErr != nil && reqErr.StatusCode == 429 && waitSec < 30 {
			waitSec = 30
		}

		if opts.Persistent {
			reportProgress(attempt, fmt.Sprintf("第 %d 次未分配到（%s），%d 秒后继续第 %d 次尝试（无超时，可随时取消）...", attempt, lastBrief, waitSec, attempt+1), lastBrief)
			c.logf("warn", "持续申请第 %d 次遇到 %s，%d 秒后继续下一次尝试", attempt, lastBrief, waitSec)
		} else {
			reportProgress(attempt, fmt.Sprintf("遇到 %s，%d 秒后自动重试 (%d/%d)...", lastBrief, waitSec, attempt, finiteMaxRetries), lastBrief)
			c.logf("warn", "申请机器遇到 %s，将在 %d 秒后进行第 %d/%d 次重试", lastBrief, waitSec, attempt, finiteMaxRetries)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(waitSec) * time.Second):
		}

		// Reconcile same nbh (or regenerate fresh nbh if GET fails with 412/404) before next POST.
		nextToken, reconciled, rErr := c.getAssignToken(ctx, assignURL)
		if rErr == nil {
			if reconciled != nil {
				return reconciled, nil
			}
			if nextToken != "" {
				xsrfToken = nextToken
			}
		} else if opts.Persistent {
			// Generate a fresh nbh in case the old notebook hash got stuck on the server.
			nbh = UUIDToWebSafeBase64(newUUIDv4())
			assignURL = c.buildAssignURL(nbh, variant, acc, useHighRAM)
			if freshTok, freshAs, fErr := c.getAssignToken(ctx, assignURL); fErr == nil {
				if freshAs != nil {
					return freshAs, nil
				}
				if freshTok != "" {
					xsrfToken = freshTok
				}
			}
		}
	}

	return nil, ExplainError(lastErr, string(acc))
}

func isRetryableAssignError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		switch reqErr.StatusCode {
		case 412, 429, 500, 502, 503, 504:
			return true
		default:
			return false
		}
	}
	// Network / dial / read timeout errors are retryable.
	return true
}

func shortErrorSummary(err error) string {
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return fmt.Sprintf("HTTP %d", reqErr.StatusCode)
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || errors.Is(err, context.DeadlineExceeded) {
		return "网络超时"
	}
	return truncate(err.Error(), 60)
}

func (c *Client) findNewMatchingAssignment(ctx context.Context, preExisting map[string]bool, acc Accelerator) *Assignment {
	list, err := c.ListAssignments(ctx)
	if err != nil {
		return nil
	}
	targetAcc := strings.ToUpper(string(acc))
	for i := range list {
		item := list[i]
		if preExisting[item.Endpoint] {
			continue
		}
		itemAcc := strings.ToUpper(item.Accelerator)
		if targetAcc == "" || targetAcc == string(AccNONE) {
			if itemAcc == "" || itemAcc == string(AccNONE) {
				return &item
			}
		} else if itemAcc == targetAcc {
			return &item
		}
	}
	return nil
}

func (c *Client) getAssignToken(ctx context.Context, assignURL string) (string, *Assignment, error) {
	body, err := c.doRequest(ctx, http.MethodGet, assignURL, nil, 45*time.Second)
	if err != nil {
		return "", nil, err
	}
	var raw struct {
		Token            string            `json:"token"`
		Endpoint         string            `json:"endpoint"`
		Accelerator      string            `json:"accelerator"`
		Variant          json.RawMessage   `json:"variant"`
		MachineShape     int               `json:"machineShape"`
		RuntimeProxyInfo *RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", nil, fmt.Errorf("解析 assign 阶段一响应失败: %w", err)
	}
	if raw.Endpoint != "" && raw.RuntimeProxyInfo != nil {
		info := *raw.RuntimeProxyInfo
		if info.TokenExpiresInSeconds > 0 {
			info.ExpiresAt = time.Now().Add(time.Duration(info.TokenExpiresInSeconds) * time.Second)
		}
		return "", &Assignment{
			Endpoint:         raw.Endpoint,
			Accelerator:      raw.Accelerator,
			Variant:          parseVariantInt(raw.Variant),
			MachineShape:     raw.MachineShape,
			RuntimeProxyInfo: info,
		}, nil
	}
	if raw.Token == "" {
		return "", nil, errors.New("Colab 未返回 XSRF Token")
	}
	return raw.Token, nil, nil
}

func parseVariantInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToUpper(s) {
		case "GPU":
			return 1
		case "TPU":
			return 2
		}
	}
	return 0
}

func (c *Client) buildAssignURL(nbh string, variant Variant, acc Accelerator, highRAM bool) string {
	u, _ := url.Parse(strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/assign")
	q := u.Query()
	q.Set("nbh", nbh)
	if variant != "" {
		q.Set("variant", string(variant))
	}
	if acc != "" {
		q.Set("accelerator", string(acc))
	}
	if highRAM {
		q.Set("shape", "hm")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Unassign releases/stops an assigned Colab runtime using two-phase XSRF unassign.
func (c *Client) Unassign(ctx context.Context, endpoint string) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return errors.New("endpoint 不能为空")
	}
	unassignURL := strings.TrimRight(c.Domain, "/") + TunnelEndpoint + "/unassign/" + url.PathEscape(endpoint)

	// Phase 1: GET XSRF token.
	body, err := c.doRequest(ctx, http.MethodGet, unassignURL, nil, 30*time.Second)
	if err != nil {
		return ExplainError(err, "")
	}
	var tokenResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return fmt.Errorf("解析释放 Token 失败: %w", err)
	}
	if tokenResp.Token == "" {
		return errors.New("未获取到释放操作所需的 XSRF Token")
	}

	// Phase 2: POST with XSRF token.
	_, err = c.doRequest(ctx, http.MethodPost, unassignURL, map[string]string{
		XSRFTokenHeader: tokenResp.Token,
	}, 30*time.Second)
	if err != nil {
		return ExplainError(err, "")
	}
	return nil
}

// UUIDToWebSafeBase64 matches google-colab-cli's nbh encoding.
func UUIDToWebSafeBase64(uuidStr string) string {
	transformed := strings.ReplaceAll(uuidStr, "-", "_")
	if len(uuidStr) < 44 {
		transformed += strings.Repeat(".", 44-len(uuidStr))
	}
	return transformed
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ExplainError translates Colab HTTP errors into clear Chinese user-facing messages.
func ExplainError(err error, accelerator string) error {
	var reqErr *RequestError
	if !errors.As(err, &reqErr) {
		return err
	}
	switch reqErr.StatusCode {
	case 400:
		if accelerator != "" && accelerator != string(AccNONE) {
			return fmt.Errorf("Colab 拒绝了加速器 %s（HTTP 400）：当前账号可能没有该型号额度或不支持高内存规格，请尝试 T4 或 CPU", accelerator)
		}
		return fmt.Errorf("请求参数被 Colab 拒绝（HTTP 400）: %s", truncate(reqErr.Body, 160))
	case 401:
		return errors.New("身份认证已失效（HTTP 401），请重新登录 Google 账号")
	case 403:
		return errors.New("无权访问 Colab API（HTTP 403），请确认账号已开通 Colab 并授权了 colaboratory 权限")
	case 404:
		return errors.New("目标机器不存在或已被回收（HTTP 404），请刷新机器列表")
	case 412:
		return errors.New("申请机器被拒绝（HTTP 412）：可能已达到同时运行的机器数量上限，或该型号当前配额不足，请先释放闲置机器或更换型号")
	case 429:
		return errors.New("请求过于频繁或达到并发限制（HTTP 429），请稍后重试")
	case 502, 503, 504:
		trimmed := strings.TrimSpace(reqErr.Body)
		if strings.HasPrefix(strings.ToLower(trimmed), "<!doctype html") || strings.HasPrefix(strings.ToLower(trimmed), "<html") {
			hw := accelerator
			if hw == "" || hw == string(AccNONE) {
				hw = "目标机型"
			}
			return fmt.Errorf("Google 前端网关 30s 超时（HTTP %d）：%s 当前冷启动较慢或库存紧张，多次重试仍未分配成功；可稍后再试、先换 T4/其他型号，或尝试在网页版 Colab 激活一次该机型", reqErr.StatusCode, hw)
		}
		detail := ""
		if body := truncate(trimmed, 200); body != "" {
			detail = fmt.Sprintf("（服务端返回：%s）", body)
		}
		return fmt.Errorf("Colab 后端暂时不可用（HTTP %d）%s：可能是该型号库存紧张或暂不可用，请稍后重试或更换规格", reqErr.StatusCode, detail)
	default:
		return fmt.Errorf("Colab 返回 HTTP %d: %s", reqErr.StatusCode, truncate(reqErr.Body, 180))
	}
}

func isNonRetryableAssignBody(body string) bool {
	var parsed struct {
		Outcome int `json:"outcome"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && (parsed.Outcome == 4 || parsed.Outcome == 5) {
		return true
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "denylist") || strings.Contains(lower, "forbidden")
}

func explainAssignOutcome(outcome int, rawBody string) error {
	switch outcome {
	case 2:
		return errors.New("Colab 拒绝分配（outcome=2）：已达到并发机器数量上限，请先释放闲置机器")
	case 4:
		return errors.New("Colab 拒绝分配（outcome=4）：当前账号配额/算力单元不足，无法分配该规格，请更换 CPU/T4 或检查余额")
	case 5:
		return errors.New("Colab 拒绝分配（outcome=5）：账号被临时风控或限制自动化分配，请勿频繁重试，先在浏览器打开 Colab 验证")
	default:
		return fmt.Errorf("Colab 未返回可用机器（outcome=%d，原始响应：%s）", outcome, truncate(rawBody, 220))
	}
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
