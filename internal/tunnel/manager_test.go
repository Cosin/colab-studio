package tunnel

import (
	"os"
	"strings"
	"testing"
)

func TestEnsureEd25519Key(t *testing.T) {
	dir := t.TempDir()
	k1, err := EnsureEd25519Key(dir)
	if err != nil {
		t.Fatalf("EnsureEd25519Key first call: %v", err)
	}
	if !strings.HasPrefix(k1.PublicKeyLine, "ssh-ed25519 ") {
		t.Fatalf("expected ssh-ed25519 pubkey, got %q", k1.PublicKeyLine)
	}
	if _, err := os.Stat(k1.PrivateKeyPath); err != nil {
		t.Fatalf("private key missing: %v", err)
	}

	// Reloading from disk should yield the exact same public key.
	k2, err := EnsureEd25519Key(dir)
	if err != nil {
		t.Fatalf("EnsureEd25519Key second call: %v", err)
	}
	if strings.Fields(k1.PublicKeyLine)[1] != strings.Fields(k2.PublicKeyLine)[1] {
		t.Fatalf("expected reloaded key to match original")
	}
}

func TestBuildSSHWebSocketURL(t *testing.T) {
	got, err := BuildSSHWebSocketURL("https://8080-m-s-xyz.prod.colab.dev", "tok123", "proxy")
	if err != nil {
		t.Fatalf("BuildSSHWebSocketURL: %v", err)
	}
	if !strings.HasPrefix(got, "wss://8080-m-s-xyz.prod.colab.dev/colab/ssh?") {
		t.Fatalf("unexpected prefix: %q", got)
	}
	if !strings.Contains(got, "colab-runtime-proxy-token=tok123") {
		t.Fatalf("missing token query: %q", got)
	}
	if !strings.Contains(got, "colab-client-agent=ssh-mode-proxy") {
		t.Fatalf("missing ssh mode query: %q", got)
	}
}
