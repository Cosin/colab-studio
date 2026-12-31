package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"colab-gui/internal/auth"
	"colab-gui/internal/colab"
	"colab-gui/internal/keepalive"
	"colab-gui/internal/notify"
	"colab-gui/internal/tailscale"
	"colab-gui/internal/tunnel"
)

// LogEntry represents a single timestamped event shown in the UI console.
type LogEntry struct {
	ID      int64  `json:"id"`
	Time    string `json:"time"`
	Level   string `json:"level"` // info | success | warn | error
	Message string `json:"message"`
}

// Notice is pushed asynchronously to show toast notifications in the UI.
type Notice struct {
	Level   string `json:"level"` // info | success | warn | error
	Message string `json:"message"`
}

// PendingAssign tracks an in-flight runtime allocation so the homepage can display live progress.
type PendingAssign struct {
	ID               string    `json:"id"`
	Alias            string    `json:"alias,omitempty"`
	Variant          string    `json:"variant"`
	Accelerator      string    `json:"accelerator"`
	Hardware         string    `json:"hardware"`
	HighRAM          bool      `json:"highRam"`
	Persistent       bool      `json:"persistent"`
	RetryIntervalSec int       `json:"retryIntervalSec"`
	Attempt          int       `json:"attempt"`
	LastError        string    `json:"lastError,omitempty"`
	Stage            string    `json:"stage"`
	StartedAt        time.Time `json:"startedAt"`
	ElapsedSec       int64     `json:"elapsedSec"`
}

type pendingAssignEntry struct {
	info   PendingAssign
	cancel context.CancelFunc
}

// DriveMountState tracks Google Drive mount lifecycle for a single runtime.
type DriveMountState struct {
	Endpoint  string `json:"endpoint"`
	Status    string `json:"status"` // idle | mounting | awaiting_auth | mounted | unmounting | error
	MountPath string `json:"mountPath"`
	Stage     string `json:"stage,omitempty"`
	AuthURL   string `json:"authUrl,omitempty"`
	Output    string `json:"output,omitempty"`
	Error     string `json:"error,omitempty"`
}

type driveMountEntry struct {
	state     DriveMountState
	cancel    context.CancelFunc
	confirmCh chan struct{}
}

// TailscaleState tracks Tailscale provisioning & node status for a single runtime.
type TailscaleState struct {
	Endpoint string `json:"endpoint"`
	Status   string `json:"status"` // idle | connecting | connected | error
	Stage    string `json:"stage,omitempty"`
	IP       string `json:"ip,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	DNSName  string `json:"dnsName,omitempty"`
	Error    string `json:"error,omitempty"`
}

type tailscaleEntry struct {
	state  TailscaleState
	cancel context.CancelFunc
}

// SavedNotebook represents a user-saved local .ipynb file for quick or automatic execution.
type SavedNotebook struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	CellCount int    `json:"cellCount"`
}

// NotebookRunState tracks the live execution of an .ipynb file on a Colab runtime.
type NotebookRunState struct {
	Endpoint     string    `json:"endpoint"`
	NotebookPath string    `json:"notebookPath"`
	NotebookName string    `json:"notebookName"`
	Status       string    `json:"status"` // idle | running | completed | error | canceled
	CurrentCell  int       `json:"currentCell"`
	TotalCells   int       `json:"totalCells"`
	CellTitle    string    `json:"cellTitle,omitempty"`
	Stage        string    `json:"stage,omitempty"`
	Output       string    `json:"output,omitempty"`
	Error        string    `json:"error,omitempty"`
	StartedAt    time.Time `json:"startedAt,omitempty"`
	FinishedAt   time.Time `json:"finishedAt,omitempty"`
}

type notebookRunEntry struct {
	state    NotebookRunState
	kernelID string
	cancel   context.CancelFunc
}

// RuntimeView combines Colab assignment metadata with local keep-alive & tunnel status.
type RuntimeView struct {
	Endpoint        string                `json:"endpoint"`
	Alias           string                `json:"alias"`
	Hardware        string                `json:"hardware"`
	Variant         string                `json:"variant"`
	Shape           string                `json:"shape"`
	ProxyURL        string                `json:"proxyUrl"`
	TokenExpiresAt  string                `json:"tokenExpiresAt,omitempty"`
	TokenRemainingS int64                 `json:"tokenRemainingSec"`
	SSHConnected    bool                  `json:"sshConnected"`
	KeepAlive       *keepalive.Status     `json:"keepAlive,omitempty"`
	SSHBridge       *tunnel.SSHBridgeInfo `json:"sshBridge,omitempty"`
	Drive           *DriveMountState      `json:"drive,omitempty"`
	Tailscale       *TailscaleState       `json:"tailscale,omitempty"`
	Notebook        *NotebookRunState     `json:"notebook,omitempty"`
}

// AppState is the complete snapshot pushed to the MyGo frontend.
type AppState struct {
	Authenticated   bool                 `json:"authenticated"`
	LoginPending    bool                 `json:"loginPending"`
	AuthURL         string               `json:"authUrl,omitempty"`
	User            *auth.UserInfo       `json:"user,omitempty"`
	Webhook         notify.WebhookConfig `json:"webhook"`
	Tailscale       tailscale.Config     `json:"tailscale"`
	Notebooks       []SavedNotebook      `json:"notebooks"`
	NotebookEnv     string               `json:"notebookEnv"`
	CCU             *colab.CCUInfo       `json:"ccu,omitempty"`
	Runtimes        []RuntimeView        `json:"runtimes"`
	PendingAssigns  []PendingAssign      `json:"pendingAssigns"`
	LastAssignError string               `json:"lastAssignError,omitempty"`
	Forwards        []tunnel.ForwardRule `json:"forwards"`
	SSHKeyPath      string               `json:"sshKeyPath"`
	SSHPublicKey    string               `json:"sshPublicKey"`
	ConfigDir       string               `json:"configDir"`
	LogFilePath     string               `json:"logFilePath"`
	LastSyncAt      string               `json:"lastSyncAt,omitempty"`
	Logs            []LogEntry           `json:"logs"`
}

// AssignRequest is sent from the frontend to provision a new Colab runtime.
type AssignRequest struct {
	Alias            string `json:"alias"`
	Variant          string `json:"variant"`     // DEFAULT | GPU | TPU
	Accelerator      string `json:"accelerator"` // NONE | T4 | L4 | G4 | A100 | H100 | V5E1 | V6E1
	HighRAM          bool   `json:"highRam"`
	AutoKeep         bool   `json:"autoKeep"`
	KeepSec          int    `json:"keepSec"`
	AutoTailscale    bool   `json:"autoTailscale"`
	AutoNotebookPath string `json:"autoNotebookPath"`
	Persistent       bool   `json:"persistent"`
	RetryIntervalSec int    `json:"retryIntervalSec"`
}

// ForwardRequest is sent from the frontend to start a port-forwarding rule.
type ForwardRequest struct {
	Endpoint   string `json:"endpoint"`
	Name       string `json:"name"`
	Mode       string `json:"mode"` // "local" (-L) | "remote" (-R)
	LocalPort  int    `json:"localPort"`
	RemoteHost string `json:"remoteHost"`
	RemotePort int    `json:"remotePort"`
}

type persistedSettings struct {
	Aliases     map[string]string    `json:"aliases"`
	Webhook     notify.WebhookConfig `json:"webhook"`
	Tailscale   tailscale.Config     `json:"tailscale"`
	Notebooks   []SavedNotebook      `json:"notebooks,omitempty"`
	NotebookEnv string               `json:"notebookEnv,omitempty"`
}

// EventSink receives real-time updates to broadcast to MyGo windows and handles native dialogs.
type EventSink interface {
	EmitState(state AppState)
	EmitLog(entry LogEntry)
	EmitNotice(notice Notice)
	PickNotebookFile(ctx context.Context) (string, error)
}

// ColabApp is the MyGo-bound service backing the visualization tool.
type ColabApp struct {
	mu           sync.RWMutex
	configDir    string
	settingsPath string
	logFilePath  string
	settings     persistedSettings

	authMgr   *auth.Manager
	colabCli  *colab.Client
	tsCli     *tailscale.Client
	keepMgr   *keepalive.Manager
	tunnelMgr *tunnel.Manager
	sink      EventSink

	assignments     map[string]colab.Assignment
	pendingAssigns  map[string]*pendingAssignEntry
	driveMounts     map[string]*driveMountEntry
	tailscaleNodes  map[string]*tailscaleEntry
	notebookRuns    map[string]*notebookRunEntry
	assignSeq       atomic.Int64
	lastAssignError string
	ccu             *colab.CCUInfo
	lastSyncAt      time.Time

	loginPending bool
	authURL      string

	logMu   sync.Mutex
	logFile *os.File
	logs    []LogEntry
	logSeq  int64
}

// NewColabApp initializes all managers and loads persisted configuration.
func NewColabApp(sink EventSink) (*ColabApp, error) {
	baseDir, err := os.UserConfigDir()
	if err != nil {
		baseDir = "."
	}
	configDir := filepath.Join(baseDir, "colab-gui")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create app config dir: %w", err)
	}

	logPath := filepath.Join(configDir, "colab-studio.log")
	logFile := openLogFile(logPath)

	app := &ColabApp{
		configDir:      configDir,
		settingsPath:   filepath.Join(configDir, "settings.json"),
		logFilePath:    logPath,
		logFile:        logFile,
		settings:       persistedSettings{Aliases: make(map[string]string), Tailscale: tailscale.DefaultConfig()},
		tsCli:          tailscale.NewClient(),
		sink:           sink,
		assignments:    make(map[string]colab.Assignment),
		pendingAssigns: make(map[string]*pendingAssignEntry),
		driveMounts:    make(map[string]*driveMountEntry),
		tailscaleNodes: make(map[string]*tailscaleEntry),
		notebookRuns:   make(map[string]*notebookRunEntry),
	}
	app.loadSettings()

	authMgr, err := auth.NewManager(configDir)
	if err != nil {
		return nil, err
	}
	app.authMgr = authMgr
	app.colabCli = colab.NewClient(authMgr)
	app.colabCli.Logger = app.addLog

	tunnelMgr, err := tunnel.NewManager(filepath.Join(configDir, "ssh"), tunnel.Callbacks{
		ResolveTarget: app.resolveRuntimeTarget,
		OnChange:      app.broadcastState,
		OnLog:         app.addLog,
	})
	if err != nil {
		return nil, err
	}
	app.tunnelMgr = tunnelMgr

	app.keepMgr = keepalive.NewManager(app.colabCli, keepalive.Callbacks{
		OnChange:       app.broadcastState,
		OnLog:          app.addLog,
		OnSSHHeartbeat: app.tunnelMgr.SendSSHKeepAlive,
		OnRefreshToken: func(ctx context.Context) {
			_, _ = app.Refresh(ctx)
		},
	})

	app.addLog("info", "Colab Studio 已启动（纯 Go 原生 API 模式，日志文件："+logPath+"）")
	return app, nil
}

func openLogFile(path string) *os.File {
	if fi, err := os.Stat(path); err == nil && fi.Size() > 5<<20 {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil
	}
	return f
}

// Close stops all background keep-alive workers, pending assigns, SSH tunnels, and closes log file.
func (a *ColabApp) Close() {
	a.mu.Lock()
	for id, p := range a.pendingAssigns {
		p.cancel()
		delete(a.pendingAssigns, id)
	}
	for ep, d := range a.driveMounts {
		if d.cancel != nil {
			d.cancel()
		}
		delete(a.driveMounts, ep)
	}
	for ep, ts := range a.tailscaleNodes {
		if ts.cancel != nil {
			ts.cancel()
		}
		delete(a.tailscaleNodes, ep)
	}
	for ep, nb := range a.notebookRuns {
		if nb.cancel != nil {
			nb.cancel()
		}
		delete(a.notebookRuns, ep)
	}
	a.mu.Unlock()

	if a.authMgr != nil {
		a.authMgr.CancelPendingLogin()
	}
	if a.keepMgr != nil {
		a.keepMgr.StopAll()
	}
	if a.tunnelMgr != nil {
		a.tunnelMgr.StopAll()
	}
	a.logMu.Lock()
	if a.logFile != nil {
		_ = a.logFile.Close()
		a.logFile = nil
	}
	a.logMu.Unlock()
}

// GetState returns the full current state for the frontend.
func (a *ColabApp) GetState() AppState {
	now := time.Now()

	a.mu.RLock()
	authOK := a.authMgr.IsAuthenticated()
	loginPending := a.loginPending
	authURL := a.authURL
	user := a.authMgr.User()
	webhookCfg := a.settings.Webhook
	if webhookCfg.Format == "" {
		webhookCfg.Format = "auto"
	}
	tsCfg := a.settings.Tailscale
	if tsCfg.HostnamePrefix == "" {
		tsCfg.HostnamePrefix = "colab"
	}
	if tsCfg.Tags == "" {
		tsCfg.Tags = "tag:colab"
	}
	lastAssignErr := a.lastAssignError
	var ccuCopy *colab.CCUInfo
	if a.ccu != nil {
		c := *a.ccu
		ccuCopy = &c
	}
	lastSync := ""
	if !a.lastSyncAt.IsZero() {
		lastSync = a.lastSyncAt.Format("15:04:05")
	}
	assignments := make([]colab.Assignment, 0, len(a.assignments))
	for _, as := range a.assignments {
		assignments = append(assignments, as)
	}
	pending := make([]PendingAssign, 0, len(a.pendingAssigns))
	for _, p := range a.pendingAssigns {
		item := p.info
		item.ElapsedSec = max(int64(now.Sub(item.StartedAt).Seconds()), 0)
		pending = append(pending, item)
	}
	aliases := make(map[string]string, len(a.settings.Aliases))
	for k, v := range a.settings.Aliases {
		aliases[k] = v
	}
	driveMap := make(map[string]DriveMountState, len(a.driveMounts))
	for ep, d := range a.driveMounts {
		driveMap[ep] = d.state
	}
	tsMap := make(map[string]TailscaleState, len(a.tailscaleNodes))
	for ep, ts := range a.tailscaleNodes {
		tsMap[ep] = ts.state
	}
	nbMap := make(map[string]NotebookRunState, len(a.notebookRuns))
	for ep, nb := range a.notebookRuns {
		nbMap[ep] = nb.state
	}
	savedNotebooks := make([]SavedNotebook, len(a.settings.Notebooks))
	copy(savedNotebooks, a.settings.Notebooks)
	nbEnv := a.settings.NotebookEnv
	a.mu.RUnlock()

	keepMap := a.keepMgr.Snapshot()
	bridgeMap := a.tunnelMgr.ListBridges()
	sshConnected := a.tunnelMgr.ConnectedEndpoints()
	forwards := a.tunnelMgr.ListForwards()
	keyPath, pubKey := a.tunnelMgr.KeyInfo()

	sort.Slice(assignments, func(i, j int) bool {
		return assignments[i].Endpoint < assignments[j].Endpoint
	})
	sort.Slice(pending, func(i, j int) bool {
		return pending[i].StartedAt.Before(pending[j].StartedAt)
	})

	runtimes := make([]RuntimeView, 0, len(assignments))
	for _, as := range assignments {
		var expiresAtStr string
		var remSec int64
		if !as.RuntimeProxyInfo.ExpiresAt.IsZero() {
			expiresAtStr = as.RuntimeProxyInfo.ExpiresAt.Format("15:04:05")
			remSec = max(int64(as.RuntimeProxyInfo.ExpiresAt.Sub(now).Seconds()), 0)
		}
		rv := RuntimeView{
			Endpoint:        as.Endpoint,
			Alias:           aliases[as.Endpoint],
			Hardware:        as.HardwareLabel(),
			Variant:         as.VariantLabel(),
			Shape:           as.ShapeLabel(),
			ProxyURL:        as.RuntimeProxyInfo.URL,
			TokenExpiresAt:  expiresAtStr,
			TokenRemainingS: remSec,
			SSHConnected:    sshConnected[as.Endpoint],
		}
		if ks, ok := keepMap[as.Endpoint]; ok {
			ksCopy := ks
			rv.KeepAlive = &ksCopy
		}
		if br, ok := bridgeMap[as.Endpoint]; ok {
			brCopy := br
			rv.SSHBridge = &brCopy
		}
		if dr, ok := driveMap[as.Endpoint]; ok {
			drCopy := dr
			rv.Drive = &drCopy
		}
		if ts, ok := tsMap[as.Endpoint]; ok {
			tsCopy := ts
			rv.Tailscale = &tsCopy
		}
		if nb, ok := nbMap[as.Endpoint]; ok {
			nbCopy := nb
			rv.Notebook = &nbCopy
		}
		runtimes = append(runtimes, rv)
	}

	a.logMu.Lock()
	logsCopy := make([]LogEntry, len(a.logs))
	copy(logsCopy, a.logs)
	a.logMu.Unlock()

	return AppState{
		Authenticated:   authOK,
		LoginPending:    loginPending,
		AuthURL:         authURL,
		User:            user,
		Webhook:         webhookCfg,
		Tailscale:       tsCfg,
		Notebooks:       savedNotebooks,
		NotebookEnv:     nbEnv,
		CCU:             ccuCopy,
		Runtimes:        runtimes,
		PendingAssigns:  pending,
		LastAssignError: lastAssignErr,
		Forwards:        forwards,
		SSHKeyPath:      keyPath,
		SSHPublicKey:    pubKey,
		ConfigDir:       a.configDir,
		LogFilePath:     a.logFilePath,
		LastSyncAt:      lastSync,
		Logs:            logsCopy,
	}
}

// StartBrowserLogin begins the automatic localhost OAuth2 flow in the system browser.
func (a *ColabApp) StartBrowserLogin() (AppState, error) {
	a.mu.Lock()
	a.loginPending = true
	a.authURL = ""
	a.mu.Unlock()
	a.addLog("info", "正在打开浏览器进行 Google OAuth2 授权...")
	a.broadcastState()

	go func() {
		user, err := a.authMgr.StartBrowserLogin(context.Background(), true, func(u string) {
			a.mu.Lock()
			a.authURL = u
			a.mu.Unlock()
			a.broadcastState()
		})

		a.mu.Lock()
		a.loginPending = false
		a.authURL = ""
		a.mu.Unlock()

		if err != nil {
			a.addLog("error", "登录未完成: "+err.Error())
			a.broadcastState()
			return
		}
		email := "Google 账号"
		if user != nil && user.Email != "" {
			email = user.Email
		}
		a.addLog("success", "已登录 "+email+"，正在同步 Colab 机器列表...")
		a.broadcastState()
		_, _ = a.Refresh(context.Background())
	}()

	return a.GetState(), nil
}

// CancelLogin cancels an in-progress browser login.
func (a *ColabApp) CancelLogin() AppState {
	a.authMgr.CancelPendingLogin()
	a.mu.Lock()
	a.loginPending = false
	a.authURL = ""
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// GetManualAuthURL returns the remote copy-paste OAuth URL and optionally opens it.
func (a *ColabApp) GetManualAuthURL(openBrowser bool) string {
	u := a.authMgr.BuildManualAuthURL()
	if openBrowser {
		_ = auth.OpenExternalURL(u)
	}
	return u
}

// CompleteManualLogin exchanges a pasted Google authorization code.
func (a *ColabApp) CompleteManualLogin(ctx context.Context, code string) (AppState, error) {
	user, err := a.authMgr.CompleteManualLogin(ctx, code)
	if err != nil {
		a.addLog("error", "手动授权失败: "+err.Error())
		return a.GetState(), err
	}
	email := "Google 账号"
	if user != nil && user.Email != "" {
		email = user.Email
	}
	a.addLog("success", "手动授权成功："+email)
	_, _ = a.Refresh(ctx)
	return a.GetState(), nil
}

// Logout signs out and stops all local keep-alive / tunnel tasks.
func (a *ColabApp) Logout() (AppState, error) {
	a.keepMgr.StopAll()
	a.tunnelMgr.StopAll()
	a.mu.Lock()
	for id, p := range a.pendingAssigns {
		p.cancel()
		delete(a.pendingAssigns, id)
	}
	for ep, d := range a.driveMounts {
		if d.cancel != nil {
			d.cancel()
		}
		delete(a.driveMounts, ep)
	}
	for ep, ts := range a.tailscaleNodes {
		if ts.cancel != nil {
			ts.cancel()
		}
		delete(a.tailscaleNodes, ep)
	}
	for ep, nb := range a.notebookRuns {
		if nb.cancel != nil {
			nb.cancel()
		}
		delete(a.notebookRuns, ep)
	}
	a.mu.Unlock()

	if err := a.authMgr.Logout(); err != nil {
		return a.GetState(), err
	}
	a.mu.Lock()
	a.assignments = make(map[string]colab.Assignment)
	a.ccu = nil
	a.lastSyncAt = time.Time{}
	a.lastAssignError = ""
	a.mu.Unlock()
	a.addLog("info", "已退出 Google 账号并停止所有本地保活与转发任务")
	a.broadcastState()
	return a.GetState(), nil
}

// SetWebhook saves and persists the user's Webhook notification configuration.
func (a *ColabApp) SetWebhook(cfg notify.WebhookConfig) (AppState, error) {
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.Format == "" {
		cfg.Format = "auto"
	}
	if cfg.Enabled && cfg.URL == "" {
		return a.GetState(), errors.New("开启 Webhook 通知时必须填写 Webhook URL")
	}
	a.mu.Lock()
	a.settings.Webhook = cfg
	a.mu.Unlock()
	a.saveSettings()

	if cfg.Enabled {
		a.addLog("success", fmt.Sprintf("已启用 Webhook 通知（格式=%s）", notify.DetectFormat(cfg.URL, cfg.Format)))
	} else {
		a.addLog("info", "已关闭 Webhook 通知")
	}
	a.broadcastState()
	return a.GetState(), nil
}

// TestWebhook sends a test message to verify the configured Webhook URL.
func (a *ColabApp) TestWebhook(ctx context.Context, cfg notify.WebhookConfig) (string, error) {
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.Format == "" {
		cfg.Format = "auto"
	}
	code, respText, err := notify.Send(ctx, cfg, notify.Payload{
		Event:   "webhook.test",
		Title:   "🔔 Colab Studio Webhook 测试通知",
		Message: "这是一条测试消息。申请到 Colab 机器后，你将通过此渠道收到实时通知。",
	})
	if err != nil {
		a.addLog("error", "Webhook 测试发送失败: "+err.Error())
		return "", err
	}
	msg := fmt.Sprintf("测试推送成功（HTTP %d）", code)
	if respText != "" {
		msg += "：" + respText
	}
	a.addLog("success", msg)
	return msg, nil
}

// SetTailscale saves and persists the Tailscale OAuth configuration from unified Settings.
func (a *ColabApp) SetTailscale(cfg tailscale.Config) (AppState, error) {
	cfg.ClientID = strings.TrimSpace(cfg.ClientID)
	cfg.ClientSecret = strings.TrimSpace(cfg.ClientSecret)
	cfg.Tags = strings.TrimSpace(cfg.Tags)
	cfg.HostnamePrefix = strings.TrimSpace(cfg.HostnamePrefix)
	if cfg.HostnamePrefix == "" {
		cfg.HostnamePrefix = "colab"
	}
	if cfg.Tags == "" {
		cfg.Tags = "tag:colab"
	}
	if cfg.Enabled && !cfg.IsConfigured() {
		return a.GetState(), errors.New("开启自动接入 Tailscale 需填写 OAuth Client ID、Client Secret 和 ACL 标签（如 tag:colab）")
	}
	a.mu.Lock()
	a.settings.Tailscale = cfg
	a.mu.Unlock()
	a.saveSettings()

	if cfg.Enabled {
		a.addLog("success", fmt.Sprintf("已启用 Tailscale OAuth 配置（tags=%s，ssh=%v，ephemeral=%v）", strings.Join(tailscale.ParseTags(cfg.Tags), ","), cfg.EnableSSH, cfg.Ephemeral))
	} else {
		a.addLog("info", "已保存 Tailscale 配置（自动接入未开启，可对单台机器手动点击接入）")
	}
	a.broadcastState()
	return a.GetState(), nil
}

// TestTailscaleOAuth validates Tailscale OAuth Client ID & Secret against Tailscale API.
func (a *ColabApp) TestTailscaleOAuth(ctx context.Context, cfg tailscale.Config) (string, error) {
	if _, err := a.tsCli.FetchOAuthToken(ctx, cfg.ClientID, cfg.ClientSecret); err != nil {
		a.addLog("error", "Tailscale OAuth 测试失败: "+err.Error())
		return "", err
	}
	tags := tailscale.ParseTags(cfg.Tags)
	msg := fmt.Sprintf("Tailscale OAuth 凭据验证通过（标签：%s）", strings.Join(tags, ", "))
	a.addLog("success", msg)
	return msg, nil
}

// SetRuntimeAlias saves a friendly local nickname for a Colab endpoint.
func (a *ColabApp) SetRuntimeAlias(endpoint, alias string) AppState {
	a.mu.Lock()
	if strings.TrimSpace(alias) == "" {
		delete(a.settings.Aliases, endpoint)
	} else {
		a.settings.Aliases[endpoint] = strings.TrimSpace(alias)
	}
	a.mu.Unlock()
	a.saveSettings()
	a.broadcastState()
	return a.GetState()
}

// Refresh syncs active runtimes, fresh proxy tokens, user profile, and CCU balance from Colab.
func (a *ColabApp) Refresh(ctx context.Context) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}

	if a.authMgr.User() == nil {
		_, _ = a.authMgr.FetchUserInfo(ctx)
	}

	list, err := a.colabCli.ListAssignments(ctx)
	if err != nil {
		a.addLog("error", "刷新机器列表失败: "+err.Error())
		return a.GetState(), err
	}

	activeMap := make(map[string]bool, len(list))
	newMap := make(map[string]colab.Assignment, len(list))
	for _, as := range list {
		activeMap[as.Endpoint] = true
		newMap[as.Endpoint] = as
	}

	ccu, ccuErr := a.colabCli.GetCCUInfo(ctx)

	a.mu.Lock()
	a.assignments = newMap
	if ccuErr == nil && ccu != nil {
		a.ccu = ccu
	}
	a.lastSyncAt = time.Now()
	a.mu.Unlock()

	a.keepMgr.PruneInactive(activeMap)
	a.addLog("info", fmt.Sprintf("同步完成：当前在线机器 %d 台", len(list)))
	a.broadcastState()
	return a.GetState(), nil
}

// AssignRuntime launches an asynchronous Colab runtime allocation tracked in PendingAssigns
// so the user immediately sees live provisioning progress on the homepage.
func (a *ColabApp) AssignRuntime(req AssignRequest) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}

	variant := colab.Variant(strings.ToUpper(strings.TrimSpace(req.Variant)))
	acc := colab.Accelerator(strings.ToUpper(strings.TrimSpace(req.Accelerator)))
	if acc == "" {
		acc = colab.AccNONE
	}
	hardware := string(acc)
	if hardware == string(colab.AccNONE) {
		hardware = "CPU"
	}
	useHighRAM := req.HighRAM && colab.SupportsHighRAM(acc)
	persistent := req.Persistent
	retrySec := req.RetryIntervalSec
	if retrySec <= 0 {
		retrySec = 30
	}
	if retrySec < 30 {
		retrySec = 30
	}
	if retrySec > 300 {
		retrySec = 300
	}

	id := fmt.Sprintf("assign-%d-%d", time.Now().Unix(), a.assignSeq.Add(1))
	assignCtx, cancel := context.WithCancel(context.Background())
	startedAt := time.Now()

	initialStage := "正在提交安全单次申请（0 重试）..."
	if persistent {
		initialStage = "正在提交持续抢卡任务（已启用风控熔断）..."
	}

	entry := &pendingAssignEntry{
		info: PendingAssign{
			ID:               id,
			Alias:            strings.TrimSpace(req.Alias),
			Variant:          string(variant),
			Accelerator:      string(acc),
			Hardware:         hardware,
			HighRAM:          useHighRAM,
			Persistent:       persistent,
			RetryIntervalSec: retrySec,
			Attempt:          1,
			Stage:            initialStage,
			StartedAt:        startedAt,
		},
		cancel: cancel,
	}

	a.mu.Lock()
	a.lastAssignError = ""
	a.pendingAssigns[id] = entry
	a.mu.Unlock()

	if persistent {
		a.addLog("info", fmt.Sprintf("开始持续抢卡 [%s]：规格=%s，高内存=%v，重试间隔=%ds（已开启 outcome=5 / 秒回503 熔断）", id, hardware, useHighRAM, retrySec))
	} else {
		a.addLog("info", fmt.Sprintf("开始安全单次申请 [%s]：规格=%s，高内存=%v（0 自动重试）", id, hardware, useHighRAM))
	}
	a.broadcastState()

	go func() {
		defer cancel()

		var finalAttempt atomic.Int64
		finalAttempt.Store(1)

		opts := colab.AssignOptions{
			Variant:          variant,
			Accelerator:      acc,
			HighRAM:          useHighRAM,
			Persistent:       persistent,
			RetryIntervalSec: retrySec,
			OnProgress: func(attempt int, stage string, lastErr string) {
				finalAttempt.Store(int64(attempt))
				a.mu.Lock()
				if cur, ok := a.pendingAssigns[id]; ok {
					cur.info.Attempt = attempt
					cur.info.Stage = stage
					cur.info.LastError = lastErr
				}
				a.mu.Unlock()
				a.broadcastState()
			},
		}

		assigned, err := a.colabCli.Assign(assignCtx, opts)

		a.mu.Lock()
		delete(a.pendingAssigns, id)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				a.mu.Unlock()
				a.addLog("warn", fmt.Sprintf("已取消申请机器 [%s] (%s)", id, hardware))
				a.emitNotice("info", fmt.Sprintf("已取消申请 %s 机器", hardware))
				a.broadcastState()
				return
			}
			a.lastAssignError = fmt.Sprintf("申请 %s 失败：%s", hardware, err.Error())
			whCfg := a.settings.Webhook
			a.mu.Unlock()
			a.addLog("error", fmt.Sprintf("申请机器失败 (%s): %s", hardware, err.Error()))
			a.emitNotice("error", fmt.Sprintf("申请 %s 失败：%s", hardware, err.Error()))
			a.broadcastState()
			if colab.IsAccountRestricted(err) && whCfg.Enabled && strings.TrimSpace(whCfg.URL) != "" {
				go a.sendRiskWebhook(whCfg, hardware, err.Error())
			}
			return
		}

		a.lastAssignError = ""
		a.assignments[assigned.Endpoint] = *assigned
		alias := strings.TrimSpace(req.Alias)
		if alias != "" {
			a.settings.Aliases[assigned.Endpoint] = alias
		}
		webhookCfg := a.settings.Webhook
		ccuCopy := a.ccu
		a.mu.Unlock()
		a.saveSettings()

		attempts := int(finalAttempt.Load())
		elapsedSec := max(int64(time.Since(startedAt).Seconds()), 1)
		a.addLog("success", fmt.Sprintf("申请成功！机器 %s (%s · %s) 已就绪（共尝试 %d 次，耗时 %ds）", assigned.Endpoint, assigned.HardwareLabel(), assigned.ShapeLabel(), attempts, elapsedSec))
		a.emitNotice("success", fmt.Sprintf("机器 %s (%s) 申请成功！", assigned.Endpoint, assigned.HardwareLabel()))

		if req.AutoKeep {
			sec := req.KeepSec
			if sec <= 0 {
				sec = keepalive.DefaultIntervalSec
			}
			a.keepMgr.Start(assigned.Endpoint, sec)
		}

		if req.AutoTailscale {
			go func(ep string) {
				if _, tsErr := a.SetupTailscale(ep); tsErr != nil {
					a.addLog("error", fmt.Sprintf("自动配置 Tailscale 失败 [%s]: %v", ep, tsErr))
				}
			}(assigned.Endpoint)
		}

		if nbPath := strings.TrimSpace(req.AutoNotebookPath); nbPath != "" {
			a.mu.RLock()
			savedEnv := a.settings.NotebookEnv
			a.mu.RUnlock()
			go func(ep, p, envStr string) {
				if _, nbErr := a.RunNotebook(ep, p, envStr); nbErr != nil {
					a.addLog("error", fmt.Sprintf("自动运行 Notebook 失败 [%s]: %v", ep, nbErr))
				}
			}(assigned.Endpoint, nbPath, savedEnv)
		}

		if webhookCfg.Enabled && strings.TrimSpace(webhookCfg.URL) != "" {
			go a.sendAssignWebhook(webhookCfg, *assigned, alias, attempts, elapsedSec, ccuCopy)
		}

		a.broadcastState()
		go func() {
			_, _ = a.Refresh(context.Background())
		}()
	}()

	return a.GetState(), nil
}

func (a *ColabApp) sendAssignWebhook(
	cfg notify.WebhookConfig,
	assigned colab.Assignment,
	alias string,
	attempts int,
	elapsedSec int64,
	ccu *colab.CCUInfo,
) {
	lines := []string{
		fmt.Sprintf("规格：%s（%s）", assigned.HardwareLabel(), assigned.ShapeLabel()),
		fmt.Sprintf("实例：%s", assigned.Endpoint),
	}
	if alias != "" {
		lines = append(lines, fmt.Sprintf("别名：%s", alias))
	}
	lines = append(lines, fmt.Sprintf("耗时：%d 秒（共尝试 %d 次）", elapsedSec, attempts))
	if ccu != nil {
		lines = append(lines, fmt.Sprintf("当前 CCU 余额：%.2f", ccu.CurrentBalance))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	code, _, err := notify.Send(ctx, cfg, notify.Payload{
		Event:      "runtime.assigned",
		Title:      fmt.Sprintf("✅ Colab %s 机器申请成功", assigned.HardwareLabel()),
		Message:    strings.Join(lines, "\n"),
		Endpoint:   assigned.Endpoint,
		Alias:      alias,
		Hardware:   assigned.HardwareLabel(),
		Shape:      assigned.ShapeLabel(),
		Attempts:   attempts,
		ElapsedSec: elapsedSec,
	})
	if err != nil {
		a.addLog("error", "申请成功通知 Webhook 发送失败: "+err.Error())
		a.emitNotice("warn", "机器已申请成功，但 Webhook 发送失败："+err.Error())
		return
	}
	a.addLog("success", fmt.Sprintf("已发送 Webhook 通知（HTTP %d）", code))
}

func (a *ColabApp) sendRiskWebhook(cfg notify.WebhookConfig, hardware, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, _, err := notify.Send(ctx, cfg, notify.Payload{
		Event:    "account.restricted",
		Title:    "🚨 Colab 账号限制告警（outcome=5）",
		Message:  fmt.Sprintf("申请规格：%s\n详情：%s\n请立即打开 https://colab.research.google.com/ 检查账号状态，切勿继续重试。", hardware, reason),
		Hardware: hardware,
	}); err != nil {
		a.addLog("warn", "风控告警 Webhook 发送失败: "+err.Error())
	}
}

// CancelAssign cancels an in-flight runtime allocation by ID.
func (a *ColabApp) CancelAssign(id string) AppState {
	a.mu.Lock()
	if p, ok := a.pendingAssigns[id]; ok {
		p.cancel()
		delete(a.pendingAssigns, id)
	}
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// DismissAssignError clears the homepage last-assign error banner.
func (a *ColabApp) DismissAssignError() AppState {
	a.mu.Lock()
	a.lastAssignError = ""
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// UnassignRuntime releases a Colab VM and cleans up local keep-alive & tunnels for it.
func (a *ColabApp) UnassignRuntime(ctx context.Context, endpoint string) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}
	a.addLog("info", "正在释放机器 ["+endpoint+"]...")
	if err := a.colabCli.Unassign(ctx, endpoint); err != nil {
		a.addLog("error", "释放机器失败 ["+endpoint+"]: "+err.Error())
		return a.GetState(), err
	}

	a.keepMgr.Stop(endpoint)
	a.tunnelMgr.CleanupEndpoint(endpoint)
	a.mu.Lock()
	delete(a.assignments, endpoint)
	delete(a.settings.Aliases, endpoint)
	if d, ok := a.driveMounts[endpoint]; ok {
		if d.cancel != nil {
			d.cancel()
		}
		delete(a.driveMounts, endpoint)
	}
	if ts, ok := a.tailscaleNodes[endpoint]; ok {
		if ts.cancel != nil {
			ts.cancel()
		}
		delete(a.tailscaleNodes, endpoint)
	}
	if nb, ok := a.notebookRuns[endpoint]; ok {
		if nb.cancel != nil {
			nb.cancel()
		}
		delete(a.notebookRuns, endpoint)
	}
	a.mu.Unlock()
	a.saveSettings()

	a.addLog("success", "已释放机器 ["+endpoint+"] 并清理关联转发")
	a.broadcastState()
	return a.GetState(), nil
}

// MountDrive mounts Google Drive on the target Colab runtime asynchronously.
// If Google requires interactive Drive consent, it opens the browser and waits for ConfirmDriveAuth.
func (a *ColabApp) MountDrive(endpoint, mountPath string, forceRemount bool) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}
	target, ok := a.resolveRuntimeTarget(endpoint)
	if !ok {
		return a.GetState(), fmt.Errorf("未找到机器 %s，请先刷新机器列表", endpoint)
	}
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" {
		mountPath = "/content/drive"
	}

	mountCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	confirmCh := make(chan struct{}, 1)

	entry := &driveMountEntry{
		state: DriveMountState{
			Endpoint:  endpoint,
			Status:    "mounting",
			MountPath: mountPath,
			Stage:     "正在初始化 Google Drive 挂载...",
		},
		cancel:    cancel,
		confirmCh: confirmCh,
	}

	a.mu.Lock()
	if prev, exists := a.driveMounts[endpoint]; exists && prev.cancel != nil {
		prev.cancel()
	}
	a.driveMounts[endpoint] = entry
	a.mu.Unlock()

	a.addLog("info", fmt.Sprintf("开始挂载 Google Drive [%s] -> %s (force=%v)", endpoint, mountPath, forceRemount))
	a.broadcastState()

	go func() {
		defer cancel()

		res, err := a.colabCli.MountDrive(mountCtx, colab.DriveMountOptions{
			Endpoint:     target.Endpoint,
			RuntimeURL:   target.RuntimeURL,
			ProxyToken:   target.ProxyToken,
			MountPath:    mountPath,
			ForceRemount: forceRemount,
			OnStage: func(stage string) {
				a.mu.Lock()
				if cur, ok := a.driveMounts[endpoint]; ok && cur == entry {
					cur.state.Stage = stage
				}
				a.mu.Unlock()
				a.broadcastState()
			},
			OnAuthRequired: func(ctx context.Context, authURL string) error {
				a.mu.Lock()
				if cur, ok := a.driveMounts[endpoint]; ok && cur == entry {
					cur.state.Status = "awaiting_auth"
					cur.state.AuthURL = authURL
					cur.state.Stage = "请在浏览器中批准 Google Drive 访问权限，完成后点击「我已完成授权」"
				}
				a.mu.Unlock()
				a.addLog("info", "已打开浏览器进行 Google Drive 授权，等待用户确认...")
				a.emitNotice("info", "请在浏览器批准 Google Drive 权限，完成后回到软件点击确认")
				a.broadcastState()

				_ = auth.OpenExternalURL(authURL)

				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-confirmCh:
					a.mu.Lock()
					if cur, ok := a.driveMounts[endpoint]; ok && cur == entry {
						cur.state.Status = "mounting"
						cur.state.AuthURL = ""
						cur.state.Stage = "正在向 Colab 下发 Drive 凭据..."
					}
					a.mu.Unlock()
					a.broadcastState()
					return nil
				}
			},
		})

		a.mu.Lock()
		cur, stillCurrent := a.driveMounts[endpoint]
		if !stillCurrent || cur != entry {
			a.mu.Unlock()
			return
		}
		cur.cancel = nil
		if err != nil {
			if errors.Is(err, context.Canceled) {
				delete(a.driveMounts, endpoint)
				a.mu.Unlock()
				a.addLog("warn", "已取消挂载 Google Drive ["+endpoint+"]")
				a.emitNotice("info", "已取消 Google Drive 挂载")
				a.broadcastState()
				return
			}
			cur.state.Status = "error"
			cur.state.AuthURL = ""
			cur.state.Stage = ""
			cur.state.Error = err.Error()
			a.mu.Unlock()
			a.addLog("error", fmt.Sprintf("挂载 Google Drive 失败 [%s]: %v", endpoint, err))
			a.emitNotice("error", "挂载 Google Drive 失败："+err.Error())
			a.broadcastState()
			return
		}

		cur.state.Status = "mounted"
		cur.state.AuthURL = ""
		cur.state.Stage = ""
		cur.state.Error = ""
		cur.state.MountPath = res.MountPath
		cur.state.Output = res.Output
		a.mu.Unlock()

		a.addLog("success", fmt.Sprintf("Google Drive 已成功挂载到 [%s] 的 %s", endpoint, res.MountPath))
		a.emitNotice("success", fmt.Sprintf("Google Drive 已挂载至 %s！", res.MountPath))
		a.broadcastState()
	}()

	return a.GetState(), nil
}

// ConfirmDriveAuth signals that the user finished browser Drive consent so mounting continues.
func (a *ColabApp) ConfirmDriveAuth(endpoint string) AppState {
	a.mu.RLock()
	entry, ok := a.driveMounts[endpoint]
	a.mu.RUnlock()
	if ok && entry.confirmCh != nil {
		select {
		case entry.confirmCh <- struct{}{}:
		default:
		}
	}
	return a.GetState()
}

// CancelDriveMount cancels an in-flight Google Drive mount/authorization.
func (a *ColabApp) CancelDriveMount(endpoint string) AppState {
	a.mu.Lock()
	if entry, ok := a.driveMounts[endpoint]; ok {
		if entry.cancel != nil {
			entry.cancel()
		}
		delete(a.driveMounts, endpoint)
	}
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// UnmountDrive flushes and unmounts Google Drive on the given runtime.
func (a *ColabApp) UnmountDrive(ctx context.Context, endpoint string) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}
	target, ok := a.resolveRuntimeTarget(endpoint)
	if !ok {
		return a.GetState(), fmt.Errorf("未找到机器 %s", endpoint)
	}

	a.mu.Lock()
	if entry, exists := a.driveMounts[endpoint]; exists {
		entry.state.Status = "unmounting"
		entry.state.Stage = "正在同步并卸载 Google Drive..."
	}
	a.mu.Unlock()
	a.broadcastState()

	a.addLog("info", "正在卸载 Google Drive ["+endpoint+"]...")
	_, err := a.colabCli.UnmountDrive(ctx, colab.DriveMountOptions{
		Endpoint:   target.Endpoint,
		RuntimeURL: target.RuntimeURL,
		ProxyToken: target.ProxyToken,
	})
	if err != nil {
		a.addLog("error", fmt.Sprintf("卸载 Google Drive 失败 [%s]: %v", endpoint, err))
		a.mu.Lock()
		if entry, exists := a.driveMounts[endpoint]; exists {
			entry.state.Status = "error"
			entry.state.Error = err.Error()
		}
		a.mu.Unlock()
		a.broadcastState()
		return a.GetState(), err
	}

	a.mu.Lock()
	delete(a.driveMounts, endpoint)
	a.mu.Unlock()
	a.addLog("success", "已卸载 Google Drive ["+endpoint+"]")
	a.broadcastState()
	return a.GetState(), nil
}

// SetupTailscale mints an ephemeral auth key via Tailscale OAuth and installs/starts
// Tailscale in userspace-networking mode on the Colab runtime over the shared SSH tunnel.
func (a *ColabApp) SetupTailscale(endpoint string) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}
	a.mu.RLock()
	as, hasRuntime := a.assignments[endpoint]
	alias := a.settings.Aliases[endpoint]
	tsCfg := a.settings.Tailscale
	webhookCfg := a.settings.Webhook
	a.mu.RUnlock()

	if !hasRuntime {
		return a.GetState(), fmt.Errorf("未找到机器 %s，请先刷新机器列表", endpoint)
	}
	if !tsCfg.IsConfigured() {
		return a.GetState(), errors.New("请先在顶部「⚙ 设置」中配置 Tailscale OAuth Client ID、Client Secret 和 ACL 标签")
	}

	label := alias
	if label == "" {
		suffix := endpoint
		if len(suffix) > 12 {
			suffix = suffix[len(suffix)-12:]
		}
		label = strings.ToLower(as.HardwareLabel()) + "-" + suffix
	}
	hostname := tailscale.SanitizeHostname(tsCfg.HostnamePrefix, label)

	tsCtx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	entry := &tailscaleEntry{
		state: TailscaleState{
			Endpoint: endpoint,
			Status:   "connecting",
			Hostname: hostname,
			Stage:    "正在通过 Tailscale OAuth 签发一次性 Auth Key...",
		},
		cancel: cancel,
	}

	a.mu.Lock()
	if prev, exists := a.tailscaleNodes[endpoint]; exists && prev.cancel != nil {
		prev.cancel()
	}
	a.tailscaleNodes[endpoint] = entry
	a.mu.Unlock()

	a.addLog("info", fmt.Sprintf("开始为 [%s] 配置 Tailscale（节点名=%s，tags=%s）...", endpoint, hostname, strings.Join(tailscale.ParseTags(tsCfg.Tags), ",")))
	a.broadcastState()

	go func() {
		defer cancel()

		setStage := func(stage string) {
			a.mu.Lock()
			if cur, ok := a.tailscaleNodes[endpoint]; ok && cur == entry {
				cur.state.Stage = stage
			}
			a.mu.Unlock()
			a.broadcastState()
		}

		fail := func(err error) {
			a.mu.Lock()
			cur, ok := a.tailscaleNodes[endpoint]
			if !ok || cur != entry {
				a.mu.Unlock()
				return
			}
			cur.cancel = nil
			if errors.Is(err, context.Canceled) {
				delete(a.tailscaleNodes, endpoint)
				a.mu.Unlock()
				a.addLog("warn", "已取消配置 Tailscale ["+endpoint+"]")
				a.broadcastState()
				return
			}
			cur.state.Status = "error"
			cur.state.Stage = ""
			cur.state.Error = err.Error()
			a.mu.Unlock()
			a.addLog("error", fmt.Sprintf("配置 Tailscale 失败 [%s]: %v", endpoint, err))
			a.emitNotice("error", "配置 Tailscale 失败："+err.Error())
			a.broadcastState()
		}

		authKey, err := a.tsCli.CreateAuthKey(tsCtx, tsCfg, "Colab Studio "+hostname)
		if err != nil {
			fail(err)
			return
		}

		setStage("正在通过 SSH 安装并启动 Tailscale（userspace 模式）...")
		cmd := tailscale.BuildSetupCommand(hostname, tsCfg.EnableSSH)

		var out string
		for attempt := 1; attempt <= 2; attempt++ {
			out, err = a.tunnelMgr.RunCommand(tsCtx, endpoint, authKey+"\n", cmd)
			if err == nil {
				break
			}
			if errors.Is(err, context.Canceled) || attempt == 2 {
				break
			}
			// Newly provisioned runtimes may need a couple seconds before sshd accepts connections.
			setStage("SSH 尚未就绪，3 秒后重试连接并启动 Tailscale...")
			select {
			case <-tsCtx.Done():
				err = tsCtx.Err()
				break
			case <-time.After(3 * time.Second):
			}
		}
		if err != nil {
			detail := strings.TrimSpace(out)
			if len(detail) > 260 {
				detail = detail[len(detail)-260:]
			}
			if detail != "" {
				fail(fmt.Errorf("%v (%s)", err, detail))
			} else {
				fail(err)
			}
			return
		}

		node, err := tailscale.ParseSetupOutput(out)
		if err != nil {
			fail(err)
			return
		}

		a.mu.Lock()
		cur, ok := a.tailscaleNodes[endpoint]
		if !ok || cur != entry {
			a.mu.Unlock()
			return
		}
		cur.cancel = nil
		cur.state.Status = "connected"
		cur.state.Stage = ""
		cur.state.Error = ""
		cur.state.IP = node.IP
		if node.Hostname != "" {
			cur.state.Hostname = node.Hostname
		}
		cur.state.DNSName = node.DNSName
		a.mu.Unlock()

		a.addLog("success", fmt.Sprintf("Tailscale 已上线 [%s] -> IP: %s (Host: %s)", endpoint, node.IP, node.DNSName))
		a.emitNotice("success", fmt.Sprintf("Tailscale 已上线：%s（%s）", node.IP, node.Hostname))
		a.broadcastState()

		if webhookCfg.Enabled && strings.TrimSpace(webhookCfg.URL) != "" {
			go func() {
				ctx, cxl := context.WithTimeout(context.Background(), 20*time.Second)
				defer cxl()
				msg := fmt.Sprintf("机器：%s (%s)\nTailscale IP：%s\nMagicDNS：%s", endpoint, as.HardwareLabel(), node.IP, node.DNSName)
				if _, _, wErr := notify.Send(ctx, webhookCfg, notify.Payload{
					Event:    "tailscale.connected",
					Title:    fmt.Sprintf("🌐 Colab %s 已接入 Tailscale", as.HardwareLabel()),
					Message:  msg,
					Endpoint: endpoint,
					Alias:    alias,
					Hardware: as.HardwareLabel(),
				}); wErr != nil {
					a.addLog("warn", "Tailscale 上线 Webhook 通知发送失败: "+wErr.Error())
				}
			}()
		}
	}()

	return a.GetState(), nil
}

// CancelTailscale cancels an in-flight Tailscale setup task.
func (a *ColabApp) CancelTailscale(endpoint string) AppState {
	a.mu.Lock()
	if ts, ok := a.tailscaleNodes[endpoint]; ok {
		if ts.cancel != nil {
			ts.cancel()
		}
		delete(a.tailscaleNodes, endpoint)
	}
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// PickNotebookFile opens the native OS file picker for .ipynb files and saves the selection.
func (a *ColabApp) PickNotebookFile(ctx context.Context) (AppState, error) {
	if a.sink == nil {
		return a.GetState(), errors.New("文件选择器不可用")
	}
	path, err := a.sink.PickNotebookFile(ctx)
	if err != nil {
		return a.GetState(), err
	}
	if strings.TrimSpace(path) == "" {
		return a.GetState(), nil
	}
	return a.AddNotebookPath(path)
}

// AddNotebookPath validates a local .ipynb file and adds/updates it in saved favorites.
func (a *ColabApp) AddNotebookPath(path string) (AppState, error) {
	nb, err := colab.ParseNotebookFile(path)
	if err != nil {
		return a.GetState(), err
	}
	a.upsertSavedNotebook(nb.Path, nb.Name, len(nb.Cells))
	a.addLog("info", fmt.Sprintf("已添加 Notebook：%s（%d 个代码单元）", nb.Name, len(nb.Cells)))
	a.broadcastState()
	return a.GetState(), nil
}

// RemoveNotebook removes a saved .ipynb entry from favorites.
func (a *ColabApp) RemoveNotebook(id string) AppState {
	a.mu.Lock()
	filtered := make([]SavedNotebook, 0, len(a.settings.Notebooks))
	for _, item := range a.settings.Notebooks {
		if item.ID != id {
			filtered = append(filtered, item)
		}
	}
	a.settings.Notebooks = filtered
	a.mu.Unlock()
	a.saveSettings()
	a.broadcastState()
	return a.GetState()
}

// SetNotebookEnv persists optional KEY=VALUE environment variables injected before Notebook runs.
func (a *ColabApp) SetNotebookEnv(envText string) AppState {
	a.mu.Lock()
	a.settings.NotebookEnv = envText
	a.mu.Unlock()
	a.saveSettings()
	a.broadcastState()
	return a.GetState()
}

func (a *ColabApp) upsertSavedNotebook(path, name string, cellCount int) {
	cleanPath := filepath.Clean(path)
	a.mu.Lock()
	updated := false
	for i := range a.settings.Notebooks {
		if strings.EqualFold(filepath.Clean(a.settings.Notebooks[i].Path), cleanPath) {
			a.settings.Notebooks[i].Name = name
			a.settings.Notebooks[i].Path = cleanPath
			a.settings.Notebooks[i].CellCount = cellCount
			updated = true
			break
		}
	}
	if !updated {
		a.settings.Notebooks = append(a.settings.Notebooks, SavedNotebook{
			ID:        fmt.Sprintf("nb-%d", time.Now().UnixNano()),
			Name:      name,
			Path:      cleanPath,
			CellCount: cellCount,
		})
	}
	a.mu.Unlock()
	a.saveSettings()
}

// RunNotebook parses a local .ipynb and executes all code cells sequentially on the target Colab runtime.
func (a *ColabApp) RunNotebook(endpoint, notebookPath, envText string) (AppState, error) {
	if !a.authMgr.IsAuthenticated() {
		return a.GetState(), errors.New("请先登录 Google 账号")
	}
	target, ok := a.resolveRuntimeTarget(endpoint)
	if !ok {
		return a.GetState(), fmt.Errorf("未找到机器 %s，请先刷新机器列表", endpoint)
	}
	parsed, err := colab.ParseNotebookFile(notebookPath)
	if err != nil {
		return a.GetState(), err
	}
	a.upsertSavedNotebook(parsed.Path, parsed.Name, len(parsed.Cells))

	a.mu.Lock()
	a.settings.NotebookEnv = envText
	as := a.assignments[endpoint]
	alias := a.settings.Aliases[endpoint]
	webhookCfg := a.settings.Webhook
	a.mu.Unlock()
	a.saveSettings()

	envVars := colab.ParseEnvLines(envText)
	runCtx, cancel := context.WithCancel(context.Background())
	startedAt := time.Now()

	entry := &notebookRunEntry{
		state: NotebookRunState{
			Endpoint:     endpoint,
			NotebookPath: parsed.Path,
			NotebookName: parsed.Name,
			Status:       "running",
			CurrentCell:  0,
			TotalCells:   len(parsed.Cells),
			Stage:        "正在连接 Colab Kernel...",
			StartedAt:    startedAt,
		},
		cancel: cancel,
	}

	a.mu.Lock()
	if prev, exists := a.notebookRuns[endpoint]; exists && prev.cancel != nil {
		prev.cancel()
	}
	a.notebookRuns[endpoint] = entry
	a.mu.Unlock()

	a.addLog("info", fmt.Sprintf("开始在 [%s] 运行 Notebook：%s（共 %d 个代码单元）", endpoint, parsed.Name, len(parsed.Cells)))
	a.broadcastState()

	go func() {
		defer cancel()

		const maxOutputBytes = 48 * 1024
		var lastEmit time.Time

		appendOutput := func(text string) {
			a.mu.Lock()
			cur, stillCurrent := a.notebookRuns[endpoint]
			if !stillCurrent || cur != entry {
				a.mu.Unlock()
				return
			}
			cur.state.Output += text
			if len(cur.state.Output) > maxOutputBytes {
				cur.state.Output = "...(早期输出已截断)...\n" + cur.state.Output[len(cur.state.Output)-maxOutputBytes:]
			}
			shouldEmit := time.Since(lastEmit) >= 180*time.Millisecond
			if shouldEmit {
				lastEmit = time.Now()
			}
			a.mu.Unlock()
			if shouldEmit {
				a.broadcastState()
			}
		}

		err := a.colabCli.RunNotebook(runCtx, colab.NotebookRunOptions{
			Endpoint:   target.Endpoint,
			RuntimeURL: target.RuntimeURL,
			ProxyToken: target.ProxyToken,
			Cells:      parsed.Cells,
			EnvVars:    envVars,
			OnKernelReady: func(kernelID string) {
				a.mu.Lock()
				if cur, ok := a.notebookRuns[endpoint]; ok && cur == entry {
					cur.kernelID = kernelID
				}
				a.mu.Unlock()
			},
			OnStage: func(stage string) {
				a.mu.Lock()
				if cur, ok := a.notebookRuns[endpoint]; ok && cur == entry {
					cur.state.Stage = stage
				}
				a.mu.Unlock()
				a.broadcastState()
			},
			OnCellStart: func(cellIndex, totalCells int, title string) {
				a.mu.Lock()
				if cur, ok := a.notebookRuns[endpoint]; ok && cur == entry {
					cur.state.CurrentCell = cellIndex
					cur.state.TotalCells = totalCells
					cur.state.CellTitle = title
				}
				a.mu.Unlock()
				a.addLog("info", fmt.Sprintf("[%s] 执行 %s Cell %d/%d：%s", endpoint, parsed.Name, cellIndex, totalCells, title))
				a.broadcastState()
			},
			OnOutput: func(_ string, text string) {
				appendOutput(text)
			},
			OnAuthRequired: func(ctx context.Context, authURL string) error {
				confirmCh := make(chan struct{}, 1)
				driveEntry := &driveMountEntry{
					state: DriveMountState{
						Endpoint:  endpoint,
						Status:    "awaiting_auth",
						MountPath: "/content/drive",
						AuthURL:   authURL,
						Stage:     "Notebook 触发了 Google Drive 挂载，请在浏览器批准权限后点击确认",
					},
					cancel:    cancel,
					confirmCh: confirmCh,
				}
				a.mu.Lock()
				a.driveMounts[endpoint] = driveEntry
				a.mu.Unlock()
				a.addLog("info", "Notebook 触发 Google Drive 授权，已打开浏览器等待用户确认...")
				a.emitNotice("info", "Notebook 请求挂载 Google Drive，请在浏览器批准权限后回到软件点击确认")
				a.broadcastState()

				_ = auth.OpenExternalURL(authURL)

				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-confirmCh:
					a.mu.Lock()
					if cur, ok := a.driveMounts[endpoint]; ok && cur == driveEntry {
						cur.state.Status = "mounted"
						cur.state.AuthURL = ""
						cur.state.Stage = ""
					}
					a.mu.Unlock()
					a.broadcastState()
					return nil
				}
			},
		})

		elapsedSec := max(int64(time.Since(startedAt).Seconds()), 1)

		a.mu.Lock()
		cur, stillCurrent := a.notebookRuns[endpoint]
		if !stillCurrent || cur != entry {
			a.mu.Unlock()
			return
		}
		cur.cancel = nil
		cur.state.FinishedAt = time.Now()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				cur.state.Status = "canceled"
				cur.state.Stage = "已手动停止"
				a.mu.Unlock()
				a.addLog("warn", fmt.Sprintf("已停止运行 Notebook [%s] %s", endpoint, parsed.Name))
				a.emitNotice("info", "已停止运行 "+parsed.Name)
				a.broadcastState()
				return
			}
			cur.state.Status = "error"
			cur.state.Stage = ""
			cur.state.Error = err.Error()
			a.mu.Unlock()
			a.addLog("error", fmt.Sprintf("运行 Notebook 失败 [%s] %s: %v", endpoint, parsed.Name, err))
			a.emitNotice("error", fmt.Sprintf("%s 运行失败：%v", parsed.Name, err))
			a.broadcastState()
			if webhookCfg.Enabled && strings.TrimSpace(webhookCfg.URL) != "" {
				go a.sendNotebookWebhook(webhookCfg, endpoint, alias, as.HardwareLabel(), parsed.Name, false, elapsedSec, err.Error())
			}
			return
		}

		cur.state.Status = "completed"
		cur.state.Stage = fmt.Sprintf("全部 %d 个单元执行完成（耗时 %ds）", len(parsed.Cells), elapsedSec)
		cur.state.Error = ""
		a.mu.Unlock()

		a.addLog("success", fmt.Sprintf("Notebook 执行完成 [%s] %s（共 %d 个单元，耗时 %ds）", endpoint, parsed.Name, len(parsed.Cells), elapsedSec))
		a.emitNotice("success", fmt.Sprintf("Notebook %s 执行完成！", parsed.Name))
		a.broadcastState()

		if webhookCfg.Enabled && strings.TrimSpace(webhookCfg.URL) != "" {
			go a.sendNotebookWebhook(webhookCfg, endpoint, alias, as.HardwareLabel(), parsed.Name, true, elapsedSec, "")
		}
	}()

	return a.GetState(), nil
}

func (a *ColabApp) sendNotebookWebhook(
	cfg notify.WebhookConfig,
	endpoint, alias, hardware, notebookName string,
	ok bool,
	elapsedSec int64,
	errText string,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	title := fmt.Sprintf("✅ Notebook 执行完成：%s", notebookName)
	eventName := "notebook.completed"
	lines := []string{
		fmt.Sprintf("机器：%s (%s)", endpoint, hardware),
		fmt.Sprintf("Notebook：%s", notebookName),
		fmt.Sprintf("耗时：%d 秒", elapsedSec),
	}
	if alias != "" {
		lines = append(lines, fmt.Sprintf("别名：%s", alias))
	}
	if !ok {
		title = fmt.Sprintf("❌ Notebook 执行失败：%s", notebookName)
		eventName = "notebook.failed"
		lines = append(lines, fmt.Sprintf("错误：%s", errText))
	}
	if _, _, err := notify.Send(ctx, cfg, notify.Payload{
		Event:      eventName,
		Title:      title,
		Message:    strings.Join(lines, "\n"),
		Endpoint:   endpoint,
		Alias:      alias,
		Hardware:   hardware,
		ElapsedSec: elapsedSec,
	}); err != nil {
		a.addLog("warn", "Notebook Webhook 通知发送失败: "+err.Error())
	}
}

// StopNotebook interrupts the remote Jupyter kernel and cancels the running notebook.
func (a *ColabApp) StopNotebook(endpoint string) AppState {
	a.mu.Lock()
	entry, ok := a.notebookRuns[endpoint]
	var kernelID string
	if ok {
		kernelID = entry.kernelID
		if entry.cancel != nil {
			entry.cancel()
		}
	}
	a.mu.Unlock()

	if target, hasTarget := a.resolveRuntimeTarget(endpoint); hasTarget && kernelID != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = a.colabCli.InterruptKernel(ctx, target.RuntimeURL, target.ProxyToken, kernelID)
		}()
	}
	a.broadcastState()
	return a.GetState()
}

// ClearNotebookRun clears a finished/errored notebook run status bar from a runtime card.
func (a *ColabApp) ClearNotebookRun(endpoint string) AppState {
	a.mu.Lock()
	if entry, ok := a.notebookRuns[endpoint]; ok && entry.state.Status != "running" {
		delete(a.notebookRuns, endpoint)
	}
	a.mu.Unlock()
	a.broadcastState()
	return a.GetState()
}

// StartKeepAlive starts periodic keep-alive pings for a runtime.
func (a *ColabApp) StartKeepAlive(endpoint string, intervalSec int) (AppState, error) {
	if endpoint == "" {
		return a.GetState(), errors.New("未指定机器 endpoint")
	}
	a.keepMgr.Start(endpoint, intervalSec)
	return a.GetState(), nil
}

// StopKeepAlive stops periodic keep-alive for a runtime.
func (a *ColabApp) StopKeepAlive(endpoint string) AppState {
	a.keepMgr.Stop(endpoint)
	return a.GetState()
}

// PingNow sends an immediate keep-alive ping to the runtime.
func (a *ColabApp) PingNow(ctx context.Context, endpoint string) (AppState, error) {
	err := a.keepMgr.PingNow(ctx, endpoint)
	return a.GetState(), err
}

// StartForward starts a multiplexed SSH port forward (-L or -R).
func (a *ColabApp) StartForward(ctx context.Context, req ForwardRequest) (AppState, error) {
	mode := tunnel.ModeLocal
	if strings.EqualFold(req.Mode, string(tunnel.ModeRemote)) {
		mode = tunnel.ModeRemote
	}
	_, err := a.tunnelMgr.StartForward(ctx, tunnel.ForwardRule{
		Endpoint:   req.Endpoint,
		Name:       strings.TrimSpace(req.Name),
		Mode:       mode,
		LocalPort:  req.LocalPort,
		RemoteHost: strings.TrimSpace(req.RemoteHost),
		RemotePort: req.RemotePort,
	})
	if err != nil {
		a.addLog("error", "启动端口转发失败: "+err.Error())
		return a.GetState(), err
	}
	return a.GetState(), nil
}

// StopForward stops a port-forwarding rule by ID.
func (a *ColabApp) StopForward(id string) AppState {
	a.tunnelMgr.StopForward(id)
	return a.GetState()
}

// StartSSHBridge opens a local TCP SSH gateway for an endpoint.
func (a *ColabApp) StartSSHBridge(endpoint string, localPort int) (AppState, error) {
	if _, err := a.tunnelMgr.StartSSHBridge(endpoint, localPort); err != nil {
		a.addLog("error", "开启 SSH 本地入口失败: "+err.Error())
		return a.GetState(), err
	}
	return a.GetState(), nil
}

// StopSSHBridge closes the local TCP SSH gateway for an endpoint.
func (a *ColabApp) StopSSHBridge(endpoint string) AppState {
	a.tunnelMgr.StopSSHBridge(endpoint)
	return a.GetState()
}

// OpenTerminal starts the SSH bridge (if not running) and opens a native terminal connected to Colab.
func (a *ColabApp) OpenTerminal(endpoint string) (AppState, error) {
	if err := a.tunnelMgr.OpenTerminal(endpoint); err != nil {
		a.addLog("error", "打开 SSH 终端失败: "+err.Error())
		return a.GetState(), err
	}
	a.addLog("info", "已在系统终端打开 ["+endpoint+"] 的 SSH 会话")
	return a.GetState(), nil
}

// OpenURL opens a URL (e.g. http://127.0.0.1:8888) in the default system browser.
func (a *ColabApp) OpenURL(rawURL string) error {
	return auth.OpenExternalURL(rawURL)
}

// OpenConfigDir opens the app configuration & log directory in the OS file explorer.
func (a *ColabApp) OpenConfigDir() error {
	return a.OpenLogDir()
}

// OpenLogDir opens the directory containing colab-studio.log in the OS file explorer.
func (a *ColabApp) OpenLogDir() error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("explorer", a.configDir).Start()
	case "darwin":
		return exec.Command("open", a.configDir).Start()
	default:
		return exec.Command("xdg-open", a.configDir).Start()
	}
}

// ClearLogs clears the in-memory UI event log (disk log file is preserved).
func (a *ColabApp) ClearLogs() AppState {
	a.logMu.Lock()
	a.logs = nil
	a.logMu.Unlock()
	a.broadcastState()
	return a.GetState()
}

func (a *ColabApp) resolveRuntimeTarget(endpoint string) (tunnel.RuntimeTarget, bool) {
	a.mu.RLock()
	as, ok := a.assignments[endpoint]
	a.mu.RUnlock()
	if !ok {
		return tunnel.RuntimeTarget{}, false
	}
	return tunnel.RuntimeTarget{
		Endpoint:   as.Endpoint,
		RuntimeURL: as.RuntimeProxyInfo.URL,
		ProxyToken: as.RuntimeProxyInfo.Token,
	}, true
}

func (a *ColabApp) broadcastState() {
	if a.sink != nil {
		a.sink.EmitState(a.GetState())
	}
}

func (a *ColabApp) emitNotice(level, message string) {
	if a.sink != nil {
		a.sink.EmitNotice(Notice{Level: level, Message: message})
	}
}

func (a *ColabApp) addLog(level, message string) {
	now := time.Now()
	a.logMu.Lock()
	a.logSeq++
	entry := LogEntry{
		ID:      a.logSeq,
		Time:    now.Format("15:04:05"),
		Level:   level,
		Message: message,
	}
	a.logs = append(a.logs, entry)
	if len(a.logs) > 300 {
		a.logs = a.logs[len(a.logs)-300:]
	}
	if a.logFile != nil {
		line := fmt.Sprintf("[%s] [%s] %s\n", now.Format("2006-01-02 15:04:05"), strings.ToUpper(level), message)
		_, _ = a.logFile.WriteString(line)
	}
	a.logMu.Unlock()

	if a.sink != nil {
		a.sink.EmitLog(entry)
	}
}

func (a *ColabApp) loadSettings() {
	data, err := os.ReadFile(a.settingsPath)
	if err != nil {
		return
	}
	s := persistedSettings{
		Aliases:   make(map[string]string),
		Tailscale: tailscale.DefaultConfig(),
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return
	}
	if s.Aliases == nil {
		s.Aliases = make(map[string]string)
	}
	if s.Tailscale.Tags == "" {
		s.Tailscale.Tags = "tag:colab"
	}
	if s.Tailscale.HostnamePrefix == "" {
		s.Tailscale.HostnamePrefix = "colab"
	}
	a.settings = s
}

func (a *ColabApp) saveSettings() {
	a.mu.RLock()
	data, err := json.MarshalIndent(a.settings, "", "  ")
	path := a.settingsPath
	a.mu.RUnlock()
	if err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}
