package tailscale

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

const DefaultAPIBase = "https://api.tailscale.com"

// Config holds persisted Tailscale OAuth Client configuration managed in unified Settings.
type Config struct {
	Enabled        bool   `json:"enabled"`
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret"`
	Tags           string `json:"tags"`           // comma-separated ACL tags, e.g. "tag:colab"
	HostnamePrefix string `json:"hostnamePrefix"` // default "colab"
	EnableSSH      bool   `json:"enableSsh"`
	Ephemeral      bool   `json:"ephemeral"`
}

// DefaultConfig returns sensible defaults for Colab Tailscale nodes.
func DefaultConfig() Config {
	return Config{
		Tags:           "tag:colab",
		HostnamePrefix: "colab",
		EnableSSH:      true,
		Ephemeral:      true,
	}
}

// IsConfigured reports whether required OAuth credentials and tags are populated.
func (c Config) IsConfigured() bool {
	return strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.ClientSecret) != "" &&
		len(ParseTags(c.Tags)) > 0
}

// ParseTags normalizes a comma/space-separated tag list and ensures each entry has a "tag:" prefix.
func ParseTags(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	})
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "tag:") {
			p = "tag:" + p
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// SanitizeHostname builds a valid DNS-compatible Tailscale hostname from prefix and label.
func SanitizeHostname(prefix, label string) string {
	clean := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		var b strings.Builder
		lastDash := false
		for _, r := range s {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
				lastDash = false
			} else if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
		return strings.Trim(b.String(), "-")
	}
	p := clean(prefix)
	if p == "" {
		p = "colab"
	}
	l := clean(label)
	full := p
	if l != "" && l != p {
		full = p + "-" + l
	}
	if len(full) > 55 {
		full = strings.TrimRight(full[:55], "-")
	}
	return full
}

// NodeInfo describes a connected Tailscale node on the Colab VM.
type NodeInfo struct {
	IP       string `json:"ip"`
	Hostname string `json:"hostname"`
	DNSName  string `json:"dnsName"`
	State    string `json:"state"`
}

// Client talks to Tailscale's OAuth and Auth Key REST APIs.
type Client struct {
	APIBase    string
	HTTPClient *http.Client // optional override for tests
}

// NewClient constructs a Tailscale API client.
func NewClient() *Client {
	return &Client{APIBase: DefaultAPIBase}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return auth.NewHTTPClient(25 * time.Second)
}

func (c *Client) apiBase() string {
	if strings.TrimSpace(c.APIBase) == "" {
		return DefaultAPIBase
	}
	return strings.TrimRight(c.APIBase, "/")
}

// FetchOAuthToken exchanges Tailscale OAuth client credentials for a short-lived API access token.
func (c *Client) FetchOAuthToken(ctx context.Context, clientID, clientSecret string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return "", errors.New("Tailscale OAuth Client ID 和 Client Secret 不能为空")
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("grant_type", "client_credentials")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("请求 Tailscale OAuth 接口失败: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Tailscale OAuth 鉴权失败（HTTP %d）: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", errors.New("Tailscale OAuth 未返回有效的 access_token")
	}
	return parsed.AccessToken, nil
}

// SanitizeKeyDescription enforces Tailscale's /keys description rules:
// only ASCII letters, digits, spaces, and hyphens, up to 50 characters.
func SanitizeKeyDescription(raw string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
			lastSpace = false
		case r == ' ' || r == '_' || r == ':' || r == '/':
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
		if b.Len() >= 50 {
			break
		}
	}
	res := strings.TrimSpace(b.String())
	if res == "" {
		return "Colab Studio"
	}
	return res
}

// CreateAuthKey mints a single-use, preauthorized Tailscale auth key via the OAuth API.
func (c *Client) CreateAuthKey(ctx context.Context, cfg Config, description string) (string, error) {
	tags := ParseTags(cfg.Tags)
	if len(tags) == 0 {
		return "", errors.New("Tailscale OAuth 签发 Auth Key 必须至少配置一个 ACL 标签（例如 tag:colab）")
	}

	accessToken, err := c.FetchOAuthToken(ctx, cfg.ClientID, cfg.ClientSecret)
	if err != nil {
		return "", err
	}

	payload := map[string]any{
		"capabilities": map[string]any{
			"devices": map[string]any{
				"create": map[string]any{
					"reusable":      false,
					"ephemeral":     cfg.Ephemeral,
					"preauthorized": true,
					"tags":          tags,
				},
			},
		},
		"expirySeconds": 600,
		"description":   SanitizeKeyDescription(description),
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/api/v2/tailnet/-/keys", bytes.NewReader(rawPayload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("调用 Tailscale 创建 Auth Key 失败: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadRequest {
			return "", fmt.Errorf("Tailscale 签发 Auth Key 被拒绝（HTTP %d，请检查 OAuth Client 是否勾选 auth_keys 写权限且允许使用标签 %s）: %s", resp.StatusCode, strings.Join(tags, ","), msg)
		}
		return "", fmt.Errorf("Tailscale 创建 Auth Key 失败（HTTP %d）: %s", resp.StatusCode, msg)
	}

	var keyResp struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &keyResp); err != nil || keyResp.Key == "" {
		return "", errors.New("Tailscale API 未返回有效的 auth key")
	}
	return keyResp.Key, nil
}

// BuildSetupCommand returns a bash command that reads the single-use auth key from stdin,
// installs Tailscale static binaries (if needed), starts tailscaled in Colab-compatible
// userspace-networking mode, brings the node up, and prints a JSON result marker.
func BuildSetupCommand(hostname string, enableSSH bool) string {
	sshFlag := ""
	if enableSSH {
		sshFlag = " --ssh"
	}
	script := `set -euo pipefail
TS_HOSTNAME="$1"
IFS= read -r TS_AUTHKEY
if [ -z "${TS_AUTHKEY:-}" ]; then
  echo "missing authkey on stdin" >&2
  exit 1
fi

if ! command -v tailscaled >/dev/null 2>&1 || ! command -v tailscale >/dev/null 2>&1; then
  TARBALL=$(python3 -c "import json,urllib.request; print(json.load(urllib.request.urlopen(\"https://pkgs.tailscale.com/stable/?mode=json\", timeout=20))[\"Tarballs\"][\"amd64\"])")
  TMPDIR=$(mktemp -d /tmp/ts-install.XXXXXX)
  curl -fsSL "https://pkgs.tailscale.com/stable/${TARBALL}" -o "${TMPDIR}/ts.tgz"
  tar -xzf "${TMPDIR}/ts.tgz" -C "${TMPDIR}"
  cp "${TMPDIR}"/tailscale_*_amd64/tailscale /usr/local/bin/tailscale
  cp "${TMPDIR}"/tailscale_*_amd64/tailscaled /usr/local/bin/tailscaled
  chmod +x /usr/local/bin/tailscale /usr/local/bin/tailscaled
  rm -rf "${TMPDIR}"
fi

mkdir -p /tmp/tailscale
SOCK="/tmp/tailscaled.sock"
if ! tailscale --socket="${SOCK}" status >/dev/null 2>&1; then
  pkill -x tailscaled 2>/dev/null || true
  rm -f "${SOCK}"
  setsid nohup tailscaled \
    --tun=userspace-networking \
    --state=/tmp/tailscale/tailscaled.state \
    --socket="${SOCK}" \
    --socks5-server=localhost:1055 \
    --outbound-http-proxy-listen=localhost:1055 \
    > /tmp/tailscaled.log 2>&1 < /dev/null &
  for _ in $(seq 1 30); do
    if [ -S "${SOCK}" ]; then
      break
    fi
    sleep 0.5
  done
fi

tailscale --socket="${SOCK}" up \
  --auth-key="${TS_AUTHKEY}" \
  --hostname="${TS_HOSTNAME}" \
  --accept-dns=false` + sshFlag + `

echo -n "__COLAB_TS_STATUS__="
tailscale --socket="${SOCK}" status --json | python3 -c "import json,sys; s=json.load(sys.stdin); n=s.get(\"Self\") or {}; ips=n.get(\"TailscaleIPs\") or []; ipv4=next((i for i in ips if \".\" in i),(ips[0] if ips else \"\")); print(json.dumps({\"ip\":ipv4,\"hostname\":n.get(\"HostName\") or \"\",\"dnsName\":(n.get(\"DNSName\") or \"\").rstrip(\".\"),\"state\":s.get(\"BackendState\") or \"\"}))"
`
	return fmt.Sprintf("bash -c '%s' -- '%s'", script, hostname)
}

// ParseSetupOutput extracts NodeInfo from the remote script stdout.
func ParseSetupOutput(output string) (*NodeInfo, error) {
	const marker = "__COLAB_TS_STATUS__="
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if idx := strings.Index(line, marker); idx >= 0 {
			rawJSON := strings.TrimSpace(line[idx+len(marker):])
			var info NodeInfo
			if err := json.Unmarshal([]byte(rawJSON), &info); err != nil {
				return nil, fmt.Errorf("解析 Tailscale 状态 JSON 失败: %w", err)
			}
			if info.IP == "" {
				return nil, fmt.Errorf("Tailscale 已运行但尚未分配 IPv4（state=%s）", info.State)
			}
			return &info, nil
		}
	}
	return nil, errors.New("未在远程输出中找到 Tailscale 状态信息")
}
