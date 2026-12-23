package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Microck/galleton/client"

	"github.com/Microck/wallapop-cli/internal/wallapop"
)

func TestManagedIDsAndErrorClassification(t *testing.T) {
	a := &App{}
	a.Paths.CredentialsFile = filepath.Join(t.TempDir(), "credentials.toml")
	id := a.managedProfileID("name / Ω")
	if id != a.managedProfileID("name / Ω") || id == a.managedProfileID("other") || len(id) > 64 {
		t.Fatal("unstable or colliding profile IDs")
	}
	a.Paths.CredentialsFile = filepath.Join(t.TempDir(), "credentials.toml")
	if id == a.managedProfileID("name / Ω") {
		t.Fatal("distinct CLI homes collided")
	}
	ctx, cancel := context.WithCancel(context.Background())
	for _, code := range []string{"renewal_uncertain", "reauth_required", "revision_conflict", "configuration_error", "protocol_error"} {
		err := managedError(ctx, &client.Error{Status: 409, Code: code})
		var apiErr *wallapop.Error
		if !errors.As(err, &apiErr) || apiErr.Kind != wallapop.KindAuth || apiErr.Retryable {
			t.Fatalf("unsafe replay classification: %v", err)
		}
	}
	// Temporary refusals keep the session: they are blocks or waits with
	// Galleton's own deadline, never a reason to log in again.
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for code, kind := range map[string]wallapop.Kind{"provider_paused": wallapop.KindBlocked, "upstream_blocked": wallapop.KindBlocked, "retry_later": wallapop.KindNetwork} {
		err := managedError(ctx, &client.Error{Status: 503, Code: code, RetryAt: at.Format(time.RFC3339)})
		var apiErr *wallapop.Error
		if !errors.As(err, &apiErr) || apiErr.Kind != kind || !strings.Contains(apiErr.Msg, at.Local().Format(time.RFC3339)) {
			t.Fatalf("%s: %v", code, err)
		}
	}
	cancel()
	if !errors.Is(managedError(ctx, errors.New("daemon is unavailable")), context.Canceled) {
		t.Fatal("lost cancellation")
	}
}

func TestOldServiceProxyIsNotDropped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv(galletonDirEnv, "")
	a := &App{}
	a.Paths.CredentialsFile = filepath.Join(t.TempDir(), "credentials.toml")
	dir := a.oldPath()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if a.keepsOldProxy(dir) {
		t.Fatal("no adapter, so the old setting is unknown")
	}
	if err := os.WriteFile(filepath.Join(dir, "adapters.json"), []byte(`{"providers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.keepsOldProxy(dir) {
		t.Fatal("a direct session stays direct")
	}
	a.proxy = "http://127.0.0.1:1"
	if a.keepsOldProxy(dir) {
		t.Fatal("a direct session moved to a proxy")
	}
	a.proxy = ""
	if runtime.GOOS == "windows" {
		return // The Windows task never carried a proxy.
	}
	name, _ := a.oldService()
	unit := filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user", name+".service")
	if runtime.GOOS == "darwin" {
		unit = filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", "dev.micr."+name+".plist")
	}
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte(`Environment="WALLAPOP_PROXY=http://127.0.0.1:1"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a.keepsOldProxy(dir) {
		t.Fatal("the proxy pinned in the old service was ignored")
	}
}
