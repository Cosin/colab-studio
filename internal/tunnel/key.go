package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/crypto/ssh"
)

// KeyPair holds the Ed25519 SSH key used for Colab /colab/ssh authentication.
// Note: Colab rejects ssh-rsa keys; Ed25519 is always accepted.
type KeyPair struct {
	PrivateKeyPath string
	PublicKeyPath  string
	PublicKeyLine  string
	Signer         ssh.Signer
}

// EnsureEd25519Key loads or generates a dedicated Ed25519 key pair in configDir.
func EnsureEd25519Key(configDir string) (*KeyPair, error) {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create ssh key dir: %w", err)
	}
	privPath := filepath.Join(configDir, "id_ed25519")
	pubPath := privPath + ".pub"

	if privBytes, err := os.ReadFile(privPath); err == nil {
		signer, err := ssh.ParsePrivateKey(privBytes)
		if err == nil && signer.PublicKey().Type() == ssh.KeyAlgoED25519 {
			lockPrivateKeyPermissions(privPath)
			pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
			if _, statErr := os.Stat(pubPath); statErr != nil {
				_ = os.WriteFile(pubPath, []byte(pubLine+"\n"), 0o644)
			}
			return &KeyPair{
				PrivateKeyPath: privPath,
				PublicKeyPath:  pubPath,
				PublicKeyLine:  pubLine,
				Signer:         signer,
			}, nil
		}
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}

	pemBlock, err := ssh.MarshalPrivateKey(priv, "colab-gui")
	if err != nil {
		return nil, fmt.Errorf("marshal ed25519 private key: %w", err)
	}
	privBytes := pem.EncodeToMemory(pemBlock)
	if err := os.WriteFile(privPath, privBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write private key: %w", err)
	}
	lockPrivateKeyPermissions(privPath)

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("create ssh public key: %w", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " colab-gui"
	if err := os.WriteFile(pubPath, []byte(pubLine+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("write public key: %w", err)
	}

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, fmt.Errorf("create ssh signer: %w", err)
	}

	return &KeyPair{
		PrivateKeyPath: privPath,
		PublicKeyPath:  pubPath,
		PublicKeyLine:  pubLine,
		Signer:         signer,
	}, nil
}

// lockPrivateKeyPermissions restricts the private key to the current user so Windows
// OpenSSH does not reject it with "UNPROTECTED PRIVATE KEY FILE".
func lockPrivateKeyPermissions(path string) {
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
		return
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		return
	}
	_ = exec.Command("icacls", path, "/inheritance:r", "/grant:r", user+":(F)").Run()
}
