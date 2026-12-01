package labtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"

	"github.com/omacom/omarchy-maclab/internal/sshsig"
)

// EnsureMachineKey reads the desktop user's Machine key (omarchy-m-test's if
// present, else lab's own), generating an OpenSSH ed25519 key at lab's path
// if neither exists yet. It returns the key path, private key, and public key
// ("ssh-ed25519 <base64>").
func EnsureMachineKey(getenv func(string) string) (path string, key ed25519.PrivateKey, pub string, err error) {
	path = MachineKey(getenv)
	if path == "" {
		return "", nil, "", errors.New("no home or state folder to keep this Mac's Machine key in (HOME is unset)")
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		key, err = parseEd25519PrivateKey(b)
		if err != nil {
			return "", nil, "", fmt.Errorf("Machine key %s: %w", path, err)
		}
		pub = sshsig.PublicKey(key.Public().(ed25519.PublicKey))
		ensurePublicKeyFile(path, pub)
		return path, key, pub, nil
	case !errors.Is(err, os.ErrNotExist):
		return "", nil, "", fmt.Errorf("reading Machine key %s: %w", path, err)
	}
	pubRaw, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, "", fmt.Errorf("generating Machine key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", nil, "", fmt.Errorf("encoding Machine key: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, "", fmt.Errorf("creating %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", nil, "", fmt.Errorf("chmod %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".machine-key-*")
	if err != nil {
		return "", nil, "", fmt.Errorf("writing Machine key: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", nil, "", err
	}
	if _, err := tmp.Write(pem.EncodeToMemory(block)); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", nil, "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", nil, "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return "", nil, "", err
	}
	pub = sshsig.PublicKey(pubRaw)
	ensurePublicKeyFile(path, pub)
	return path, priv, pub, nil
}

func ensurePublicKeyFile(path, pub string) {
	pubPath := path + ".pub"
	if _, err := os.Stat(pubPath); err == nil {
		return
	}
	_ = os.WriteFile(pubPath, []byte(pub+"\n"), 0o644)
}

func parseEd25519PrivateKey(b []byte) (ed25519.PrivateKey, error) {
	raw, err := ssh.ParseRawPrivateKey(b)
	var missing *ssh.PassphraseMissingError
	switch {
	case errors.As(err, &missing):
		return nil, errors.New("it has a passphrase, so lab cannot sign with it")
	case err != nil:
		return nil, errors.New("not an OpenSSH private key")
	}
	switch k := raw.(type) {
	case *ed25519.PrivateKey:
		return *k, nil
	case ed25519.PrivateKey:
		return k, nil
	}
	return nil, errors.New("not an ed25519 key")
}
