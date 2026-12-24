package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// ForwardMode defines port forwarding direction.
type ForwardMode string

const (
	// ModeLocal is SSH -L: listens on 127.0.0.1:LocalPort and forwards to RemoteHost:RemotePort inside Colab.
	ModeLocal ForwardMode = "local"
	// ModeRemote is SSH -R: listens on Colab RemoteHost:RemotePort and forwards to 127.0.0.1:LocalPort locally.
	ModeRemote ForwardMode = "remote"
)

// ForwardRule is the serializable view of a port-forwarding rule.
type ForwardRule struct {
	ID          string      `json:"id"`
	Endpoint    string      `json:"endpoint"`
	Name        string      `json:"name"`
	Mode        ForwardMode `json:"mode"`
	LocalPort   int         `json:"localPort"`
	RemoteHost  string      `json:"remoteHost"`
	RemotePort  int         `json:"remotePort"`
	Running     bool        `json:"running"`
	Error       string      `json:"error,omitempty"`
	ActiveConns int64       `json:"activeConns"`
	TotalConns  int64       `json:"totalConns"`
	BytesSent   int64       `json:"bytesSent"`
	BytesRecv   int64       `json:"bytesRecv"`
	StartedAt   time.Time   `json:"startedAt,omitempty"`
}

// SSHBridgeInfo describes a local TCP-to-WebSocket SSH proxy gateway for an endpoint.
type SSHBridgeInfo struct {
	Endpoint      string    `json:"endpoint"`
	LocalPort     int       `json:"localPort"`
	Running       bool      `json:"running"`
	ActiveConns   int64     `json:"activeConns"`
	TotalConns    int64     `json:"totalConns"`
	SSHCommand    string    `json:"sshCommand"`
	VSCodeConfig  string    `json:"vscodeConfig"`
	KeyPath       string    `json:"keyPath"`
	StartedAt     time.Time `json:"startedAt,omitempty"`
	LastError     string    `json:"lastError,omitempty"`
}

// RuntimeTarget provides up-to-date connection credentials for an endpoint.
type RuntimeTarget struct {
	Endpoint   string
	RuntimeURL string
	ProxyToken string
}

// Callbacks connects the tunnel manager back to the app for logs, target lookups, and UI updates.
type Callbacks struct {
	ResolveTarget func(endpoint string) (RuntimeTarget, bool)
	OnChange      func()
	OnLog         func(level, message string)
}

type sshSession struct {
	endpoint string
	client   *ssh.Client
	cancel   context.CancelFunc
	closed   atomic.Bool
}

type forwardEntry struct {
	rule        ForwardRule
	listener    net.Listener
	cancel      context.CancelFunc
	activeConns atomic.Int64
	totalConns  atomic.Int64
	bytesSent   atomic.Int64
	bytesRecv   atomic.Int64
}

type bridgeEntry struct {
	endpoint    string
	localPort   int
	listener    net.Listener
	cancel      context.CancelFunc
	startedAt   time.Time
	lastError   string
	activeConns atomic.Int64
	totalConns  atomic.Int64
}

// Manager manages multiplexed SSH port forwards (-L / -R) and local SSH proxy bridges.
type Manager struct {
	mu       sync.Mutex
	key      *KeyPair
	cb       Callbacks
	sessions map[string]*sshSession
	forwards map[string]*forwardEntry
	bridges  map[string]*bridgeEntry
	nextID   atomic.Int64
}

// NewManager creates a tunnel Manager with a managed Ed25519 key pair.
func NewManager(configDir string, cb Callbacks) (*Manager, error) {
	key, err := EnsureEd25519Key(configDir)
	if err != nil {
		return nil, err
	}
	return &Manager{
		key:      key,
		cb:       cb,
		sessions: make(map[string]*sshSession),
		forwards: make(map[string]*forwardEntry),
		bridges:  make(map[string]*bridgeEntry),
	}, nil
}

// KeyInfo returns the managed Ed25519 key paths and public key string.
func (m *Manager) KeyInfo() (privPath, pubLine string) {
	return m.key.PrivateKeyPath, m.key.PublicKeyLine
}

// ConnectedEndpoints returns endpoints that currently have an active shared SSH client.
func (m *Manager) ConnectedEndpoints() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool, len(m.sessions))
	for ep, s := range m.sessions {
		if !s.closed.Load() {
			out[ep] = true
		}
	}
	return out
}

// SendSSHKeepAlive sends an OpenSSH keepalive request on an already-open shared SSH client.
func (m *Manager) SendSSHKeepAlive(endpoint string) bool {
	m.mu.Lock()
	s, ok := m.sessions[endpoint]
	m.mu.Unlock()
	if !ok || s.closed.Load() {
		return false
	}
	_, _, err := s.client.SendRequest("keepalive@openssh.com", true, nil)
	if err != nil {
		m.dropSession(endpoint, s)
		return false
	}
	return true
}

// RunCommand executes a shell command on the Colab runtime over the shared SSH connection.
// Optional stdinData is fed to the remote command's stdin (useful for passing secrets safely).
func (m *Manager) RunCommand(ctx context.Context, endpoint, stdinData, command string) (string, error) {
	client, err := m.getOrDialSSH(ctx, endpoint)
	if err != nil {
		return "", err
	}

	sess, err := client.NewSession()
	if err != nil {
		// Retry once with a fresh shared SSH connection if the existing one became stale.
		m.mu.Lock()
		old := m.sessions[endpoint]
		m.mu.Unlock()
		if old != nil {
			m.dropSession(endpoint, old)
		}
		client, err = m.getOrDialSSH(ctx, endpoint)
		if err != nil {
			return "", err
		}
		sess, err = client.NewSession()
		if err != nil {
			return "", fmt.Errorf("创建 SSH 会话失败: %w", err)
		}
	}
	defer sess.Close()

	if stdinData != "" {
		sess.Stdin = strings.NewReader(stdinData)
	}
	var out bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &out

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(command)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return out.String(), ctx.Err()
	case err := <-done:
		return out.String(), err
	}
}

func (m *Manager) getOrDialSSH(ctx context.Context, endpoint string) (*ssh.Client, error) {
	m.mu.Lock()
	if s, ok := m.sessions[endpoint]; ok && !s.closed.Load() {
		client := s.client
		m.mu.Unlock()
		return client, nil
	}
	m.mu.Unlock()

	if m.cb.ResolveTarget == nil {
		return nil, errors.New("未配置 Runtime 解析器")
	}
	target, ok := m.cb.ResolveTarget(endpoint)
	if !ok {
		return nil, fmt.Errorf("未找到机器 %s，请先刷新机器列表", endpoint)
	}

	m.log("info", fmt.Sprintf("正在建立到 [%s] 的共享 SSH 隧道...", endpoint))
	rawConn, err := DialSSHWebSocket(ctx, target.RuntimeURL, target.ProxyToken, m.key.PublicKeyLine, "proxy")
	if err != nil {
		return nil, err
	}

	sshCfg := &ssh.ClientConfig{
		User: "root",
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(m.key.Signer),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         25 * time.Second,
	}

	c, chans, reqs, err := ssh.NewClientConn(rawConn, "colab-runtime:22", sshCfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("SSH 握手失败: %w", err)
	}
	client := ssh.NewClient(c, chans, reqs)

	sessCtx, cancel := context.WithCancel(context.Background())
	sess := &sshSession{
		endpoint: endpoint,
		client:   client,
		cancel:   cancel,
	}

	m.mu.Lock()
	// Check if another goroutine connected concurrently.
	if existing, ok := m.sessions[endpoint]; ok && !existing.closed.Load() {
		m.mu.Unlock()
		cancel()
		_ = client.Close()
		return existing.client, nil
	}
	m.sessions[endpoint] = sess
	m.mu.Unlock()

	// Monitor session death & send periodic SSH keepalive every 30s.
	go func() {
		defer m.dropSession(endpoint, sess)
		waitCh := make(chan error, 1)
		go func() { waitCh <- client.Wait() }()

		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case err := <-waitCh:
				if err != nil && !sess.closed.Load() {
					m.log("warn", fmt.Sprintf("共享 SSH 隧道 [%s] 已断开: %v", endpoint, err))
				}
				return
			case <-ticker.C:
				if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
					m.log("warn", fmt.Sprintf("共享 SSH 隧道 [%s] 心跳失败: %v", endpoint, err))
					return
				}
			}
		}
	}()

	m.log("success", fmt.Sprintf("共享 SSH 隧道 [%s] 已就绪（多路复用，不占额外 SSH 名额）", endpoint))
	m.notify()
	return client, nil
}

func (m *Manager) dropSession(endpoint string, sess *sshSession) {
	if !sess.closed.CompareAndSwap(false, true) {
		return
	}
	sess.cancel()
	_ = sess.client.Close()

	m.mu.Lock()
	if cur, ok := m.sessions[endpoint]; ok && cur == sess {
		delete(m.sessions, endpoint)
	}
	m.mu.Unlock()
	m.notify()
}

// StartForward creates and starts a port-forwarding rule (-L or -R).
func (m *Manager) StartForward(ctx context.Context, req ForwardRule) (ForwardRule, error) {
	if req.Endpoint == "" {
		return ForwardRule{}, errors.New("请先选择一台 Colab 机器")
	}
	if req.LocalPort < 1 || req.LocalPort > 65535 || req.RemotePort < 1 || req.RemotePort > 65535 {
		return ForwardRule{}, errors.New("端口号必须在 1 - 65535 之间")
	}
	if req.Mode == "" {
		req.Mode = ModeLocal
	}
	if req.RemoteHost == "" {
		req.RemoteHost = "127.0.0.1"
	}
	if req.Name == "" {
		if req.Mode == ModeLocal {
			req.Name = fmt.Sprintf("本地:%d → 远端:%d", req.LocalPort, req.RemotePort)
		} else {
			req.Name = fmt.Sprintf("远端:%d → 本地:%d", req.RemotePort, req.LocalPort)
		}
	}

	sshClient, err := m.getOrDialSSH(ctx, req.Endpoint)
	if err != nil {
		return ForwardRule{}, err
	}

	id := req.ID
	if id == "" {
		id = fmt.Sprintf("fwd-%d-%d", time.Now().Unix(), m.nextID.Add(1))
	}

	var ln net.Listener
	if req.Mode == ModeLocal {
		ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", req.LocalPort))
		if err != nil {
			return ForwardRule{}, fmt.Errorf("无法监听本地端口 %d（可能被占用）: %w", req.LocalPort, err)
		}
	} else {
		ln, err = sshClient.Listen("tcp", fmt.Sprintf("%s:%d", req.RemoteHost, req.RemotePort))
		if err != nil {
			return ForwardRule{}, fmt.Errorf("无法在 Colab 远端监听端口 %d: %w", req.RemotePort, err)
		}
	}

	fwdCtx, cancel := context.WithCancel(context.Background())
	entry := &forwardEntry{
		rule: ForwardRule{
			ID:         id,
			Endpoint:   req.Endpoint,
			Name:       req.Name,
			Mode:       req.Mode,
			LocalPort:  req.LocalPort,
			RemoteHost: req.RemoteHost,
			RemotePort: req.RemotePort,
			Running:    true,
			StartedAt:  time.Now(),
		},
		listener: ln,
		cancel:   cancel,
	}

	m.mu.Lock()
	if old, exists := m.forwards[id]; exists {
		old.cancel()
		_ = old.listener.Close()
	}
	m.forwards[id] = entry
	m.mu.Unlock()

	go m.serveForward(fwdCtx, entry)

	dirText := fmt.Sprintf("127.0.0.1:%d -> %s:%d", req.LocalPort, req.RemoteHost, req.RemotePort)
	if req.Mode == ModeRemote {
		dirText = fmt.Sprintf("远端 %s:%d -> 本地 127.0.0.1:%d", req.RemoteHost, req.RemotePort, req.LocalPort)
	}
	m.log("success", fmt.Sprintf("端口转发已启动 [%s] %s", req.Endpoint, dirText))
	m.notify()
	return entry.snapshot(), nil
}

func (m *Manager) serveForward(ctx context.Context, entry *forwardEntry) {
	defer func() {
		_ = entry.listener.Close()
		m.mu.Lock()
		entry.rule.Running = false
		m.mu.Unlock()
		m.notify()
	}()

	for {
		srcConn, err := entry.listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				m.mu.Lock()
				entry.rule.Error = err.Error()
				m.mu.Unlock()
				return
			}
		}

		go func(local net.Conn) {
			defer local.Close()
			entry.activeConns.Add(1)
			entry.totalConns.Add(1)
			m.notify()
			defer func() {
				entry.activeConns.Add(-1)
				m.notify()
			}()

			var dst net.Conn
			var dialErr error
			if entry.rule.Mode == ModeLocal {
				sshClient, err := m.getOrDialSSH(ctx, entry.rule.Endpoint)
				if err != nil {
					m.log("error", fmt.Sprintf("转发 [%s] 连接 SSH 失败: %v", entry.rule.Name, err))
					return
				}
				remoteAddr := fmt.Sprintf("%s:%d", entry.rule.RemoteHost, entry.rule.RemotePort)
				dst, dialErr = sshClient.Dial("tcp", remoteAddr)
				if dialErr != nil {
					// If SSH connection went stale, drop and retry once.
					m.mu.Lock()
					sess := m.sessions[entry.rule.Endpoint]
					m.mu.Unlock()
					if sess != nil {
						m.dropSession(entry.rule.Endpoint, sess)
					}
					if sshClient2, err2 := m.getOrDialSSH(ctx, entry.rule.Endpoint); err2 == nil {
						dst, dialErr = sshClient2.Dial("tcp", remoteAddr)
					}
				}
			} else {
				dst, dialErr = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", entry.rule.LocalPort), 10*time.Second)
			}
			if dialErr != nil {
				m.log("warn", fmt.Sprintf("转发 [%s] 目标端口未就绪: %v", entry.rule.Name, dialErr))
				return
			}
			defer dst.Close()

			pipeBidirectional(local, dst, &entry.bytesSent, &entry.bytesRecv)
		}(srcConn)
	}
}

// StopForward stops and removes a port-forwarding rule.
func (m *Manager) StopForward(id string) {
	m.mu.Lock()
	entry, ok := m.forwards[id]
	if ok {
		entry.cancel()
		_ = entry.listener.Close()
		delete(m.forwards, id)
	}
	m.mu.Unlock()

	if ok {
		m.log("info", fmt.Sprintf("已停止端口转发 [%s]", entry.rule.Name))
		m.notify()
	}
}

// ListForwards returns a sorted snapshot of all active port-forwarding rules.
func (m *Manager) ListForwards() []ForwardRule {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ForwardRule, 0, len(m.forwards))
	for _, e := range m.forwards {
		out = append(out, e.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Endpoint != out[j].Endpoint {
			return out[i].Endpoint < out[j].Endpoint
		}
		return out[i].LocalPort < out[j].LocalPort
	})
	return out
}

func (e *forwardEntry) snapshot() ForwardRule {
	r := e.rule
	r.ActiveConns = e.activeConns.Load()
	r.TotalConns = e.totalConns.Load()
	r.BytesSent = e.bytesSent.Load()
	r.BytesRecv = e.bytesRecv.Load()
	return r
}

// StartSSHBridge opens a local TCP listener that bridges raw SSH traffic directly to Colab's /colab/ssh WebSocket.
// Any standard SSH client or VS Code Remote-SSH can connect to 127.0.0.1:<localPort> with the managed Ed25519 key.
func (m *Manager) StartSSHBridge(endpoint string, localPort int) (SSHBridgeInfo, error) {
	if endpoint == "" {
		return SSHBridgeInfo{}, errors.New("endpoint 不能为空")
	}
	if localPort < 0 || localPort > 65535 {
		return SSHBridgeInfo{}, errors.New("端口号必须在 0 - 65535 之间")
	}

	m.mu.Lock()
	if existing, ok := m.bridges[endpoint]; ok {
		info := m.bridgeInfoLocked(existing)
		m.mu.Unlock()
		return info, nil
	}
	m.mu.Unlock()

	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return SSHBridgeInfo{}, fmt.Errorf("无法监听本地 SSH 网关端口 %d: %w", localPort, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port

	bCtx, cancel := context.WithCancel(context.Background())
	entry := &bridgeEntry{
		endpoint:  endpoint,
		localPort: actualPort,
		listener:  ln,
		cancel:    cancel,
		startedAt: time.Now(),
	}

	m.mu.Lock()
	m.bridges[endpoint] = entry
	info := m.bridgeInfoLocked(entry)
	m.mu.Unlock()

	go m.serveBridge(bCtx, entry)
	m.log("success", fmt.Sprintf("本地 SSH 入口已启动 [%s] -> 127.0.0.1:%d", endpoint, actualPort))
	m.notify()
	return info, nil
}

func (m *Manager) serveBridge(ctx context.Context, entry *bridgeEntry) {
	defer func() {
		_ = entry.listener.Close()
		m.mu.Lock()
		if cur, ok := m.bridges[entry.endpoint]; ok && cur == entry {
			delete(m.bridges, entry.endpoint)
		}
		m.mu.Unlock()
		m.notify()
	}()

	for {
		tcpConn, err := entry.listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				return
			}
		}

		go func(local net.Conn) {
			defer local.Close()
			entry.activeConns.Add(1)
			entry.totalConns.Add(1)
			m.notify()
			defer func() {
				entry.activeConns.Add(-1)
				m.notify()
			}()

			if m.cb.ResolveTarget == nil {
				return
			}
			target, ok := m.cb.ResolveTarget(entry.endpoint)
			if !ok {
				m.log("error", fmt.Sprintf("SSH 入口 [%s] 找不到目标机器", entry.endpoint))
				return
			}
			wsConn, err := DialSSHWebSocket(ctx, target.RuntimeURL, target.ProxyToken, m.key.PublicKeyLine, "interactive")
			if err != nil {
				m.mu.Lock()
				entry.lastError = err.Error()
				m.mu.Unlock()
				m.log("error", fmt.Sprintf("SSH 入口连接失败 [%s]: %v", entry.endpoint, err))
				m.notify()
				return
			}
			defer wsConn.Close()

			var tx, rx atomic.Int64
			pipeBidirectional(local, wsConn, &tx, &rx)
		}(tcpConn)
	}
}

// StopSSHBridge closes the local SSH TCP bridge for an endpoint.
func (m *Manager) StopSSHBridge(endpoint string) {
	m.mu.Lock()
	entry, ok := m.bridges[endpoint]
	if ok {
		entry.cancel()
		_ = entry.listener.Close()
		delete(m.bridges, endpoint)
	}
	m.mu.Unlock()

	if ok {
		m.log("info", fmt.Sprintf("已关闭本地 SSH 入口 [%s]", endpoint))
		m.notify()
	}
}

// ListBridges returns all running local SSH bridges keyed by endpoint.
func (m *Manager) ListBridges() map[string]SSHBridgeInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]SSHBridgeInfo, len(m.bridges))
	for ep, b := range m.bridges {
		out[ep] = m.bridgeInfoLocked(b)
	}
	return out
}

func (m *Manager) bridgeInfoLocked(b *bridgeEntry) SSHBridgeInfo {
	keyPath := filepath.ToSlash(m.key.PrivateKeyPath)
	nullDev := "/dev/null"
	if runtime.GOOS == "windows" {
		nullDev = "NUL"
	}
	sshCmd := fmt.Sprintf(
		`ssh -i "%s" -p %d -o StrictHostKeyChecking=no -o UserKnownHostsFile=%s -t root@127.0.0.1 "cd /content 2>/dev/null; exec ${SHELL:-/bin/bash} -l"`,
		keyPath, b.localPort, nullDev,
	)
	alias := sanitizeHostAlias(b.endpoint)
	vscodeCfg := fmt.Sprintf(
		"Host colab-%s\n  HostName 127.0.0.1\n  Port %d\n  User root\n  IdentityFile \"%s\"\n  StrictHostKeyChecking no\n  UserKnownHostsFile %s",
		alias, b.localPort, keyPath, nullDev,
	)
	return SSHBridgeInfo{
		Endpoint:     b.endpoint,
		LocalPort:    b.localPort,
		Running:      true,
		ActiveConns:  b.activeConns.Load(),
		TotalConns:   b.totalConns.Load(),
		SSHCommand:   sshCmd,
		VSCodeConfig: vscodeCfg,
		KeyPath:      keyPath,
		StartedAt:    b.startedAt,
		LastError:    b.lastError,
	}
}

// OpenTerminal launches a native terminal window connected via the local SSH bridge.
func (m *Manager) OpenTerminal(endpoint string) error {
	info, err := m.StartSSHBridge(endpoint, 0)
	if err != nil {
		return err
	}

	keyPath := filepath.ToSlash(m.key.PrivateKeyPath)
	switch runtime.GOOS {
	case "windows":
		sshArgs := []string{
			"ssh",
			"-i", keyPath,
			"-p", fmt.Sprintf("%d", info.LocalPort),
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=NUL",
			"-t", "root@127.0.0.1",
			"cd /content 2>/dev/null; exec ${SHELL:-/bin/bash} -l",
		}
		if wtPath, err := exec.LookPath("wt.exe"); err == nil {
			args := append([]string{"new-tab", "--title", "Colab " + endpoint, "--"}, sshArgs...)
			return exec.Command(wtPath, args...).Start()
		}
		// Fallback to cmd start powershell
		cmdLine := info.SSHCommand
		return exec.Command("cmd", "/C", "start", "Colab SSH", "powershell", "-NoExit", "-Command", cmdLine).Start()
	case "darwin":
		script := fmt.Sprintf(`tell application "Terminal" to do script %q`, info.SSHCommand)
		return exec.Command("osascript", "-e", script).Start()
	default:
		for _, term := range []string{"x-terminal-emulator", "gnome-terminal", "konsole", "xterm"} {
			if p, err := exec.LookPath(term); err == nil {
				return exec.Command(p, "-e", "sh", "-c", info.SSHCommand).Start()
			}
		}
		return errors.New("未找到可用的终端程序，请复制 SSH 命令手动连接")
	}
}

// CleanupEndpoint stops all forwards, bridges, and SSH sessions for a removed endpoint.
func (m *Manager) CleanupEndpoint(endpoint string) {
	m.mu.Lock()
	if s, ok := m.sessions[endpoint]; ok {
		s.closed.Store(true)
		s.cancel()
		_ = s.client.Close()
		delete(m.sessions, endpoint)
	}
	if b, ok := m.bridges[endpoint]; ok {
		b.cancel()
		_ = b.listener.Close()
		delete(m.bridges, endpoint)
	}
	for id, f := range m.forwards {
		if f.rule.Endpoint == endpoint {
			f.cancel()
			_ = f.listener.Close()
			delete(m.forwards, id)
		}
	}
	m.mu.Unlock()
	m.notify()
}

// StopAll tears down every forward, bridge, and SSH connection cleanly.
func (m *Manager) StopAll() {
	m.mu.Lock()
	for id, f := range m.forwards {
		f.cancel()
		_ = f.listener.Close()
		delete(m.forwards, id)
	}
	for ep, b := range m.bridges {
		b.cancel()
		_ = b.listener.Close()
		delete(m.bridges, ep)
	}
	for ep, s := range m.sessions {
		s.closed.Store(true)
		s.cancel()
		_ = s.client.Close()
		delete(m.sessions, ep)
	}
	m.mu.Unlock()
}

func pipeBidirectional(a, b net.Conn, aToB, bToA *atomic.Int64) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src net.Conn, counter *atomic.Int64) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := src.Read(buf)
			if n > 0 {
				nw, wErr := dst.Write(buf[:n])
				if nw > 0 {
					counter.Add(int64(nw))
				}
				if wErr != nil {
					break
				}
			}
			if rErr != nil {
				break
			}
		}
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	go copySide(b, a, aToB)
	go copySide(a, b, bToA)
	wg.Wait()
}

func sanitizeHostAlias(ep string) string {
	s := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, ep)
	if s == "" {
		return "runtime"
	}
	return s
}

func (m *Manager) notify() {
	if m.cb.OnChange != nil {
		m.cb.OnChange()
	}
}

func (m *Manager) log(level, msg string) {
	if m.cb.OnLog != nil {
		m.cb.OnLog(level, msg)
	}
}
