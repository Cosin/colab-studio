package keepalive

import (
	"context"
	"strings"
	"sync"
	"time"

	"colab-gui/internal/colab"
)

const (
	DefaultIntervalSec = 120
	MinIntervalSec     = 30
	MaxIntervalSec     = 600
)

// Status describes the live keep-alive state of a single Colab runtime.
type Status struct {
	Endpoint            string    `json:"endpoint"`
	Enabled             bool      `json:"enabled"`
	IntervalSec         int       `json:"intervalSec"`
	SuccessCount        int       `json:"successCount"`
	FailureCount        int       `json:"failureCount"`
	ConsecutiveFailures int       `json:"consecutiveFailures"`
	LastPingAt          time.Time `json:"lastPingAt,omitempty"`
	NextPingAt          time.Time `json:"nextPingAt,omitempty"`
	LastResult          string    `json:"lastResult"` // "idle" | "ok" | "error"
	LastError           string    `json:"lastError,omitempty"`
	SSHHeartbeat        bool      `json:"sshHeartbeat"`
}

// Pinger abstracts the keep-alive call for testing and decoupling.
type Pinger interface {
	KeepAlive(ctx context.Context, endpoint string) error
}

// Callbacks lets the app react to keep-alive ticks and logs.
type Callbacks struct {
	OnChange       func()
	OnLog          func(level, message string)
	OnSSHHeartbeat func(endpoint string) bool
	OnRefreshToken func(ctx context.Context)
}

type worker struct {
	status Status
	cancel context.CancelFunc
}

// Manager runs per-runtime periodic keep-alive loops.
type Manager struct {
	mu      sync.Mutex
	pinger  Pinger
	cb      Callbacks
	workers map[string]*worker
}

// NewManager creates a keep-alive Manager.
func NewManager(pinger Pinger, cb Callbacks) *Manager {
	return &Manager{
		pinger:  pinger,
		cb:      cb,
		workers: make(map[string]*worker),
	}
}

func clampInterval(sec int) int {
	if sec <= 0 {
		return DefaultIntervalSec
	}
	if sec < MinIntervalSec {
		return MinIntervalSec
	}
	if sec > MaxIntervalSec {
		return MaxIntervalSec
	}
	return sec
}

// Start enables (or updates interval for) keep-alive on the given runtime endpoint.
func (m *Manager) Start(endpoint string, intervalSec int) Status {
	intervalSec = clampInterval(intervalSec)

	m.mu.Lock()
	if existing, ok := m.workers[endpoint]; ok {
		existing.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{
		status: Status{
			Endpoint:    endpoint,
			Enabled:     true,
			IntervalSec: intervalSec,
			LastResult:  "idle",
		},
		cancel: cancel,
	}
	m.workers[endpoint] = w
	snapshot := w.status
	m.mu.Unlock()

	m.log("info", "已开启保活 ["+endpoint+"]，间隔 "+itoa(intervalSec)+" 秒")
	m.notify()

	go m.runLoop(ctx, endpoint, w, time.Duration(intervalSec)*time.Second)
	return snapshot
}

// Stop disables keep-alive for an endpoint.
func (m *Manager) Stop(endpoint string) {
	m.mu.Lock()
	w, ok := m.workers[endpoint]
	if ok {
		w.cancel()
		delete(m.workers, endpoint)
	}
	m.mu.Unlock()

	if ok {
		m.log("info", "已停止保活 ["+endpoint+"]")
		m.notify()
	}
}

// PingNow triggers an immediate one-shot keep-alive request for an endpoint.
func (m *Manager) PingNow(ctx context.Context, endpoint string) error {
	err := m.pinger.KeepAlive(ctx, endpoint)
	now := time.Now()

	m.mu.Lock()
	if w, ok := m.workers[endpoint]; ok {
		w.status.LastPingAt = now
		if err != nil {
			w.status.FailureCount++
			w.status.ConsecutiveFailures++
			w.status.LastResult = "error"
			w.status.LastError = err.Error()
		} else {
			w.status.SuccessCount++
			w.status.ConsecutiveFailures = 0
			w.status.LastResult = "ok"
			w.status.LastError = ""
		}
	}
	m.mu.Unlock()

	if err != nil {
		m.log("error", "手动保活失败 ["+endpoint+"]: "+err.Error())
	} else {
		m.log("success", "手动保活成功 ["+endpoint+"]")
	}
	m.notify()
	return err
}

// StopAll halts all active keep-alive goroutines.
func (m *Manager) StopAll() {
	m.mu.Lock()
	for ep, w := range m.workers {
		w.cancel()
		delete(m.workers, ep)
	}
	m.mu.Unlock()
}

// PruneInactive stops keep-alive workers whose endpoints are no longer present.
func (m *Manager) PruneInactive(activeEndpoints map[string]bool) {
	var stopped []string
	m.mu.Lock()
	for ep, w := range m.workers {
		if !activeEndpoints[ep] {
			w.cancel()
			delete(m.workers, ep)
			stopped = append(stopped, ep)
		}
	}
	m.mu.Unlock()

	for _, ep := range stopped {
		m.log("warn", "机器 ["+ep+"] 已下线，自动停止保活任务")
	}
	if len(stopped) > 0 {
		m.notify()
	}
}

// Snapshot returns a copy of all active keep-alive statuses keyed by endpoint.
func (m *Manager) Snapshot() map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Status, len(m.workers))
	for ep, w := range m.workers {
		out[ep] = w.status
	}
	return out
}

func (m *Manager) runLoop(ctx context.Context, endpoint string, w *worker, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	tickCount := 0
	doPing := func() bool {
		pingCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()

		err := m.pinger.KeepAlive(pingCtx, endpoint)
		sshOK := false
		if m.cb.OnSSHHeartbeat != nil {
			sshOK = m.cb.OnSSHHeartbeat(endpoint)
		}
		// Every 10 ticks (~20 min at default interval), refresh assignment proxy tokens.
		tickCount++
		if err == nil && tickCount%10 == 0 && m.cb.OnRefreshToken != nil {
			go m.cb.OnRefreshToken(context.Background())
		}

		now := time.Now()
		autoStop := false

		m.mu.Lock()
		if cur, ok := m.workers[endpoint]; ok && cur == w {
			w.status.LastPingAt = now
			w.status.NextPingAt = now.Add(interval)
			w.status.SSHHeartbeat = sshOK
			if err != nil {
				w.status.FailureCount++
				w.status.ConsecutiveFailures++
				w.status.LastResult = "error"
				w.status.LastError = err.Error()
				if strings.Contains(err.Error(), "404") {
					autoStop = true
					delete(m.workers, endpoint)
				}
			} else {
				w.status.SuccessCount++
				w.status.ConsecutiveFailures = 0
				w.status.LastResult = "ok"
				w.status.LastError = ""
			}
		}
		m.mu.Unlock()

		if err != nil {
			m.log("error", "保活心跳失败 ["+endpoint+"]: "+err.Error())
		} else {
			extra := ""
			if sshOK {
				extra = " (+SSH心跳)"
			}
			m.log("info", "保活心跳成功 ["+endpoint+"]"+extra)
		}
		if autoStop {
			m.log("warn", "机器 ["+endpoint+"] 返回 404，已自动停止保活")
		}
		m.notify()
		return !autoStop
	}

	if !doPing() {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !doPing() {
				return
			}
		}
	}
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

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// Compile-time check that *colab.Client implements Pinger.
var _ Pinger = (*colab.Client)(nil)
