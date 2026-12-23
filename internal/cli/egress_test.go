package cli_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Microck/wallapop-cli/internal/fakewallapop"
)

// connectProxy is an HTTP CONNECT proxy that asks for a user and password. It
// returns its URL and whether a request the fake saw came through it.
func connectProxy(t *testing.T) (string, func(fakewallapop.Request) bool) {
	t.Helper()
	var tunnels sync.Map // local addresses of the connections to the fake
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := &http.Request{Header: http.Header{"Authorization": r.Header.Values("Proxy-Authorization")}}
		if user, pass, ok := auth.BasicAuth(); r.Method != http.MethodConnect || !ok || user != "alice" || pass != "pr0xy-secret" {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		tunnels.Store(upstream.LocalAddr().String(), true)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() {
			_, _ = io.Copy(upstream, buf)
			upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
		conn.Close()
	}))
	t.Cleanup(srv.Close)
	return "http://alice:pr0xy-secret@" + strings.TrimPrefix(srv.URL, "http://"), func(r fakewallapop.Request) bool {
		_, ok := tunnels.Load(r.Remote)
		return ok
	}
}

// closedAddr is a loopback address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func TestProxyCarriesAllWallapopTraffic(t *testing.T) {
	h := newHarness(t)
	proxy, proxied := connectProxy(t)
	t.Setenv("WALLAPOP_PROXY", proxy)
	h.fake.AddItem(bike("hashproxy001", 10))

	h.login()
	h.must("", "search", "bici", "--lat", "40", "--lng", "-3")
	h.must("", "auth", "refresh")
	if h.mints() != 2 {
		t.Fatalf("%d renewals", h.mints())
	}
	for _, r := range h.fake.RequestsUnder("/") {
		if !proxied(r) {
			t.Fatalf("%s %s went direct", r.Method, r.Path)
		}
	}
	if st := h.must("", "auth", "service", "status"); !strings.Contains(st.stdout, `"proxied": true`) {
		t.Fatal(st.stdout)
	}
	r := h.run("", "doctor")
	if !strings.Contains(r.stdout, "http://127.0.0.1:") || strings.Contains(r.stdout+r.stderr, "pr0xy-secret") || strings.Contains(r.stdout, "alice") {
		t.Fatalf("doctor must show the proxy without credentials:\n%s\n%s", r.stdout, r.stderr)
	}
}

// A saved session never moves to another proxy, or to none, because a command
// happened to run without the setting. The user switches it.
func TestSavedSessionKeepsItsProxyUntilTheUserSwitches(t *testing.T) {
	h := newHarness(t)
	h.login()
	proxy, proxied := connectProxy(t)
	t.Setenv("WALLAPOP_PROXY", proxy)
	if r := h.run("", "me", "show"); r.code == 0 || !strings.Contains(r.stderr, "auth refresh") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	h.must("", "auth", "refresh")
	all := h.fake.RequestsTo("/api/auth/session")
	if !proxied(all[len(all)-1]) {
		t.Fatal("the renewal after the switch went direct")
	}
	t.Setenv("WALLAPOP_PROXY", "")
	if r := h.run("", "me", "show"); r.code == 0 {
		t.Fatal("a command without the proxy setting used the proxied session")
	}
	// Setting the proxy in the config is such a switch too.
	h.must("", "config", "set", "proxy", "socks5h://"+closedAddr(t))
	if r := h.run("", "auth", "service", "status"); r.code != 0 || !strings.Contains(r.stdout, `"proxied": true`) {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	h.must("", "config", "set", "proxy", "")
	h.must("", "me", "show")
}

func TestUnreachableProxyFailsClosed(t *testing.T) {
	for _, scheme := range []string{"http", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			h := newHarness(t)
			t.Setenv("WALLAPOP_PROXY", scheme+"://bob:hunter22@"+closedAddr(t))
			r := h.run("", "search", "bici", "--lat", "40", "--lng", "-3")
			if r.code != 6 || !strings.Contains(r.stderr, "proxy") || strings.Contains(r.stderr, "hunter22") {
				t.Fatalf("exit %d\n%s", r.code, r.stderr)
			}
			if n := len(h.fake.RequestsUnder("/")); n != 0 {
				t.Fatalf("%d requests went direct", n)
			}
		})
	}
}

func TestInvalidProxyIsAUsageErrorAndConfigCanFixIt(t *testing.T) {
	h := newHarness(t)
	t.Setenv("WALLAPOP_PROXY", "ftp://127.0.0.1:21")
	if r := h.run("", "search", "bici", "--lat", "40", "--lng", "-3"); r.code != 2 || len(h.fake.RequestsUnder("/")) != 0 {
		t.Fatalf("invalid proxy: exit %d, %d requests\n%s", r.code, len(h.fake.RequestsUnder("/")), r.stderr)
	}
	h.must("", "config", "path")
	t.Setenv("WALLAPOP_PROXY", "")
	for _, bad := range []string{"socks5h://user:pw@127.0.0.1:1088", "gopher://x:70", "socks5h://127.0.0.1"} {
		if r := h.run("", "config", "set", "proxy", bad); r.code != 2 {
			t.Fatalf("config set proxy %s: exit %d", bad, r.code)
		}
	}
	h.must("", "config", "set", "proxy", "socks5h://"+closedAddr(t))
	if r := h.run("", "search", "bici", "--lat", "40", "--lng", "-3"); r.code != 6 || len(h.fake.RequestsUnder("/")) != 0 {
		t.Fatalf("config proxy unused: exit %d, %d direct requests\n%s", r.code, len(h.fake.RequestsUnder("/")), r.stderr)
	}
}

// A hand-edited config.toml with proxy credentials is refused like
// `config set` refuses it, and nothing is sent until it is fixed.
func TestConfigProxyWithCredentialsIsRefused(t *testing.T) {
	h := newHarness(t)
	t.Setenv("WALLAPOP_PROXY", "")
	path := filepath.Join(h.home, "config", "wallapop-cli", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("proxy = \"http://bob:hunter22@"+closedAddr(t)+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := h.run("", "search", "bici", "--lat", "40", "--lng", "-3")
	if r.code != 2 || !strings.Contains(r.stderr, "WALLAPOP_PROXY") || strings.Contains(r.stderr, "hunter22") || len(h.fake.RequestsUnder("/")) != 0 {
		t.Fatalf("exit %d, %d requests\n%s", r.code, len(h.fake.RequestsUnder("/")), r.stderr)
	}
	h.must("", "config", "set", "proxy", "socks5h://127.0.0.1:1080")
}

func TestBotBlockPausesSessionRenewals(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.BlockAPI = true
	r := h.run("", "me", "show")
	if r.code != 5 || !strings.Contains(r.stderr, "renewals are paused until") {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	mints := h.mints()
	// While paused nothing is renewed, also after a restart, and the CLI says why.
	stopGalleton(t, h.galleton)
	r = h.run("", "auth", "refresh")
	if r.code != 5 || !strings.Contains(r.stderr, "paused") || h.mints() != mints {
		t.Fatalf("refresh while paused: exit %d, %d renewals\n%s", r.code, h.mints()-mints, r.stderr)
	}
	var st struct {
		PausedUntil time.Time `json:"paused_until"`
	}
	decode(t, h.must("", "auth", "service", "status").stdout, &st)
	if left := time.Until(st.PausedUntil); left < 14*time.Minute || left > 15*time.Minute {
		t.Fatalf("paused for %s", left)
	}
	// A valid token still works.
	h.fake.BlockAPI = false
	h.must("", "me", "show")
}

// CloudFront's page during a renewal is a wait, not a dead session.
func TestBlockedRenewalKeepsTheSession(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.BlockMint = true
	if r := h.run("", "auth", "refresh"); r.code != 5 || strings.Contains(r.stderr, "auth login") {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	h.must("", "me", "show")
}

// A command that never used the session does not start Galleton just to
// pause it.
func TestBlockWithoutSessionDoesNotStartGalleton(t *testing.T) {
	h := newHarness(t)
	h.fake.BlockAPI = true
	if r := h.run("", "search", "bici", "--lat", "40", "--lng", "-3"); r.code != 5 {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(h.galleton, "api.token")); !os.IsNotExist(err) {
		t.Fatal("an anonymous block started Galleton")
	}
}

func TestLoginReadsBrowserCookieExports(t *testing.T) {
	const device = "d3c456c7-9f01-45ab-a986-634193eb77c0"
	session := "__Secure-next-auth.session-token"
	cases := map[string]string{
		"cookie-editor array": `[{"domain":".wallapop.com","hostOnly":false,"name":"device_id","path":"/","value":"` + device + `"},` +
			`{"domain":"es.wallapop.com","expirationDate":1999999999,"hostOnly":true,"httpOnly":true,"name":"` + session + `","path":"/","sameSite":"lax","secure":true,"value":"` + fakewallapop.ValidCookie + `"}]`,
		"cookie-editor wrapper": `{"url":"https://es.wallapop.com","cookies":[{"name":"` + session + `","value":"` + fakewallapop.ValidCookie + `","path":"/","secure":true}]}`,
		"editthiscookie":        `[{"domain":"es.wallapop.com","expirationDate":1999999999.5,"hostOnly":true,"httpOnly":true,"name":"` + session + `","path":"/","sameSite":"no_restriction","secure":true,"session":false,"storeId":"0","value":"` + fakewallapop.ValidCookie + `","id":1}]`,
		"devtools":              `[{"name":"` + session + `","value":"` + fakewallapop.ValidCookie + `","domain":"es.wallapop.com","path":"/","expires":-1,"httpOnly":true,"secure":true,"sameSite":"Lax"}]`,
		"header":                "Cookie: device_id=" + device + "; " + session + "=" + fakewallapop.ValidCookie,
		"bare value":            fakewallapop.ValidCookie + "\n",
		// A JSON entry without a domain could be any site's; the one scoped
		// to Wallapop wins even when listed first.
		"mixed json": `[{"name":"` + session + `","value":"` + fakewallapop.ValidCookie + `","domain":"es.wallapop.com","path":"/"},` +
			`{"name":"` + session + `","value":"someone-elses-session","path":"/"},{"name":"device_id","value":"not-wallapops","path":"/"}]`,
		// A whole-browser export: another NextAuth site's session cookie,
		// listed last, must not be picked up.
		"whole browser": "# Netscape HTTP Cookie File\n" +
			"#HttpOnly_es.wallapop.com\tFALSE\t/\tTRUE\t1999999999\t" + session + "\t" + fakewallapop.ValidCookie + "\n" +
			"#HttpOnly_app.example.com\tFALSE\t/\tTRUE\t1999999999\t" + session + "\tsomeone-elses-session\n" +
			".example.com\tTRUE\t/\tFALSE\t1999999999\tdevice_id\tnot-wallapops\n",
	}
	for name, export := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			path := filepath.Join(h.home, "export")
			if err := os.WriteFile(path, []byte(export), 0o600); err != nil {
				t.Fatal(err)
			}
			h.must("", "auth", "login", "--cookies", path)
			// The login succeeds only with Wallapop's own cookie.
			creds := managedCredentials(t, h)
			if got := creds.Profiles["default"].DeviceID; got == "not-wallapops" || (strings.Contains(export, device) && got != device) {
				t.Fatalf("device id %q", got)
			}
		})
	}
}

func TestLoginCookieFormatOverride(t *testing.T) {
	h := newHarness(t)
	r := h.run("", "auth", "login", "--cookies", h.cookieFile(), "--cookies-format", "json")
	if r.code != 2 || h.mints() != 0 {
		t.Fatalf("a Netscape file read as JSON: exit %d\n%s", r.code, r.stderr)
	}
	h.must("", "auth", "login", "--cookies", h.cookieFile(), "--cookies-format", "netscape")
	if r := h.run("", "auth", "login", "--cookies", h.cookieFile(), "--cookies-format", "yaml"); r.code != 2 {
		t.Fatalf("unknown format accepted: exit %d", r.code)
	}
}
