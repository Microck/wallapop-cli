package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Microck/galleton/client"

	"github.com/Microck/wallapop-cli/internal/config"
	"github.com/Microck/wallapop-cli/internal/fakewallapop"
	"github.com/Microck/wallapop-cli/internal/filelock"
)

// The tests run the real Galleton, built from the module version in go.mod and
// installed where the CLI looks for it, so nothing is downloaded.
var testBin string

func TestMain(m *testing.M) {
	os.Exit(func() int {
		// The tests change HOME, where Go would then put its caches. The module
		// cache is read-only, so the temporary home could not be deleted.
		for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE"} {
			out, err := exec.Command("go", "env", key).Output()
			if err != nil {
				panic(err)
			}
			os.Setenv(key, strings.TrimSpace(string(out)))
		}
		var err error
		if testBin, err = os.MkdirTemp("", "wallapop-test-"); err != nil {
			panic(err)
		}
		defer os.RemoveAll(testBin)
		if out, err := exec.Command("go", "build", "-o", galletonIn(testBin), "github.com/Microck/galleton/cmd/galleton").CombinedOutput(); err != nil {
			panic(fmt.Sprintf("build galleton: %v\n%s", err, out))
		}
		// The CLI and Galleton both have to trust the fake Wallapop: its
		// session cookie is a __Secure- one, which only exists over TLS. All
		// httptest servers share one certificate. Go reads this on Linux only.
		tls := httptest.NewTLSServer(nil)
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw})
		tls.Close()
		file := filepath.Join(testBin, "cert.pem")
		if err := os.WriteFile(file, cert, 0o600); err != nil {
			panic(err)
		}
		os.Setenv("SSL_CERT_FILE", file)
		os.Setenv("SSL_CERT_DIR", testBin)
		return m.Run()
	}())
}

func galletonIn(dir string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, "galleton.exe")
	}
	return filepath.Join(dir, "galleton")
}

// installGalleton puts Galleton in the test user's shared directory and stops
// the daemon that the test started, if any.
func (h *harness) installGalleton() {
	h.t.Helper()
	h.galleton = filepath.Join(h.home, "config", "galleton")
	bin := filepath.Join(h.galleton, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		h.t.Fatal(err)
	}
	raw, err := os.ReadFile(galletonIn(testBin))
	if err == nil {
		err = os.WriteFile(galletonIn(bin), raw, 0o700)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { stopGalleton(h.t, h.galleton) })
}

func stopGalleton(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "daemon.lock")); err != nil {
		return // It never ran.
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, galletonIn(testBin), "shutdown", "--dir", dir).Run()
	lock, err := filelock.Acquire(ctx, filepath.Join(dir, "daemon.lock"))
	if err != nil {
		t.Errorf("the test's Galleton in %s did not stop: %v", dir, err)
		return
	}
	filelock.Release(lock)
}

// daemon connects to the running Galleton to check what it holds.
func (h *harness) daemon() *client.Client {
	h.t.Helper()
	return connectTo(h.t, h.galleton)
}

func connectTo(t *testing.T, dir string) *client.Client {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "endpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ep struct{ URL string }
	if err := json.Unmarshal(raw, &ep); err != nil {
		t.Fatal(err)
	}
	c, err := client.FromDir(ep.URL, dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (h *harness) sessions() []client.Metadata {
	h.t.Helper()
	list, err := h.daemon().List(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return list
}

func managedCredentials(t *testing.T, h *harness) config.Credentials {
	t.Helper()
	creds, err := config.LoadCredentials(h.credentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	return creds
}

func (h *harness) mints() int { return len(h.fake.RequestsTo("/api/auth/session")) }

func TestLoginStoresOnlyAReferenceAndReusesTheSession(t *testing.T) {
	h := newHarness(t)
	h.login()
	s := managedCredentials(t, h).Profiles["default"]
	if !strings.HasPrefix(s.GalletonID, "wallapop-") || s.SessionCookie != "" {
		t.Fatalf("expected managed metadata without a cookie: %+v", s)
	}
	raw, err := os.ReadFile(h.credentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{fakewallapop.ValidCookie, fakewallapop.RotatedCookie, "access-token", "session_cookie"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("credential file contains %q", secret)
		}
	}
	r := h.must("", "auth", "status", "--check", "--debug")
	if !strings.Contains(r.stdout, `"source": "galleton"`) || !strings.Contains(r.stdout, `"session_valid": true`) || strings.Contains(r.stdout, "session_expires") {
		t.Fatalf("unexpected managed status: %s", r.stdout)
	}
	if strings.Contains(r.stderr, "access-token") {
		t.Fatalf("secret in debug output: %s", r.stderr)
	}
	if h.mints() != 1 {
		t.Fatalf("%d renewals, want the login's one", h.mints())
	}
}

func TestPlainCookieMigratesOnceAndSurvivesAFailedSave(t *testing.T) {
	h := newHarness(t)
	if err := config.SaveCredentials(h.credentialsPath(), config.Credentials{Profiles: map[string]config.Session{
		"default": {SessionCookie: fakewallapop.ValidCookie, Name: "Test User", UserHash: fakewallapop.UserHash},
	}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(h.credentialsPath())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if probe := filepath.Join(dir, "probe"); os.WriteFile(probe, nil, 0o600) == nil {
		t.Skip("this user can write to a read-only directory")
	}
	if r := h.run("", "me", "show"); r.code == 0 || !strings.Contains(r.stderr, "migration could not be saved") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.must("", "me", "show")
	h.must("", "me", "show")
	if s := managedCredentials(t, h).Profiles["default"]; s.GalletonID == "" || s.SessionCookie != "" {
		t.Fatal("legacy profile not migrated")
	}
	if len(h.sessions()) != 1 || h.mints() != 1 {
		t.Fatalf("imported more than once: %d sessions, %d renewals", len(h.sessions()), h.mints())
	}
}

func TestReconnectAndProfileIsolation(t *testing.T) {
	h := newHarness(t)
	h.login()
	first := managedCredentials(t, h).Profiles["default"].GalletonID
	h.login() // an explicit login replaces the session
	h.must("", "auth", "login", "--cookies", h.cookieFile(), "--profile", "work / Ω")
	second := managedCredentials(t, h).Profiles["work / Ω"].GalletonID
	if first == second || len(h.sessions()) != 2 {
		t.Fatalf("profiles must have their own sessions: %s %s %+v", first, second, h.sessions())
	}
	if h.mints() != 3 {
		t.Fatalf("%d renewals, want one per login", h.mints())
	}
}

func TestMissingSessionRequiresLogin(t *testing.T) {
	h := newHarness(t)
	h.login()
	if err := h.daemon().Forget(context.Background(), managedCredentials(t, h).Profiles["default"].GalletonID); err != nil {
		t.Fatal(err)
	}
	if r := h.run("", "auth", "refresh"); r.code != 3 || !strings.Contains(r.stderr, "auth login") {
		t.Fatalf("missing managed session: %+v", r)
	}
	if len(h.sessions()) != 0 {
		t.Fatal("missing managed session was silently recreated")
	}
}

func TestLogoutAndRemovalForgetTheSession(t *testing.T) {
	for _, args := range [][]string{{"auth", "logout"}, {"profile", "remove", "default", "--yes"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			h := newHarness(t)
			h.login()
			h.must("", args...)
			if _, ok := managedCredentials(t, h).Profiles["default"]; ok {
				t.Fatal("local profile was not removed")
			}
			if len(h.sessions()) != 0 {
				t.Fatal("Galleton kept a logged-out session")
			}
		})
	}
}

// Commands that need no session, or only ask whether there is one, must not
// download Galleton. The temporary directory of a download would show up here.
func TestNothingInstallsGalletonWithoutALogin(t *testing.T) {
	h := newHarness(t)
	if err := os.RemoveAll(h.galleton); err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	if err := os.Chmod(temp, 0o500); err != nil { // makes a download fail before it starts
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--help"}, {"--version"}, {"auth", "status"}, {"auth", "status", "--check"}, {"auth", "logout"},
		{"auth", "service", "status"}, {"auth", "service", "disable"}, {"config", "set", "proxy", "http://127.0.0.1:1"}, {"config", "set", "proxy", ""},
	} {
		h.must("", args...)
	}
	// A session that Galleton cannot have any more, for example after its
	// directory was deleted.
	if err := config.SaveCredentials(h.credentialsPath(), config.Credentials{Profiles: map[string]config.Session{"default": {GalletonID: "wallapop-gone"}}}); err != nil {
		t.Fatal(err)
	}
	if r := h.must("", "auth", "status", "--check"); !strings.Contains(r.stdout, `"session_valid": false`) {
		t.Fatal(r.stdout)
	}
	if r := h.run("", "me", "show"); r.code != 3 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	h.must("", "auth", "logout")
	if _, err := os.Stat(h.galleton); !os.IsNotExist(err) {
		t.Fatal("Galleton was set up")
	}
}

func TestEnvironmentSessionStaysOutOfGalleton(t *testing.T) {
	h := newHarness(t)
	t.Setenv("WALLAPOP_SESSION_TOKEN", fakewallapop.ValidCookie)
	h.must("", "auth", "refresh")
	if _, err := os.Stat(filepath.Join(h.galleton, "api.token")); !os.IsNotExist(err) {
		t.Fatal("the environment session started Galleton")
	}
	if _, err := os.Stat(h.credentialsPath()); !os.IsNotExist(err) {
		t.Fatal("environment override was persisted locally")
	}
}

// The state that wallapop-cli v0.6.1 left behind: Galleton v0.1.1 running in
// the private directory, with a session, a pause and the old renewal service.
func TestOldSessionMovesToTheSharedGalleton(t *testing.T) {
	h := newHarness(t)
	systemctl := fakeSystemctl(t, h, false)
	old := filepath.Join(filepath.Dir(h.credentialsPath()), "galleton")
	stopped := startOldGalleton(t, h, old, "")
	ctx := context.Background()
	c := connectTo(t, old)
	h.connectOld(c)
	const id = oldID
	if _, err := c.Headers(ctx, id, h.fake.URL); err != nil {
		t.Fatal(err)
	}
	pause, err := c.Pause(ctx, "wallapop", 600)
	if err != nil {
		t.Fatal(err)
	}
	unit := h.oldUnit(old)

	r := h.must("", "me", "show")
	if r.stderr != "" {
		t.Fatalf("the move should be silent: %s", r.stderr)
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the old daemon still runs")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("the old directory was not deleted")
	}
	if got := h.sessions(); len(got) != 1 || got[0].ID != id || h.mints() != 1 {
		t.Fatalf("sessions %+v, %d renewals", got, h.mints())
	}
	providers, err := h.daemon().Providers(ctx)
	if err != nil || len(providers) != 1 || providers[0].PausedUntil == nil || !providers[0].PausedUntil.Equal(*pause.PausedUntil) {
		t.Fatalf("pause lost: %+v %v", providers, err)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("the old service file is still there")
	}
	if calls := systemctl(); !strings.Contains(calls, "--user disable --now "+filepath.Base(unit)) || !strings.Contains(calls, "--user enable galleton.service") {
		t.Fatalf("the service was not replaced:\n%s", calls)
	}
	// The moved session still renews.
	if _, err := h.daemon().Resume(ctx, "wallapop"); err != nil {
		t.Fatal(err)
	}
	h.must("", "auth", "refresh")
}

func TestOldSessionThatCannotMoveStaysAndIsReported(t *testing.T) {
	h := newHarness(t)
	old := filepath.Join(filepath.Dir(h.credentialsPath()), "galleton")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "master.key"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := h.must("", "auth", "login", "--cookies", h.cookieFile()); !strings.Contains(r.stderr, "could not move the saved sessions from "+old) {
		t.Fatalf("stderr: %s", r.stderr)
	}
	if _, err := os.Stat(filepath.Join(old, "master.key")); err != nil {
		t.Fatal("deleted sessions that did not move")
	}
}

const oldID = "wallapop-old-session"

// connectOld saves a session in the old daemon and its reference in the CLI.
func (h *harness) connectOld(c *client.Client) {
	h.t.Helper()
	if _, err := c.Connect(context.Background(), oldID, client.Credentials{Provider: "wallapop", CookieOrigin: h.fake.URL, CookieHeader: "__Secure-next-auth.session-token=" + fakewallapop.ValidCookie}); err != nil {
		h.t.Fatal(err)
	}
	if err := config.SaveCredentials(h.credentialsPath(), config.Credentials{Profiles: map[string]config.Session{"default": {GalletonID: oldID, UserHash: fakewallapop.UserHash}}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) oldDir() string {
	return filepath.Join(filepath.Dir(h.credentialsPath()), "galleton")
}

func (h *harness) sharedStarted() bool {
	_, err := os.Stat(filepath.Join(h.galleton, "api.token"))
	return err == nil
}

// An upgrade must not send an account through another address than before,
// unless the user asks for it.
func TestOldSessionKeepsItsProxy(t *testing.T) {
	h := newHarness(t)
	proxy, proxied := connectProxy(t)
	other, _ := connectProxy(t)
	startOldGalleton(t, h, h.oldDir(), proxy)
	h.connectOld(connectTo(t, h.oldDir()))
	for _, setting := range []string{"", other} {
		t.Setenv("WALLAPOP_PROXY", setting)
		r := h.run("", "me", "show")
		if r.code != 1 || !strings.Contains(r.stderr, "auth refresh") || h.sharedStarted() || len(h.fake.RequestsUnder("/")) != 0 {
			t.Fatalf("proxy %q: exit %d, requests %+v\n%s", setting, r.code, h.fake.RequestsUnder("/"), r.stderr)
		}
	}
	t.Setenv("WALLAPOP_PROXY", proxy)
	h.must("", "me", "show")
	if len(h.sessions()) != 1 || h.mints() != 1 {
		t.Fatalf("%d sessions, %d renewals", len(h.sessions()), h.mints())
	}
	for _, r := range h.fake.RequestsUnder("/") {
		if !proxied(r) {
			t.Fatalf("%s %s went direct", r.Method, r.Path)
		}
	}
}

// Once the old daemon has stopped, nothing says which proxy it used. The user
// confirms the current one with a refresh.
func TestOldSessionWithAnUnknownProxyNeedsARefresh(t *testing.T) {
	h := newHarness(t)
	proxy, proxied := connectProxy(t)
	stopped := startOldGalleton(t, h, h.oldDir(), proxy)
	h.connectOld(connectTo(t, h.oldDir()))
	stopGalleton(t, h.oldDir())
	<-stopped
	if err := os.Remove(filepath.Join(h.oldDir(), "endpoint.json")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WALLAPOP_PROXY", proxy)
	if r := h.run("", "me", "show"); r.code != 1 || h.sharedStarted() {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	h.must("", "auth", "refresh")
	h.must("", "me", "show")
	for _, r := range h.fake.RequestsUnder("/") {
		if !proxied(r) {
			t.Fatalf("%s %s went direct", r.Method, r.Path)
		}
	}
}

func TestOldServiceStaysUntilTheSharedOneIsInstalled(t *testing.T) {
	for _, next := range []string{"retry", "disable"} {
		t.Run(next, func(t *testing.T) {
			h := newHarness(t)
			fakeSystemctl(t, h, true)
			startOldGalleton(t, h, h.oldDir(), "")
			h.connectOld(connectTo(t, h.oldDir()))
			unit := h.oldUnit(h.oldDir())
			if r := h.must("", "me", "show"); !strings.Contains(r.stderr, "background renewal could not be moved") {
				t.Fatalf("stderr: %s", r.stderr)
			}
			if _, err := os.Stat(unit); err != nil {
				t.Fatal("nothing is left to retry the service move")
			}
			if len(h.sessions()) != 1 {
				t.Fatal("the session did not move")
			}
			fakeSystemctl(t, h, false)
			if next == "disable" {
				h.must("", "auth", "service", "disable")
			} else {
				h.must("", "me", "show")
			}
			if _, err := os.Stat(unit); !os.IsNotExist(err) {
				t.Fatal("the old service is still there")
			}
			if h.renewalOn() != (next == "retry") {
				t.Fatalf("shared service installed: %v", h.renewalOn())
			}
		})
	}
}

// Turning renewal off needs no working Galleton, only its program.
func TestServiceCanBeDisabledWhenGalletonCannotStart(t *testing.T) {
	h, _ := renewalHarness(t, false)
	h.login()
	h.must("", "auth", "service", "enable")
	stopGalleton(t, h.galleton)
	if err := os.WriteFile(filepath.Join(h.galleton, "master.key"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.must("", "auth", "service", "disable")
	if h.renewalOn() {
		t.Fatal("the service is still installed")
	}
}

// A Galleton that cannot be read may still hold the session, so logout must
// not report success.
func TestLogoutFailsWhenGalletonCannotBeRead(t *testing.T) {
	h := newHarness(t)
	h.login()
	if err := os.Chmod(h.galleton, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.galleton, 0o700) })
	if _, err := os.Stat(filepath.Join(h.galleton, "api.token")); err == nil {
		t.Skip("this user can read a directory without permissions")
	}
	if r := h.run("", "auth", "logout"); r.code == 0 {
		t.Fatalf("logged out: %s", r.stdout)
	}
	if managedCredentials(t, h).Profiles["default"].GalletonID == "" {
		t.Fatal("the reference to the session is gone")
	}
}

// A session that is still in the old directory must not outlive its logout.
func TestLogoutFailsWhileTheOldSessionCannotMove(t *testing.T) {
	h := newHarness(t)
	stopped := startOldGalleton(t, h, h.oldDir(), "")
	h.connectOld(connectTo(t, h.oldDir()))
	stopGalleton(t, h.oldDir())
	<-stopped
	keyFile := filepath.Join(h.oldDir(), "master.key")
	key, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"auth", "logout"}, {"profile", "remove", "default", "--yes"}} {
		if r := h.run("", args...); r.code == 0 || !strings.Contains(r.stderr, "nothing was removed") {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stderr)
		}
		if managedCredentials(t, h).Profiles["default"].GalletonID != oldID {
			t.Fatal("the reference is gone, but the session is not")
		}
	}
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	h.must("", "auth", "logout")
	if len(h.sessions()) != 0 {
		t.Fatal("the session survived the logout")
	}
	if _, err := os.Stat(h.oldDir()); !os.IsNotExist(err) {
		t.Fatal("the old directory was not deleted")
	}
}

// buildOldGalleton fetches the version that wallapop-cli v0.4.1 to v0.6.1 used.
var buildOldGalleton = sync.OnceValues(func() (string, error) {
	dir := filepath.Join(testBin, "old")
	cmd := exec.Command("go", "install", "github.com/Microck/galleton/cmd/galleton@v0.1.1")
	cmd.Env = append(os.Environ(), "GOBIN="+dir, "GOFLAGS=", "SSL_CERT_FILE=", "SSL_CERT_DIR=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%w\n%s", err, out)
	}
	return galletonIn(dir), err
})

// startOldGalleton runs the old daemon the way the old CLI did. The returned
// channel closes when it ends.
func startOldGalleton(t *testing.T, h *harness, dir, proxy string) <-chan struct{} {
	t.Helper()
	program, err := buildOldGalleton()
	if err != nil {
		t.Fatal(err)
	}
	// The oldest provider definition, sent to the fake Wallapop: if the current
	// one meant anything else, the session could not move.
	raw, err := os.ReadFile(filepath.Join("testdata", "adapter-v0.3.2.json"))
	if err != nil {
		t.Fatal(err)
	}
	adapter := strings.NewReplacer(`"https://es.wallapop.com", "https://api.wallapop.com"`, `"`+h.fake.URL+`"`, "https://es.wallapop.com", h.fake.URL).Replace(string(raw))
	if proxy != "" {
		adapter = strings.Replace(adapter, `"name"`, `"proxy_env": "WALLAPOP_PROXY", "name"`, 1)
	}
	if out, err := exec.Command(program, "init", "--dir", dir).CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	config := filepath.Join(dir, "adapters.json")
	if err := os.WriteFile(config, []byte(adapter), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(program, "serve", "--dir", dir, "--config", config, "--listen", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), "WALLAPOP_PROXY="+proxy)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := bufio.NewScanner(stderr)
	if !lines.Scan() {
		t.Fatal("the old daemon did not start")
	}
	address := strings.Fields(strings.TrimPrefix(lines.Text(), "Galleton listening on "))[0]
	published := map[string]string{"url": "http://" + address, "version": "v0.1.1"}
	if proxy != "" {
		token, err := os.ReadFile(filepath.Join(dir, "api.token"))
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, bytes.TrimSpace(token))
		mac.Write([]byte(proxy))
		published["proxy"] = hex.EncodeToString(mac.Sum(nil))
	}
	endpoint, _ := json.Marshal(published)
	if err := os.WriteFile(filepath.Join(dir, "endpoint.json"), endpoint, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for lines.Scan() {
		}
		_ = cmd.Wait()
		close(done)
	}()
	return done
}
