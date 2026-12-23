package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Microck/galleton/client"

	"github.com/Microck/wallapop-cli/internal/config"
	"github.com/Microck/wallapop-cli/internal/filelock"
)

// Up to v0.6.1 the CLI ran its own Galleton in a private directory. This file
// moves those sessions to the shared one. Delete it, and its uses in
// galleton.go and auth_service.go, once users of v0.6.1 and older have upgraded.

// oldWindowsMarker is the file in the private directory that says the Windows
// logon task exists.
const oldWindowsMarker = "startup-installed"

func (a *App) oldPath() string {
	dir, err := filepath.Abs(filepath.Join(filepath.Dir(a.Paths.CredentialsFile), "galleton"))
	if err != nil || os.Getenv(galletonDirEnv) != "" {
		return ""
	}
	return dir
}

// oldSessionDir is the private directory, or "" when it holds no sessions.
func (a *App) oldSessionDir() string {
	dir := a.oldPath()
	// An unreadable directory counts as holding some; see hasGalleton.
	if _, err := os.Stat(filepath.Join(dir, "master.key")); dir == "" || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return dir
}

// oldService returns the old renewal service's name and the file that exists
// while it is installed, or "" when it is not.
func (a *App) oldService() (name, file string) {
	dir := a.oldPath()
	if dir == "" {
		return "", ""
	}
	sum := sha256.Sum256([]byte(dir))
	name = fmt.Sprintf("wallapop-session-%x", sum[:8])
	switch runtime.GOOS {
	case "darwin":
		file = filepath.Join(config.UserHome(), "Library", "LaunchAgents", "dev.micr."+name+".plist")
	case "windows":
		file = filepath.Join(dir, oldWindowsMarker)
	default:
		file = filepath.Join(config.UserHome(), ".config", "systemd", "user", name+".service")
	}
	if _, err := os.Stat(file); err != nil {
		return name, ""
	}
	return name, file
}

// keepsOldProxy reports whether this command's proxy setting is certainly the
// one the old sessions used. The old CLI never saved the proxy itself:
// adapters.json tells whether there was one, endpoint.json has a keyed hash of
// it while the daemon runs, and the service file may pin one.
func (a *App) keepsOldProxy(dir string) bool {
	adapter, err := os.ReadFile(filepath.Join(dir, "adapters.json"))
	if err != nil {
		return false
	}
	var endpoint struct {
		Proxy string `json:"proxy"`
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "endpoint.json")); err == nil && json.Unmarshal(raw, &endpoint) != nil {
		return false
	}
	if a.proxy == "" {
		var service []byte
		if _, file := a.oldService(); file != "" {
			if service, err = os.ReadFile(file); err != nil {
				return false
			}
		}
		return endpoint.Proxy == "" && !bytes.Contains(adapter, []byte("proxy_env")) && !bytes.Contains(service, []byte(proxyEnv))
	}
	token, err := os.ReadFile(filepath.Join(dir, "api.token"))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, bytes.TrimSpace(token))
	mac.Write([]byte(a.proxy))
	return endpoint.Proxy == hex.EncodeToString(mac.Sum(nil))
}

// moveOldService replaces the old renewal service with the shared one. The old
// one goes last, so that after a failure the next command tries again.
func (a *App) moveOldService(ctx context.Context) {
	if _, file := a.oldService(); file == "" {
		return
	}
	err := a.galletonService(ctx, "install")
	if err == nil {
		err = a.removeOldService(ctx)
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, "wallapop: background renewal could not be moved to the shared service: %v. The next command tries again; `wallapop auth service disable` turns it off\n", err)
	}
}

func (a *App) removeOldService(ctx context.Context) error {
	name, file := a.oldService()
	if file == "" {
		return nil
	}
	remove := []string{"systemctl", "--user", "disable", "--now", name + ".service"}
	switch runtime.GOOS {
	case "darwin":
		remove = []string{"launchctl", "unload", file}
	case "windows":
		remove = []string{"schtasks", "/Delete", "/TN", name, "/F"}
	}
	if out, err := exec.CommandContext(ctx, remove[0], remove[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("could not stop the old service %s: %w %s", name, err, strings.TrimSpace(string(out)))
	}
	return os.Remove(file)
}

// moveOldSessions stops the old daemon and moves its sessions and pauses. What
// cannot move stays where it is, and the next command tries again.
func (a *App) moveOldSessions(ctx context.Context) error {
	dir := a.oldSessionDir()
	if dir == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	moved, err := a.sessionClient.Adopt(ctx, dir)
	for isCode(err, "vault_in_use") {
		// The old daemon still runs. It finishes a renewal before it stops.
		var endpoint struct {
			URL string `json:"url"`
		}
		if raw, err := os.ReadFile(filepath.Join(dir, "endpoint.json")); err == nil && json.Unmarshal(raw, &endpoint) == nil {
			if old, err := client.FromDir(endpoint.URL, dir); err == nil {
				_ = old.Shutdown(ctx)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
		moved, err = a.sessionClient.Adopt(ctx, dir)
	}
	if isCode(err, "not_found") {
		return nil // Another command moved them meanwhile.
	}
	if err == nil && len(moved.Kept) > 0 {
		err = fmt.Errorf("%d of them did not fit (%s: %s)", len(moved.Kept), moved.Kept[0].ID, moved.Kept[0].Reason)
	}
	if err != nil {
		return fmt.Errorf("could not move the saved sessions from %s: %w. They stay there and the next command tries again. If you log in again instead, delete that directory", dir, err)
	}
	// The old host process ends just after its daemon. Windows cannot delete
	// the files it still has open.
	if host, err := filelock.Acquire(ctx, filepath.Join(dir, "host.lock")); err == nil {
		_ = filelock.Release(host)
	}
	files, err := os.ReadDir(dir)
	for _, f := range files {
		if f.Name() != oldWindowsMarker { // moveOldService still needs it.
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, f.Name())))
		}
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, "wallapop: the saved sessions were moved, but their old directory could not be deleted: %v\n", err)
	}
	_ = os.Remove(dir) // Fails while the marker is in it.
	return nil
}

func isCode(err error, code string) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Code == code
}
