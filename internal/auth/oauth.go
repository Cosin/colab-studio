package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// Google Cloud SDK / official google-colab-cli public desktop OAuth2 client.
	DefaultClientID     = "764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com"
	DefaultClientSecret = "d-FL95Q19q7MQmFpd7hHD0Ty"
	RemoteRedirectURI   = "https://sdk.cloud.google.com/applicationdefaultauthcode.html"
)

var PublicScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/colaboratory",
	"https://www.googleapis.com/auth/drive.file",
}

// UserInfo holds basic Google account identity info.
type UserInfo struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture,omitempty"`
}

// StoredAuth is persisted on disk under user config directory.
type StoredAuth struct {
	Token    *oauth2.Token `json:"token"`
	UserInfo *UserInfo     `json:"userInfo,omitempty"`
}

// Manager manages OAuth2 login, token refresh, and persistence.
type Manager struct {
	mu        sync.RWMutex
	tokenPath string
	token     *oauth2.Token
	userInfo  *UserInfo

	// Active local OAuth flow cancel function (if user restarts login).
	loginMu     sync.Mutex
	loginCancel context.CancelFunc
}

// NewManager creates an auth Manager storing tokens in configDir/token.json.
func NewManager(configDir string) (*Manager, error) {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	m := &Manager{
		tokenPath: filepath.Join(configDir, "token.json"),
	}
	_ = m.loadFromDisk()
	return m, nil
}

// IsAuthenticated reports whether a token (or refresh token) is stored.
func (m *Manager) IsAuthenticated() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.token != nil && (m.token.AccessToken != "" || m.token.RefreshToken != "")
}

// User returns cached user info if available.
func (m *Manager) User() *UserInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.userInfo == nil {
		return nil
	}
	cp := *m.userInfo
	return &cp
}

// Logout removes stored credentials in memory and on disk.
func (m *Manager) Logout() error {
	m.CancelPendingLogin()
	m.mu.Lock()
	m.token = nil
	m.userInfo = nil
	path := m.tokenPath
	m.mu.Unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// CancelPendingLogin cancels any in-flight localhost OAuth listener.
func (m *Manager) CancelPendingLogin() {
	m.loginMu.Lock()
	cancel := m.loginCancel
	m.loginCancel = nil
	m.loginMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) oauthConfig(redirectURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     DefaultClientID,
		ClientSecret: DefaultClientSecret,
		Endpoint:     google.Endpoint,
		RedirectURL:  redirectURL,
		Scopes:       PublicScopes,
	}
}

// BuildManualAuthURL builds the copy-paste OAuth URL (same flow as google-colab-cli).
func (m *Manager) BuildManualAuthURL() string {
	cfg := m.oauthConfig(RemoteRedirectURI)
	return cfg.AuthCodeURL(
		randomState(),
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
		oauth2.SetAuthURLParam("token_usage", "remote"),
	)
}

// CompleteManualLogin exchanges a pasted authorization code from RemoteRedirectURI.
func (m *Manager) CompleteManualLogin(ctx context.Context, code string) (*UserInfo, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("授权码不能为空")
	}
	cfg := m.oauthConfig(RemoteRedirectURI)
	httpClient := NewHTTPClient(30 * time.Second)
	oauthCtx := context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	tok, err := cfg.Exchange(oauthCtx, code)
	if err != nil {
		return nil, fmt.Errorf("授权码换取 Token 失败: %w", err)
	}
	return m.finalizeLogin(ctx, tok)
}

// StartBrowserLogin starts a temporary localhost callback server, opens the browser,
// and waits until Google redirects back with the authorization code.
// onURL is invoked with the authorization URL immediately after the listener binds.
func (m *Manager) StartBrowserLogin(ctx context.Context, openBrowser bool, onURL func(authURL string)) (*UserInfo, error) {
	m.CancelPendingLogin()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("无法监听本地回调端口: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://localhost:%d", port)
	state := randomState()
	cfg := m.oauthConfig(redirectURI)
	authURL := cfg.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
	)

	loginCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	m.loginMu.Lock()
	m.loginCancel = cancel
	m.loginMu.Unlock()
	defer func() {
		cancel()
		m.loginMu.Lock()
		m.loginCancel = nil
		m.loginMu.Unlock()
	}()

	type callbackResult struct {
		code string
		err  error
	}
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errMsg := q.Get("error"); errMsg != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, renderCallbackPage(false, "授权已取消或失败: "+errMsg))
			select {
			case resultCh <- callbackResult{err: fmt.Errorf("Google 授权拒绝: %s", errMsg)}:
			default:
			}
			return
		}
		if q.Get("state") != state {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, renderCallbackPage(false, "State 校验失败，请重试登录"))
			return
		}
		code := q.Get("code")
		if code == "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, renderCallbackPage(false, "未收到授权码"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, renderCallbackPage(true, "授权成功！你可以关闭此标签页并返回 Colab 桌面工具。"))
		select {
		case resultCh <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if onURL != nil {
		onURL(authURL)
	}
	if openBrowser {
		_ = OpenExternalURL(authURL)
	}

	select {
	case <-loginCtx.Done():
		if errors.Is(loginCtx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("等待浏览器授权超时（5分钟），请重试或改用手动授权码登录")
		}
		return nil, errors.New("登录已取消")
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		httpClient := NewHTTPClient(30 * time.Second)
		oauthCtx := context.WithValue(ctx, oauth2.HTTPClient, httpClient)
		tok, err := cfg.Exchange(oauthCtx, res.code)
		if err != nil {
			return nil, fmt.Errorf("换取 OAuth Token 失败（请检查网络连接）: %w", err)
		}
		return m.finalizeLogin(ctx, tok)
	}
}

func (m *Manager) finalizeLogin(ctx context.Context, tok *oauth2.Token) (*UserInfo, error) {
	m.mu.Lock()
	m.token = tok
	m.mu.Unlock()

	user, err := m.FetchUserInfo(ctx)
	if err != nil {
		// Still save the token even if userinfo fetch fails momentarily.
		_ = m.saveToDisk()
		return nil, nil
	}
	m.mu.Lock()
	m.userInfo = user
	m.mu.Unlock()
	if err := m.saveToDisk(); err != nil {
		return user, fmt.Errorf("保存凭据失败: %w", err)
	}
	return user, nil
}

// AccessToken returns a valid (auto-refreshed if expired) Bearer access token.
func (m *Manager) AccessToken(ctx context.Context) (string, error) {
	m.mu.RLock()
	tok := m.token
	m.mu.RUnlock()
	if tok == nil {
		return "", errors.New("尚未登录 Google 账号")
	}
	// Fast path if token is valid with >60s margin.
	if tok.AccessToken != "" && (tok.Expiry.IsZero() || time.Until(tok.Expiry) > 60*time.Second) {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		return "", errors.New("登录凭据已过期且缺少 Refresh Token，请重新登录")
	}

	httpClient := NewHTTPClient(30 * time.Second)
	oauthCtx := context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	cfg := m.oauthConfig(RemoteRedirectURI)
	ts := cfg.TokenSource(oauthCtx, tok)
	newTok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("刷新 Google OAuth Token 失败，请重新登录: %w", err)
	}

	m.mu.Lock()
	if newTok.RefreshToken == "" {
		newTok.RefreshToken = tok.RefreshToken
	}
	m.token = newTok
	m.mu.Unlock()
	_ = m.saveToDisk()

	return newTok.AccessToken, nil
}

// FetchUserInfo queries Google OAuth2 userinfo endpoint.
func (m *Manager) FetchUserInfo(ctx context.Context) (*UserInfo, error) {
	accessToken, err := m.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	httpClient := NewHTTPClient(20 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("userinfo HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var info UserInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.userInfo = &info
	m.mu.Unlock()
	_ = m.saveToDisk()
	return &info, nil
}

func (m *Manager) loadFromDisk() error {
	data, err := os.ReadFile(m.tokenPath)
	if err != nil {
		return err
	}
	var stored StoredAuth
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	m.mu.Lock()
	m.token = stored.Token
	m.userInfo = stored.UserInfo
	m.mu.Unlock()
	return nil
}

func (m *Manager) saveToDisk() error {
	m.mu.RLock()
	stored := StoredAuth{
		Token:    m.token,
		UserInfo: m.userInfo,
	}
	path := m.tokenPath
	m.mu.RUnlock()

	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// NewHTTPTransport builds a standard http.Transport respecting system/environment proxy variables.
func NewHTTPTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   20 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// NewHTTPClient creates an http.Client with the specified timeout.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: NewHTTPTransport(),
		Timeout:   timeout,
	}
}

// OpenExternalURL opens a URL in the OS default browser.
func OpenExternalURL(rawURL string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	case "darwin":
		return exec.Command("open", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}

func randomState() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func renderCallbackPage(ok bool, message string) string {
	color := "#10b981"
	title := "授权成功"
	if !ok {
		color = "#ef4444"
		title = "授权失败"
	}
	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>%s - Colab Studio</title>
<style>
body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0b1020;color:#e5e7eb;font-family:system-ui,-apple-system,sans-serif}
.card{background:#111827;border:1px solid #1f2937;border-radius:14px;padding:32px 40px;max-width:440px;text-align:center;box-shadow:0 20px 50px rgba(0,0,0,.4)}
.dot{width:48px;height:48px;border-radius:50%%;background:%s22;color:%s;display:grid;place-items:center;margin:0 auto 16px;font-size:24px;font-weight:700}
h1{font-size:20px;margin:0 0 8px}p{font-size:14px;color:#9ca3af;margin:0;line-height:1.6}
</style></head>
<body><div class="card"><div class="dot">%s</div><h1>%s</h1><p>%s</p></div></body></html>`,
		title, color, color, map[bool]string{true: "✓", false: "✕"}[ok], title, message)
}
