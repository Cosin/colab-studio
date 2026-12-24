package tailscale

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseTagsAndSanitizeHostname(t *testing.T) {
	tags := ParseTags("colab, tag:gpu ; tag:colab")
	if len(tags) != 2 || tags[0] != "tag:colab" || tags[1] != "tag:gpu" {
		t.Fatalf("unexpected tags: %+v", tags)
	}
	host := SanitizeHostname("Colab Studio", "gpu_t4_abc123")
	if host != "colab-studio-gpu-t4-abc123" {
		t.Fatalf("unexpected hostname: %q", host)
	}
	desc := SanitizeKeyDescription("Colab Studio: colab-t4-1234567890123456789012345678901234567890")
	if strings.Contains(desc, ":") || len(desc) > 50 {
		t.Fatalf("invalid sanitized description: %q (len=%d)", desc, len(desc))
	}
}

func TestCreateAuthKeyOAuthFlow(t *testing.T) {
	var sawTokenReq bool
	var sawKeyReq bool
	var keyBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth/token":
			sawTokenReq = true
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), "client_id=cid-1") || !strings.Contains(string(raw), "grant_type=client_credentials") {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tskey-api-xyz","token_type":"Bearer","expires_in":3600}`))
		case "/api/v2/tailnet/-/keys":
			sawKeyReq = true
			if r.Header.Get("Authorization") != "Bearer tskey-api-xyz" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&keyBody)
			_, _ = w.Write([]byte(`{"id":"k123","key":"tskey-auth-ephemeral-999"}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := &Client{
		APIBase:    srv.URL,
		HTTPClient: srv.Client(),
	}
	key, err := cli.CreateAuthKey(context.Background(), Config{
		ClientID:     "cid-1",
		ClientSecret: "tskey-client-secret",
		Tags:         "colab",
		Ephemeral:    true,
	}, "test")
	if err != nil {
		t.Fatalf("CreateAuthKey: %v", err)
	}
	if !sawTokenReq || !sawKeyReq || key != "tskey-auth-ephemeral-999" {
		t.Fatalf("unexpected result: token=%v keyReq=%v key=%q", sawTokenReq, sawKeyReq, key)
	}
	caps := keyBody["capabilities"].(map[string]any)["devices"].(map[string]any)["create"].(map[string]any)
	tags := caps["tags"].([]any)
	if len(tags) != 1 || tags[0] != "tag:colab" || caps["ephemeral"] != true || caps["preauthorized"] != true {
		t.Fatalf("unexpected key capabilities: %+v", caps)
	}
}

func TestParseSetupOutput(t *testing.T) {
	out := "some install log\n__COLAB_TS_STATUS__={\"ip\":\"100.88.12.34\",\"hostname\":\"colab-t4\",\"dnsName\":\"colab-t4.tail123.ts.net\",\"state\":\"Running\"}\n"
	info, err := ParseSetupOutput(out)
	if err != nil {
		t.Fatalf("ParseSetupOutput: %v", err)
	}
	if info.IP != "100.88.12.34" || info.DNSName != "colab-t4.tail123.ts.net" {
		t.Fatalf("unexpected node info: %+v", info)
	}
}

func TestBuildSetupCommandUsesStdinSafely(t *testing.T) {
	cmd := BuildSetupCommand("colab-t4-test", true)
	if !strings.HasPrefix(cmd, "bash -c '") || !strings.HasSuffix(cmd, "' -- 'colab-t4-test'") {
		t.Fatalf("unexpected bash wrapper: %q", cmd)
	}
	if !strings.Contains(cmd, "IFS= read -r TS_AUTHKEY") {
		t.Fatalf("expected authkey to be read from stdin")
	}
	if !strings.Contains(cmd, "--tun=userspace-networking") || !strings.Contains(cmd, " --ssh") {
		t.Fatalf("expected userspace-networking and --ssh flags")
	}
	// Ensure script body itself contains no unescaped single quotes.
	inner := strings.TrimPrefix(cmd, "bash -c '")
	inner = strings.TrimSuffix(inner, "' -- 'colab-t4-test'")
	if strings.Contains(inner, "'") {
		t.Fatalf("script body must not contain single quotes: %q", inner)
	}
}
