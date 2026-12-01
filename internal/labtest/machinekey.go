package labtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/crypto/ssh"

	"github.com/omacom/omarchy-maclab/internal/sshsig"
)

const maxMachineKeyBytes = 16 << 10

// EnsureHomeMachineKey reads or creates the Machine key under home/.local/state
// (ignoring XDG_STATE_HOME), matching the exact location lab-agent uses when
// running `lab test` and `lab sign-in` for the desktop user.
func EnsureHomeMachineKey(home string) (path string, key ed25519.PrivateKey, pub string, err error) {
	return EnsureMachineKey(func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	})
}

// EnsureMachineKey reads the desktop user's Machine key (omarchy-m-test's if
// present, else lab's own), generating an OpenSSH ed25519 key at lab's path
// if neither exists yet. It rejects symlinks and non-owned files, bounds reads,
// and publishes new keys without overwriting a concurrent creator.
func EnsureMachineKey(getenv func(string) string) (path string, key ed25519.PrivateKey, pub string, err error) {
	path = MachineKey(getenv)
	if path == "" {
		return "", nil, "", errors.New("no home or state folder to keep this Mac's Machine key in (HOME is unset)")
	}
	if key, pub, ok, err := readExistingMachineKey(path); err != nil {
		return "", nil, "", err
	} else if ok {
		ensurePublicKeyFile(path, pub)
		return path, key, pub, nil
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
	if st, err := os.Lstat(dir); err != nil {
		return "", nil, "", fmt.Errorf("stat %s: %w", dir, err)
	} else if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return "", nil, "", fmt.Errorf("%s is not a real directory", dir)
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
	// Atomic no-overwrite publish via hard link: if a concurrent creator won,
	// drop our temp key and read the winner so both share one key.
	linkErr := os.Link(tmpName, path)
	_ = os.Remove(tmpName)
	if linkErr != nil {
		if errors.Is(linkErr, os.ErrExist) {
			winner, wPub, ok, rerr := readExistingMachineKey(path)
			if rerr != nil {
				return "", nil, "", rerr
			}
			if ok {
				ensurePublicKeyFile(path, wPub)
				return path, winner, wPub, nil
			}
		}
		return "", nil, "", fmt.Errorf("publishing Machine key %s: %w", path, linkErr)
	}
	pub = sshsig.PublicKey(pubRaw)
	ensurePublicKeyFile(path, pub)
	return path, priv, pub, nil
}

func readExistingMachineKey(path string) (ed25519.PrivateKey, string, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("reading Machine key %s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", false, fmt.Errorf("stat Machine key %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return nil, "", false, fmt.Errorf("Machine key %s is not a regular file", path)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Geteuid() {
		return nil, "", false, fmt.Errorf("Machine key %s is not owned by the current user", path)
	}
	if st.Size() > maxMachineKeyBytes {
		return nil, "", false, fmt.Errorf("Machine key %s is larger than %d bytes", path, maxMachineKeyBytes)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxMachineKeyBytes+1))
	if err != nil {
		return nil, "", false, fmt.Errorf("reading Machine key %s: %w", path, err)
	}
	if len(b) > maxMachineKeyBytes {
		return nil, "", false, fmt.Errorf("Machine key %s is larger than %d bytes", path, maxMachineKeyBytes)
	}
	key, err := parseEd25519PrivateKey(b)
	if err != nil {
		return nil, "", false, fmt.Errorf("Machine key %s: %w", path, err)
	}
	pub := sshsig.PublicKey(key.Public().(ed25519.PublicKey))
	return key, pub, true, nil
}

func ensurePublicKeyFile(path, pub string) {
	pubPath := path + ".pub"
	want := pub + "\n"
	if cur, err := os.ReadFile(pubPath); err == nil && string(cur) == want {
		return
	}
	dir := filepath.Dir(pubPath)
	tmp, err := os.CreateTemp(dir, ".machine-key-pub-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if _, err := tmp.WriteString(want); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, pubPath); err != nil {
		os.Remove(tmpName)
	}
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
