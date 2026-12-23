package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Microck/wallapop-cli/internal/cli"
	"github.com/Microck/wallapop-cli/internal/fakewallapop"
)

// harness drives the CLI through its entrypoint against a fake Wallapop with
// an isolated XDG home. Every test goes through here; nothing reaches into
// package internals.
type harness struct {
	t        *testing.T
	fake     *fakewallapop.Server
	home     string
	galleton string // the shared Galleton directory of the test's user
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("only on Linux can the CLI and Galleton be told to trust the fake's certificate")
	}
	fake := fakewallapop.New()
	t.Cleanup(fake.Close)
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("HOME", home)
	// os.UserHomeDir reads USERPROFILE on Windows, and Claude Code and Codex
	// honor their own config-home variables ahead of it. Isolate all of them so
	// MCP installation tests never write to a developer's real configs.
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("WALLAPOP_PROFILE", "")
	t.Setenv("WALLAPOP_SESSION_TOKEN", "")
	t.Setenv("WALLAPOP_CONFIG", "")
	t.Setenv("WALLAPOP_GALLETON_DIR", "")
	t.Setenv("WALLAPOP_PROXY", "")
	t.Setenv("NO_COLOR", "")
	for k, v := range fake.Env() {
		t.Setenv(k, v)
	}
	h := &harness{t: t, fake: fake, home: home}
	h.installGalleton()
	return h
}

type result struct {
	code   int
	stdout string
	stderr string
}

func (h *harness) run(stdin string, args ...string) result {
	h.t.Helper()
	var out, errb bytes.Buffer
	code := cli.Execute("test", args, strings.NewReader(stdin), &out, &errb)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

func (h *harness) must(stdin string, args ...string) result {
	h.t.Helper()
	r := h.run(stdin, args...)
	if r.code != 0 {
		h.t.Fatalf("wallapop %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), r.code, r.stdout, r.stderr)
	}
	return r
}

// syncBuf is a writer the test can read while the command is still writing.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// runUntil runs a streaming command, holding stdin open until stdout contains
// want, then sending "/quit". Commands like `chat open` only produce their
// interesting output after several long-poll round trips, so a fixed stdin
// script races them.
func (h *harness) runUntil(want string, args ...string) result {
	h.t.Helper()
	pr, pw := io.Pipe()
	var out syncBuf
	var errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- cli.Execute("test", args, pr, &out, &errb) }()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(out.String(), want) {
		select {
		case code := <-done:
			return result{code: code, stdout: out.String(), stderr: errb.String()}
		case <-deadline:
			pw.Close()
			h.t.Fatalf("timed out waiting for %q\nstdout: %s\nstderr: %s", want, out.String(), errb.String())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	_, _ = pw.Write([]byte("/quit\n"))
	select {
	case code := <-done:
		pw.Close()
		return result{code: code, stdout: out.String(), stderr: errb.String()}
	case <-time.After(10 * time.Second):
		pw.Close()
		h.t.Fatal("command did not exit on /quit")
	}
	return result{}
}

func (h *harness) cookieFile() string {
	p := filepath.Join(h.home, "cookies.txt")
	content := "# Netscape HTTP Cookie File\n" +
		".wallapop.com\tTRUE\t/\tFALSE\t1820917831\tdevice_id\td3c456c7-9f01-45ab-a986-634193eb77c0\n" +
		"#HttpOnly_es.wallapop.com\tFALSE\t/\tTRUE\t1791974737\t__Secure-next-auth.session-token\t" + fakewallapop.ValidCookie + "\n" +
		"es.wallapop.com\tFALSE\t/\tFALSE\t1789382737\tuserConsentSent\ttrue\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) login() {
	h.t.Helper()
	h.must("", "auth", "login", "--cookies", h.cookieFile())
}

func (h *harness) credentialsPath() string {
	return filepath.Join(h.home, "config", "wallapop-cli", "credentials.toml")
}

func decode(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
}

func bike(hash string, price float64) fakewallapop.Item {
	return fakewallapop.Item{Hash: hash, Title: "Bike " + hash, Price: price}
}

// auth

func TestLoginImportsCookieSeedsLocationAndProtectsCredentials(t *testing.T) {
	h := newHarness(t)
	r := h.must("", "auth", "login", "--cookies", h.cookieFile())
	var st struct {
		Profile  string `json:"profile"`
		LoggedIn bool   `json:"logged_in"`
		Location *struct{ Lat, Lng float64 }
	}
	decode(t, r.stdout, &st)
	if !st.LoggedIn || st.Profile != "default" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.Location == nil || st.Location.Lat != 41.39 {
		t.Fatalf("location not seeded from account: %+v", st.Location)
	}
	info, err := os.Stat(h.credentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %o, want 600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(h.credentialsPath())
	// Rotation now lives exclusively in Galleton, not credentials.toml.
	if strings.Contains(string(raw), fakewallapop.RotatedCookie) || strings.Contains(string(raw), fakewallapop.ValidCookie) || !strings.Contains(string(raw), "galleton_id") {
		t.Fatalf("expected only a managed reference, got:\n%s", raw)
	}
	if strings.Contains(string(raw), "userConsentSent") {
		t.Fatal("unrelated cookies must not be stored")
	}
}

func TestLoginAcceptsPastedCookieValueOnStdin(t *testing.T) {
	h := newHarness(t)
	h.must("__Secure-next-auth.session-token="+fakewallapop.ValidCookie+"\n", "auth", "login", "--cookies-stdin")
	r := h.must("", "auth", "status", "--check")
	if !strings.Contains(r.stdout, `"session_valid": true`) {
		t.Fatalf("session should be valid:\n%s", r.stdout)
	}
}

func TestLoginRejectsInvalidSessionWithAuthExit(t *testing.T) {
	h := newHarness(t)
	h.fake.MintEmpty = true
	r := h.run("", "auth", "login", "--cookies", h.cookieFile())
	if r.code != 3 {
		t.Fatalf("exit %d, want 3; stderr: %s", r.code, r.stderr)
	}
	if _, err := os.Stat(h.credentialsPath()); !os.IsNotExist(err) {
		t.Fatal("a rejected session must not be saved")
	}
}

func TestLoginWithoutTerminalOrFlagsIsUsageError(t *testing.T) {
	h := newHarness(t)
	r := h.run("", "auth", "login")
	if r.code != 2 || !strings.Contains(r.stderr, "--cookies") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
}

func TestAuthRequiredCommandsFailWithExit3(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{{"me", "show"}, {"auth", "refresh"}} {
		if r := h.run("", args...); r.code != 3 {
			t.Fatalf("%v: exit %d, want 3", args, r.code)
		}
	}
	r := h.run("", "--error-format", "json", "chat", "list")
	var env struct {
		Code      int
		Category  string
		Suggested []string `json:"suggested_commands"`
	}
	decode(t, r.stderr, &env)
	if env.Code != 3 || env.Category != "auth" || len(env.Suggested) == 0 {
		t.Fatalf("envelope %+v", env)
	}
}

func TestProfilesAreIndependentAndSwitchable(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.must("", "auth", "login", "--cookies", h.cookieFile(), "--profile", "work")
	r := h.must("", "profile", "list")
	var list []struct {
		Name    string
		Default bool
	}
	decode(t, r.stdout, &list)
	if len(list) != 2 || !list[0].Default || list[0].Name != "default" {
		t.Fatalf("profiles: %+v", list)
	}
	h.must("", "profile", "use", "work")
	r = h.must("", "auth", "status")
	if !strings.Contains(r.stdout, `"profile": "work"`) {
		t.Fatalf("default profile did not switch:\n%s", r.stdout)
	}
	h.must("", "auth", "logout", "--profile", "work")
	r = h.run("", "me", "show", "--profile", "work")
	if r.code != 3 {
		t.Fatalf("logged-out profile should be exit 3, got %d", r.code)
	}
}

// search

func TestSearchMapsFlagsToWallapopQueryAndPaginates(t *testing.T) {
	h := newHarness(t)
	h.login()
	for i := 0; i < 41; i++ {
		h.fake.AddItem(bike("hash"+padHash(i), float64(100+i)))
	}
	r := h.must("", "search", "bici", "roja", "--max-price", "500", "--min-price", "10", "--condition", "good", "--since", "week", "--sort", "newest", "--category", "17000", "--shipping", "--distance", "25", "--pages", "2")
	var page struct {
		Items    []struct{ Hash string }
		NextPage string `json:"next_page"`
	}
	decode(t, r.stdout, &page)
	if len(page.Items) != 41 || page.NextPage != "" {
		t.Fatalf("got %d items, next %q", len(page.Items), page.NextPage)
	}
	reqs := h.fake.RequestsTo("/api/v3/search")
	if len(reqs) != 2 {
		t.Fatalf("expected 2 search requests, got %d", len(reqs))
	}
	q := reqs[0].Query
	want := map[string]string{"keywords": "bici roja", "max_sale_price": "500", "min_sale_price": "10", "condition": "good", "time_filter": "lastWeek",
		"order_by": "newest", "category_id": "17000", "is_shippable": "true", "distance_in_km": "25", "latitude": "41.39", "longitude": "2.17", "source": "search_box"}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v)
		}
	}
	if reqs[1].Query.Get("next_page") != "page2" {
		t.Errorf("second page did not pass next_page token: %v", reqs[1].Query)
	}
	if reqs[0].UA != "wallapop-cli/test (+https://github.com/Microck/wallapop-cli)" {
		t.Errorf("user agent %q", reqs[0].UA)
	}
}

// padHash makes an 8-character suffix so "hash"+padHash(i) is a valid 12-char hash.
func padHash(i int) string { return fmt.Sprintf("%08d", i) }

func TestSearchWithoutLocationIsUsageError(t *testing.T) {
	h := newHarness(t)
	r := h.run("", "search", "bici")
	if r.code != 2 || !strings.Contains(r.stderr, "--lat") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	h.fake.AddItem(bike("hashaaaaaaaa", 10))
	h.must("", "search", "bici", "--lat", "40.4", "--lng", "-3.7")
}

func TestFilterKeysAndValuesAreValidatedAgainstWallapop(t *testing.T) {
	h := newHarness(t)
	h.login()
	r := h.run("", "search", "coche", "--category", "100", "--filter", "nope=1")
	if r.code != 2 || !strings.Contains(r.stderr, "brand") || !strings.Contains(r.stderr, "min_km") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	r = h.run("", "search", "coche", "--category", "100", "--filter", "brand=Ferrari")
	if r.code != 2 || !strings.Contains(r.stderr, "Toyota") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	h.must("", "search", "coche", "--category", "100", "--filter", "brand=Toyota", "--filter", "max_km=100000")
	q := h.fake.RequestsTo("/api/v3/search")[0].Query
	if q.Get("brand") != "Toyota" || q.Get("max_km") != "100000" {
		t.Fatalf("vertical filters not sent: %v", q)
	}
	if len(h.fake.RequestsTo("/api/v3/search/filters/regular-filters")) != 3 {
		t.Fatalf("filters endpoint should be consulted once per invocation")
	}
}

// items and users

// Both reference forms must report the detail endpoint's values when the
// rendered page lags, and a real price of zero is a price, not a missing one.
func TestItemShowPrefersDetailOverAStalePage(t *testing.T) {
	h := newHarness(t)
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hashsssstale", Title: "Fresh", Price: 0, Images: 2,
		PageTitle: "Stale", PagePrice: 300, PageImages: 5,
	})
	for _, ref := range []string{it.Hash, "https://es.wallapop.com/item/" + it.Slug} {
		r := h.must("", "item", "show", ref)
		var got struct {
			Title  string
			Price  float64
			Images []string
		}
		decode(t, r.stdout, &got)
		if got.Title != "Fresh" || got.Price != 0 || len(got.Images) != 2 {
			t.Fatalf("%s reported %+v, want the detail endpoint's Fresh/0 and 2 images", ref, got)
		}
	}
}

// Image extraction must keep the detail gallery order, even when the page
// has an older gallery, and plain output must contain only complete links.
func TestItemImages(t *testing.T) {
	h := newHarness(t)
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hashsssstale", Title: "Fresh", Images: 2, PageImages: 5,
	})
	want := []string{"https://cdn/hashsssstale-1.jpg", "https://cdn/hashsssstale-2.jpg"}
	for _, ref := range []string{it.Hash, "https://es.wallapop.com/item/" + it.Slug} {
		for _, format := range []string{"json", "jsonl", "pretty", "toon"} {
			r := h.must("", "item", "images", ref, "--format", format)
			switch format {
			case "json":
				var urls []string
				decode(t, r.stdout, &urls)
				if len(urls) != len(want) || urls[0] != want[0] || urls[1] != want[1] {
					t.Fatalf("image URLs = %v, want %v", urls, want)
				}
			case "jsonl":
				if r.stdout != fmt.Sprintf("%q\n%q\n", want[0], want[1]) {
					t.Fatalf("JSONL = %q", r.stdout)
				}
			case "pretty":
				if r.stdout != strings.Join(want, "\n")+"\n" {
					t.Fatalf("plain links = %q", r.stdout)
				}
			case "toon":
				if !strings.Contains(r.stdout, want[0]) || !strings.Contains(r.stdout, want[1]) || strings.Contains(r.stdout, "-3.jpg") {
					t.Fatalf("TOON = %q", r.stdout)
				}
			}
		}
		shown := h.must("", "item", "show", ref, "--format", "pretty")
		for _, url := range want {
			if !strings.Contains(shown.stdout, url) {
				t.Fatalf("pretty item omitted %s: %s", url, shown.stdout)
			}
		}
	}
	for _, tc := range []struct {
		ref  string
		code int
	}{
		{"1301645280", 2}, {"zzzzzzzzzzzz", 4},
	} {
		r := h.run("", "item", "images", tc.ref)
		if r.code != tc.code || r.stdout != "" {
			t.Fatalf("images %s: exit %d, stdout %q, stderr %s", tc.ref, r.code, r.stdout, r.stderr)
		}
	}
}

func TestItemImagesEmptyGallery(t *testing.T) {
	h := newHarness(t)
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hashnoimages", Images: -1})
	for _, tc := range []struct{ format, want string }{
		{"json", "[]\n"}, {"jsonl", ""}, {"pretty", ""},
	} {
		r := h.must("", "item", "images", it.Hash, "--format", tc.format)
		if r.stdout != tc.want {
			t.Fatalf("empty gallery in %s: got %q, want %q", tc.format, r.stdout, tc.want)
		}
	}
}

func TestItemShowByHashAndByURLAgree(t *testing.T) {
	h := newHarness(t)
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hashbbbbbbbb", Title: "Trek Marlin", Price: 300, Reserved: true})
	byHash := h.must("", "item", "show", it.Hash)
	byURL := h.must("", "item", "show", "https://es.wallapop.com/item/"+it.Slug)
	var a, b struct {
		Hash      string
		Reserved  bool
		Condition string
		Category  string
		URL       string
	}
	decode(t, byHash.stdout, &a)
	decode(t, byURL.stdout, &b)
	if a != b || !a.Reserved || a.Condition != "good" || a.Category != "Bikes > MTB" {
		t.Fatalf("hash: %+v\nurl:  %+v", a, b)
	}
	r := h.run("", "item", "show", "1301645280")
	if r.code != 2 {
		t.Fatalf("numeric id should be a usage error, got %d: %s", r.code, r.stderr)
	}
	r = h.run("", "--error-format", "json", "item", "show", "zzzzzzzzzzzz")
	if r.code != 4 || !strings.Contains(r.stderr, `"category":"not_found"`) {
		t.Fatalf("exit %d stderr %s", r.code, r.stderr)
	}
}

func TestFavoriteToggleHitsWallapop(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashcccccccc", 50))
	h.must("", "item", "favorite", it.Hash)
	r := h.must("", "me", "favorites")
	if !strings.Contains(r.stdout, it.Hash) {
		t.Fatalf("item not in favorites:\n%s", r.stdout)
	}
	h.must("", "item", "unfavorite", it.Hash)
	r = h.must("", "me", "favorites")
	if strings.Contains(r.stdout, it.Hash) {
		t.Fatal("item still in favorites")
	}
}

func TestDestructiveItemActionsNeedYesWhenNotInteractive(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hashdddddddd", Title: "Mine", Price: 5, Seller: fakewallapop.UserHash})
	r := h.run("", "item", "delete", it.Hash)
	if r.code != 2 || !strings.Contains(r.stderr, "--yes") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	for _, rq := range h.fake.RequestsUnder("/api/v3/items/" + it.Hash) {
		if rq.Method == "DELETE" {
			t.Fatal("DELETE sent without confirmation")
		}
	}
	h.must("", "item", "sold", it.Hash, "--yes")
	if r := h.must("", "item", "delete", it.Hash, "--yes"); !strings.Contains(r.stdout, `"action": "deleted"`) {
		t.Fatalf("delete should report past tense like the other actions: %s", r.stdout)
	}
	if r := h.run("", "item", "show", it.Hash); r.code != 4 {
		t.Fatalf("deleted item should be gone, exit %d", r.code)
	}
}

func TestUserBySlugURLAndHash(t *testing.T) {
	h := newHarness(t)
	h.fake.AddItem(bike("hasheeeeeeee", 20))
	a := h.must("", "user", "show", fakewallapop.OtherHash)
	b := h.must("", "user", "show", "https://es.wallapop.com/user/other-seller-68037934")
	if a.stdout != b.stdout {
		t.Fatalf("hash and url lookups differ:\n%s\n%s", a.stdout, b.stdout)
	}
	if !strings.Contains(a.stdout, `"rating_average": 4.9`) || !strings.Contains(a.stdout, `"sold": 36`) {
		t.Fatalf("stats missing:\n%s", a.stdout)
	}
	items := h.must("", "user", "items", fakewallapop.OtherHash)
	if !strings.Contains(items.stdout, "hasheeeeeeee") {
		t.Fatal("seller items missing")
	}
	reviews := h.must("", "user", "reviews", fakewallapop.OtherHash)
	if !strings.Contains(reviews.stdout, `"score": 5`) {
		t.Fatalf("reviews:\n%s", reviews.stdout)
	}
}

// user items pagination

func TestUserItemsReturnsPageWithNextCursor(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 2
	for i := 0; i < 5; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	r := h.must("", "user", "items", fakewallapop.OtherHash)
	var page struct {
		Items    []struct{ Hash string }
		NextPage string `json:"next_page"`
	}
	decode(t, r.stdout, &page)
	if len(page.Items) != 2 || page.NextPage == "" {
		t.Fatalf("got %d items, next %q", len(page.Items), page.NextPage)
	}
	reqs := h.fake.RequestsTo("/api/v3/users/" + fakewallapop.OtherHash + "/items")
	if len(reqs) != 1 || reqs[0].Query.Get("since") != "" {
		t.Fatalf("first page request: %d, query %v", len(reqs), reqs[0].Query)
	}
	next := page.NextPage

	r = h.must("", "user", "items", fakewallapop.OtherHash, "--next", next)
	decode(t, r.stdout, &page)
	if len(page.Items) != 2 {
		t.Fatalf("second page got %d items", len(page.Items))
	}
	reqs = h.fake.RequestsTo("/api/v3/users/" + fakewallapop.OtherHash + "/items")
	if len(reqs) != 2 || reqs[1].Query.Get("since") != next {
		t.Fatalf("second page did not pass since=%q: %v", next, reqs[len(reqs)-1].Query)
	}
	if page.NextPage == "" {
		t.Fatal("second page lost the next cursor")
	}

	r = h.must("", "user", "items", fakewallapop.OtherHash, "--next", page.NextPage)
	var last map[string]any
	decode(t, r.stdout, &last)
	if got, ok := last["next_page"]; !ok || got != "" {
		t.Fatalf("last page must carry an empty next_page key, got %q present=%v", got, ok)
	}
	if n := len(last["items"].([]any)); n != 1 {
		t.Fatalf("last page: %d items", n)
	}
}

func TestUserItemsAllWalksEveryPage(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 2
	for i := 0; i < 5; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	r := h.must("", "user", "items", fakewallapop.OtherHash, "--all")
	var page struct {
		Items    []struct{ Hash string }
		NextPage string `json:"next_page"`
	}
	decode(t, r.stdout, &page)
	if len(page.Items) != 5 || page.NextPage != "" {
		t.Fatalf("got %d items, next %q", len(page.Items), page.NextPage)
	}
	// Count alone would let a duplicate hide an omission: assert the whole
	// ordered listing.
	want := []string{"hash00000000", "hash00000001", "hash00000002", "hash00000003", "hash00000004"}
	for i, it := range page.Items {
		if it.Hash != want[i] {
			t.Fatalf("item %d = %s, want %s", i, it.Hash, want[i])
		}
	}
	if n := len(h.fake.RequestsTo("/api/v3/users/" + fakewallapop.OtherHash + "/items")); n != 3 {
		t.Fatalf("expected 3 sequential page requests, got %d", n)
	}
	if strings.Contains(r.stderr, "warning") {
		t.Fatalf("unexpected warning: %s", r.stderr)
	}
}

func TestUserItemsAllStopsAtBoundWithWarning(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 1
	for i := 0; i < 60; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	r := h.must("", "user", "items", fakewallapop.OtherHash, "--all")
	var page struct {
		Items    []struct{ Hash string }
		NextPage string `json:"next_page"`
	}
	decode(t, r.stdout, &page)
	if len(page.Items) != 50 || page.NextPage != "50" {
		t.Fatalf("bound walk: %d items, next %q", len(page.Items), page.NextPage)
	}
	if !strings.Contains(r.stderr, "stopped after 50 pages") {
		t.Fatalf("missing bound warning: %s", r.stderr)
	}
	if n := len(h.fake.RequestsTo("/api/v3/users/" + fakewallapop.OtherHash + "/items")); n != 50 {
		t.Fatalf("expected bounded 50 requests, got %d", n)
	}
	resume := h.must("", "user", "items", fakewallapop.OtherHash, "--next", page.NextPage)
	var resumed struct {
		Items []struct{ Hash string } `json:"items"`
	}
	decode(t, resume.stdout, &resumed)
	if len(resumed.Items) != 1 || resumed.Items[0].Hash != "hash00000050" {
		t.Fatalf("resume from %q returned %d items starting at %q", page.NextPage, len(resumed.Items), resumed.Items[0].Hash)
	}
}

func TestUserItemsAllRejectsRepeatedCursor(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 1
	h.fake.UserItemsStickyCursor = "1"
	for i := 0; i < 3; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	r := h.run("", "user", "items", fakewallapop.OtherHash, "--all")
	if r.code == 0 || !strings.Contains(r.stderr, "cursor did not advance") {
		t.Fatalf("expected stalled cursor error, exit %d stderr %q", r.code, r.stderr)
	}
	var partial struct {
		Items []struct{ Hash string } `json:"items"`
		Next  string                  `json:"next_page"`
	}
	decode(t, r.stdout, &partial)
	if len(partial.Items) != 2 || partial.Next != "1" {
		t.Fatalf("stalled walk lost partial results/cursor: %+v", partial)
	}
}

func TestUserItemsAllPreservesPagesWhenLaterRequestFails(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 2
	h.fake.UserItemsFailSince = "2"
	for i := 0; i < 5; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	r := h.run("", "user", "items", fakewallapop.OtherHash, "--all")
	if r.code == 0 || !strings.Contains(r.stderr, "500") {
		t.Fatalf("expected later-page error, exit %d stderr %q", r.code, r.stderr)
	}
	var partial struct {
		Items []struct{ Hash string } `json:"items"`
		Next  string                  `json:"next_page"`
	}
	decode(t, r.stdout, &partial)
	if len(partial.Items) != 2 || partial.Next != "2" {
		t.Fatalf("failed walk lost partial results/cursor: %+v", partial)
	}
}

// watch seller pagination (UserItemsAll)

func TestSellerWatchWalksAllPages(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 2
	var items []*fakewallapop.Item
	for i := 0; i < 3; i++ {
		items = append(items, h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash}))
	}
	h.must("", "watch", "add", "seller", "other-seller-68037934", "--name", "fran")
	// The third item lives on page 2; removing a page-1 item must not
	// ghost-remove it, and the real removal is reported exactly once.
	items[0].Removed = true
	r := h.must("", "watch", "check", "fran", "--format", "jsonl")
	if strings.Count(r.stdout, `"item.removed"`) != 1 || !strings.Contains(r.stdout, "hash00000000") {
		t.Fatalf("events:\n%s", r.stdout)
	}
	// The page-2 item is tracked: its removal is seen on the next check.
	items[2].Removed = true
	r = h.must("", "watch", "check", "fran", "--format", "jsonl")
	if strings.Count(r.stdout, `"item.removed"`) != 1 || !strings.Contains(r.stdout, "hash00000002") {
		t.Fatalf("page-2 item not tracked:\n%s", r.stdout)
	}
}

func TestSellerWatchDoesNotReportRemovedWhenWalkTruncates(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 1
	for i := 0; i < 55; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(i), Title: "Bike", Seller: fakewallapop.OtherHash})
	}
	h.must("", "watch", "add", "seller", "other-seller-68037934", "--name", "fran")
	r := h.must("", "watch", "check", "fran")
	if strings.Contains(r.stdout, `"item.removed"`) {
		t.Fatalf("truncated walk must not report removals:\n%s", r.stdout)
	}
	// Both the baseline check (at add) and this check walked the bound.
	if n := len(h.fake.RequestsTo("/api/v3/users/" + fakewallapop.OtherHash + "/items")); n != 100 {
		t.Fatalf("expected bounded 50 page requests per check, got %d", n)
	}
}

func TestSellerWatchDoesNotReportRemovedWhenCursorStalls(t *testing.T) {
	h := newHarness(t)
	h.login()
	first := h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(0), Title: "Bike", Seller: fakewallapop.OtherHash})
	h.must("", "watch", "add", "seller", "other-seller-68037934", "--name", "fran")
	h.fake.AddItem(fakewallapop.Item{Hash: "hash" + padHash(1), Title: "Bike", Seller: fakewallapop.OtherHash})
	first.Removed = true
	h.fake.UserItemsPageSize = 1
	h.fake.UserItemsStickyCursor = "1"
	r := h.run("", "watch", "check", "fran", "--format", "jsonl")
	if r.code == 0 || strings.Contains(r.stdout, `"item.removed"`) {
		t.Fatalf("stalled walk must fail without false removals, exit %d stdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
}

// chat

func TestChatSendPublishesWebShapedPayload(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashffffffff", 80))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0001", Item: it.Hash, Other: fakewallapop.OtherHash})
	r := h.must("hola desde stdin\n", "chat", "send", "convh", "-")
	var sent struct {
		Conversation string
		MessageID    string `json:"message_id"`
	}
	decode(t, r.stdout, &sent)
	if sent.Conversation != "convhash0001" || sent.MessageID == "" {
		t.Fatalf("sent: %+v", sent)
	}
	if len(h.fake.Published) != 1 {
		t.Fatalf("published %d messages", len(h.fake.Published))
	}
	p := h.fake.Published[0]
	if p.Channel != "chat."+fakewallapop.OtherHash+"."+it.Hash+"."+fakewallapop.UserHash || p.UUID != fakewallapop.UserHash {
		t.Fatalf("channel %q uuid %q", p.Channel, p.UUID)
	}
	if p.Message["payload"].(map[string]any)["text"] != "hola desde stdin" || p.Message["id"] != sent.MessageID {
		t.Fatalf("message %v", p.Message)
	}
	if p.Meta["type"] != "text" || p.Meta["conversation_hash"] != "convhash0001" || p.Meta["from_user_hash"] != fakewallapop.UserHash || p.Meta["to_user_hash"] != fakewallapop.OtherHash {
		t.Fatalf("meta %v", p.Meta)
	}
}

func TestChatStartReusesExistingConversationOrCreatesOne(t *testing.T) {
	h := newHarness(t)
	h.login()
	known := h.fake.AddItem(bike("hashgggggggg", 10))
	fresh := h.fake.AddItem(bike("hashhhhhhhhh", 20))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0002", Item: known.Hash})

	h.must("", "chat", "start", known.Hash, "sigue disponible?")
	if h.fake.CreateCalls != 0 {
		t.Fatal("must reuse the existing conversation")
	}
	r := h.must("", "chat", "start", "https://es.wallapop.com/item/"+fresh.Slug, "hola")
	if h.fake.CreateCalls != 1 || !strings.Contains(r.stdout, "newconv00001") {
		t.Fatalf("create calls %d stdout %s", h.fake.CreateCalls, r.stdout)
	}
	if len(h.fake.Published) != 2 || h.fake.Published[1].Meta["conversation_hash"] != "newconv00001" {
		t.Fatalf("published %v", h.fake.Published)
	}
	// The new conversation is now visible by item hash and by prefix.
	show := h.must("", "chat", "show", fresh.Hash)
	if !strings.Contains(show.stdout, `"text": "hola"`) {
		t.Fatalf("show:\n%s", show.stdout)
	}
}

func TestChatShowMarksReadUnlessOptedOut(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashiiiiiiii", 10))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0003", Item: it.Hash, Unread: 1, Messages: []fakewallapop.Message{
		{ID: "m1", FromSelf: true, Text: "hola", At: time.Now().Add(-2 * time.Hour), TimeToken: "17000000000000001"},
		{ID: "m2", FromSelf: false, Text: "si", At: time.Now().Add(-time.Hour), TimeToken: "17000000000000002"},
	}})
	h.must("", "chat", "show", "convhash0003", "--no-mark-read")
	if len(h.fake.Actions) != 0 {
		t.Fatal("--no-mark-read must not send a message action")
	}
	r := h.must("", "chat", "show", "convhash0003")
	if len(h.fake.Actions) != 1 || h.fake.Actions[0]["type"] != "seen" || !strings.HasSuffix(h.fake.Actions[0]["path"].(string), "/message/17000000000000002") {
		t.Fatalf("actions %v", h.fake.Actions)
	}
	var conv struct{ Messages []struct{ Text string } }
	decode(t, r.stdout, &conv)
	if len(conv.Messages) != 2 || conv.Messages[0].Text != "hola" {
		t.Fatalf("messages must be oldest first: %+v", conv.Messages)
	}
}

func TestChatOpenStreamsIncomingAndSendsTypedLines(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashjjjjjjjj", 10))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0001", Item: it.Hash})
	// stdin: one line to send, then a pause is not possible without a TTY, so
	// send and quit; the fake delivers one incoming message on the second poll.
	stdin := "buenas\n/quit\n"
	deadline := time.After(10 * time.Second)
	done := make(chan result)
	go func() { done <- h.run(stdin, "chat", "open", "convhash0001", "--format", "jsonl") }()
	select {
	case r := <-done:
		if r.code != 0 {
			t.Fatalf("exit %d stderr %s", r.code, r.stderr)
		}
		if len(h.fake.Published) != 1 || h.fake.Published[0].Message["payload"].(map[string]any)["text"] != "buenas" {
			t.Fatalf("typed line not sent: %v", h.fake.Published)
		}
	case <-deadline:
		t.Fatal("chat open did not exit on /quit")
	}
}

// The inbox envelope carries a message's identity on its own conversation
// channel, and that is the identity the rest of Wallapop keys off. A live
// message must be reported and acknowledged with the original timetoken and
// channel, not with the inbox copy's own. Recorded live 2026-09-16.
func TestChatOpenUsesTheOriginalTimetokenOfALiveMessage(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashllllllll", 10))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0001", Item: it.Hash})
	r := h.runUntil("hola desde el fake", "chat", "open", "convhash0001", "--format", "jsonl")
	if r.code != 0 {
		t.Fatalf("exit %d stderr %s", r.code, r.stderr)
	}
	line := ""
	for _, l := range strings.Split(strings.TrimSpace(r.stdout), "\n") {
		if strings.Contains(l, "hola desde el fake") {
			line = l
		}
	}
	var got struct {
		Text      string `json:"text"`
		TimeToken string `json:"time_token"`
	}
	decode(t, line, &got)
	if got.TimeToken != fakewallapop.InboxOriginalTT {
		t.Fatalf("time_token = %q, want the original %q, not the inbox copy %q",
			got.TimeToken, fakewallapop.InboxOriginalTT, fakewallapop.InboxForwardTT)
	}
	// The read receipt has to land on the conversation channel, against that
	// same original timetoken.
	var seen bool
	for _, a := range h.fake.Actions {
		path, _ := a["path"].(string)
		if strings.Contains(path, fakewallapop.InboxOriginalTT) && strings.Contains(path, url.PathEscape(fakewallapop.InboxChannel)) {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("no seen receipt on %s/%s; actions: %v", fakewallapop.InboxChannel, fakewallapop.InboxOriginalTT, h.fake.Actions)
	}
}

// The inbox also carries message actions, which have no `u` and are not
// messages. They must not reach the stream.
func TestChatOpenIgnoresMessageActions(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashmmmmmmmm", 10))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0001", Item: it.Hash})
	r := h.runUntil("hola desde el fake", "chat", "open", "convhash0001", "--format", "jsonl")
	// Without these two the assertion below passes on an empty stdout, which
	// is exactly what a broken receive path produces.
	if r.code != 0 {
		t.Fatalf("exit %d stderr %s", r.code, r.stderr)
	}
	if !strings.Contains(r.stdout, "hola desde el fake") {
		t.Fatalf("the message itself never arrived:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "actionTimetoken") || strings.Contains(r.stdout, `"type":"seen"`) {
		t.Fatalf("a message action leaked into the stream:\n%s", r.stdout)
	}
}

func TestChatArchiveTreatsConflictAsSuccess(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashkkkkkkkk", 10))
	h.fake.AddConversation(fakewallapop.Conversation{Hash: "convhash0004", Item: it.Hash})
	h.must("", "chat", "archive", "convhash0004")
	h.must("", "chat", "archive", "convhash0004") // 409 from the fake
	r := h.must("", "chat", "list", "--archived")
	if !strings.Contains(r.stdout, "convhash0004") {
		t.Fatal("conversation should be archived")
	}
	h.must("", "chat", "archive", "convhash0004", "--undo")
}

// watches

func TestSearchWatchReportsNewItemsAndPriceChangesOnce(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.AddItem(bike("hashllllllll", 100))
	r := h.must("", "watch", "add", "search", "bici", "--name", "bici", "--interval", "30s")
	if !strings.Contains(r.stdout, `"seen": 1`) {
		t.Fatalf("baseline should record the existing item:\n%s", r.stdout)
	}
	h.fake.AddItem(bike("hashmmmmmmmm", 200))
	h.fake.Items["hashllllllll"].Price = 90
	h.fake.Items["hashllllllll"].Reserved = true

	r = h.must("", "watch", "check", "bici", "--format", "jsonl")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 events, got %d:\n%s", len(lines), r.stdout)
	}
	types := map[string]bool{}
	for _, l := range lines {
		var ev struct {
			Type   string
			Watch  string
			Change *struct{ From, To float64 }
		}
		decode(t, l, &ev)
		types[ev.Type] = true
		if ev.Watch != "bici" {
			t.Errorf("event watch %q", ev.Watch)
		}
		if ev.Type == "item.price_changed" && (ev.Change.From != 100 || ev.Change.To != 90) {
			t.Errorf("price change %+v", ev.Change)
		}
	}
	for _, want := range []string{"item.new", "item.price_changed", "item.reserved"} {
		if !types[want] {
			t.Errorf("missing event %s in %v", want, types)
		}
	}
	// Second check: nothing changed, nothing reported, exit 0.
	r = h.must("", "watch", "check", "bici")
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("second check should be empty:\n%s", r.stdout)
	}
	ev := h.must("", "watch", "events", "bici")
	if strings.Count(ev.stdout, `"type"`) != 3 {
		t.Fatalf("events history:\n%s", ev.stdout)
	}
}

func TestWatchAddEmitInitialReportsBaseline(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.AddItem(bike("hashnnnnnnnn", 10))
	h.fake.AddItem(bike("hashoooooooo", 20))
	r := h.must("", "watch", "add", "search", "bici", "--name", "seed", "--emit-initial", "--format", "jsonl")
	if strings.Count(r.stdout, `"item.new"`) != 2 {
		t.Fatalf("want 2 item.new events:\n%s", r.stdout)
	}
	if r := h.must("", "watch", "check", "seed"); strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("baseline must be stored after emit-initial:\n%s", r.stdout)
	}
}

func TestItemWatchTracksReservedSoldAndRemoved(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hashpppppppp", 100))
	h.must("", "watch", "add", "item", it.Hash, "--name", "one")
	it.Reserved = true
	r := h.must("", "watch", "check", "one", "--format", "jsonl")
	if !strings.Contains(r.stdout, `"item.reserved"`) {
		t.Fatalf("reserved not reported:\n%s", r.stdout)
	}
	it.Sold = true
	r = h.must("", "watch", "check", "one", "--format", "jsonl")
	if !strings.Contains(r.stdout, `"item.sold"`) {
		t.Fatalf("sold not reported:\n%s", r.stdout)
	}
	it.Removed = true
	r = h.must("", "watch", "check", "one", "--format", "jsonl")
	if !strings.Contains(r.stdout, `"item.removed"`) {
		t.Fatalf("removal not reported:\n%s", r.stdout)
	}
	r = h.must("", "watch", "check", "one")
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("removal must be reported once:\n%s", r.stdout)
	}
}

func TestSellerWatchReportsNewAndGoneItems(t *testing.T) {
	h := newHarness(t)
	h.login()
	first := h.fake.AddItem(bike("hashqqqqqqqq", 10))
	h.must("", "watch", "add", "seller", "other-seller-68037934", "--name", "fran")
	h.fake.AddItem(bike("hashrrrrrrrr", 20))
	first.Removed = true
	r := h.must("", "watch", "check", "fran", "--format", "jsonl")
	if !strings.Contains(r.stdout, `"seller.new_item"`) || !strings.Contains(r.stdout, `"item.removed"`) {
		t.Fatalf("events:\n%s", r.stdout)
	}
}

func TestSinksReceiveEventsAndFailuresDoNotBlockCommit(t *testing.T) {
	h := newHarness(t)
	h.login()
	script := filepath.Join(h.home, "on-event.sh")
	seen := filepath.Join(h.home, "seen.jsonl")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat >> "+seen+"\necho \"$WALLAPOP_EVENT_TYPE\" >> "+seen+".types\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.must("", "config", "set", "sinks.hook.type", "webhook")
	h.must("", "config", "set", "sinks.hook.url", h.fake.URL+"/hook")
	h.must("", "config", "set", "sinks.script.type", "exec")
	h.must("", "config", "set", "sinks.dead.type", "webhook")
	h.must("", "config", "set", "sinks.dead.url", h.fake.URL+"/nowhere")
	command, err := json.Marshal([]string{script})
	if err != nil {
		t.Fatal(err)
	}
	h.must("", "config", "set", "sinks.script.command", string(command))
	h.must("", "sink", "test", "script")

	h.fake.AddItem(bike("hashssssssss", 10))
	h.must("", "watch", "add", "search", "bici", "--name", "bici", "--notify", "hook", "--notify", "script", "--notify", "dead")
	h.fake.AddItem(bike("hashtttttttt", 20))
	r := h.must("", "watch", "check", "bici")
	if !strings.Contains(r.stderr, "sink dead") {
		t.Fatalf("dead sink failure should be reported on stderr: %q", r.stderr)
	}
	if len(h.fake.Hooks) != 1 || !strings.Contains(string(h.fake.Hooks[0]), `"item.new"`) {
		t.Fatalf("webhook payload: %v", h.fake.Hooks)
	}
	types, _ := os.ReadFile(seen + ".types")
	if !strings.Contains(string(types), "item.new") {
		t.Fatalf("exec sink did not run: %q", types)
	}
	// State was committed despite the dead sink: no re-emit.
	r = h.must("", "watch", "check", "bici", "--all")
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("event re-emitted after sink failure:\n%s", r.stdout)
	}
}

func TestWatchIntervalFloorAndUnknownSink(t *testing.T) {
	h := newHarness(t)
	h.login()
	r := h.run("", "watch", "add", "search", "x", "--name", "fast", "--interval", "5s")
	if r.code != 2 || !strings.Contains(r.stderr, "30s") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	r = h.run("", "watch", "add", "search", "x", "--name", "nosink", "--notify", "ghost")
	if r.code != 2 || !strings.Contains(r.stderr, "ghost") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	r = h.run("", "watch", "remove", "nothing", "--yes")
	if r.code != 4 {
		t.Fatalf("removing an unknown watch should be exit 4, got %d", r.code)
	}
}

// errors, output, http behaviour

func TestCloudFrontBlockFallsBackToBrowserUserAgentOnce(t *testing.T) {
	h := newHarness(t)
	h.fake.AddItem(bike("hashuuuuuuuu", 10))
	h.fake.BlockNextAPI = true
	r := h.must("", "search", "bici", "--lat", "40", "--lng", "-3")
	if !strings.Contains(r.stderr, "browser user agent") {
		t.Fatalf("expected a one-time notice, stderr %q", r.stderr)
	}
	reqs := h.fake.RequestsTo("/api/v3/search")
	if len(reqs) != 2 || !strings.HasPrefix(reqs[0].UA, "wallapop-cli/") || !strings.HasPrefix(reqs[1].UA, "Mozilla/") {
		t.Fatalf("requests: %+v", reqs)
	}
}

func TestAPIChangeProducesIssueLinkWithoutArgumentValues(t *testing.T) {
	h := newHarness(t)
	h.fake.AddItem(bike("hashvvvvvvvv", 10))
	h.fake.MalformedItem = true
	r := h.run("", "--error-format", "json", "item", "show", "hashvvvvvvvv")
	if r.code != 7 {
		t.Fatalf("exit %d stderr %s", r.code, r.stderr)
	}
	var env struct {
		Category string
		IssueURL string `json:"issue_url"`
	}
	decode(t, r.stderr, &env)
	if env.Category != "api_changed" || !strings.Contains(env.IssueURL, "template=api-change.yml") || !strings.Contains(env.IssueURL, "command=wallapop+item+show") || !strings.Contains(env.IssueURL, "version=test") {
		t.Fatalf("envelope %+v", env)
	}
	if strings.Contains(env.IssueURL, "endpoint=GET+%2Fapi%2Fv3%2Fitems%2Fhashvvvvvvvv") == false {
		t.Fatalf("endpoint path missing from %s", env.IssueURL)
	}
	text := h.run("", "item", "show", "hashvvvvvvvv")
	if !strings.Contains(text.stderr, "issues/new?") || !strings.Contains(text.stderr, "--debug") {
		t.Fatalf("text error should carry the link and the debug hint: %s", text.stderr)
	}
}

func TestPrettyOutputHonoursNoColorAndUsageErrorsExit2(t *testing.T) {
	h := newHarness(t)
	h.fake.AddItem(bike("hashwwwwwwww", 10))
	t.Setenv("NO_COLOR", "1")
	r := h.must("", "search", "bici", "--lat", "40", "--lng", "-3", "--format", "pretty")
	if strings.Contains(r.stdout, "\x1b[") || !strings.Contains(r.stdout, "HASH") {
		t.Fatalf("pretty output: %q", r.stdout)
	}
	r = h.run("", "search", "--format", "yaml")
	if r.code != 2 {
		t.Fatalf("unknown format should be exit 2, got %d", r.code)
	}
	r = h.run("", "search", "--sort", "cheapest", "--lat", "1", "--lng", "1")
	if r.code != 2 || !strings.Contains(r.stderr, "price_asc") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	r = h.run("", "item")
	if r.code != 0 || !strings.Contains(r.stdout, "Usage") {
		t.Fatalf("bare noun should print help: %d %q", r.code, r.stdout)
	}
	r = h.must("", "search", "bici", "--lat", "40", "--lng", "-3", "--format", "toon")
	if !strings.Contains(r.stdout, "items[1]") || !strings.Contains(r.stdout, "hash: hashwwwwwwww") {
		t.Fatalf("toon must use json names:\n%s", r.stdout)
	}
}

func TestConfigSetRejectsUnknownKeysAndTypesValues(t *testing.T) {
	h := newHarness(t)
	h.must("", "config", "set", "watch.interval", "10m")
	h.must("", "config", "set", "profiles.default.location.lat", "40.5")
	r := h.run("", "config", "set", "watch.intervall", "10m")
	if r.code != 2 {
		t.Fatalf("unknown key should be exit 2, got %d", r.code)
	}
	r = h.must("", "config", "get", "profiles.default.location.lat")
	if strings.TrimSpace(r.stdout) != "40.5" {
		t.Fatalf("got %q", r.stdout)
	}
	r = h.must("", "config", "list")
	if !strings.Contains(r.stdout, `"interval": "10m"`) {
		t.Fatalf("config list:\n%s", r.stdout)
	}
}

func TestConfigSetSlice(t *testing.T) {
	h := newHarness(t)
	key := "sinks.script.command"
	value := `["/home/me/bin/on-event", "argument with spaces", "comma,value"]`
	h.must("", "config", "set", key, value)
	var got []string
	decode(t, h.must("", "config", "get", key).stdout, &got)
	want, _ := json.Marshal([]string{"/home/me/bin/on-event", "argument with spaces", "comma,value"})
	actual, _ := json.Marshal(got)
	if !bytes.Equal(actual, want) {
		t.Fatalf("command round-trip: got %s, want %s", actual, want)
	}
	configPath := filepath.Join(h.home, "config", "wallapop-cli", "config.toml")
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{`"not an array"`, `["unterminated"`, `[1]`, `["ok", false]`, "[]\nother = 1"} {
		r := h.run("", "config", "set", key, invalid)
		if r.code != 2 || !strings.Contains(r.stderr+r.stdout, "array of strings") {
			t.Fatalf("%q: expected array usage error, got %d: %s %s", invalid, r.code, r.stdout, r.stderr)
		}
		after, err := os.ReadFile(configPath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("invalid value %q changed config: %v", invalid, err)
		}
	}
	h.must("", "config", "set", "sinks.script.template", "[literal]")
	var literal string
	decode(t, h.must("", "config", "get", "sinks.script.template").stdout, &literal)
	if literal != "[literal]" {
		t.Fatalf("string parsed as an array: %q", literal)
	}
}

func TestSkillsAndDoctor(t *testing.T) {
	h := newHarness(t)
	r := h.must("", "skills", "get", "wallapop-usage")
	if !strings.Contains(r.stdout, "Exit codes") {
		t.Fatal("skill doc missing")
	}
	r = h.run("", "doctor")
	if r.code != 2 || !strings.Contains(r.stdout, `"name": "session"`) {
		t.Fatalf("doctor without session should fail: %d\n%s", r.code, r.stdout)
	}
	h.login()
	r = h.must("", "doctor")
	if !strings.Contains(r.stdout, `"ok": true`) || !strings.Contains(r.stdout, "pubnub token issued") {
		t.Fatalf("doctor:\n%s", r.stdout)
	}
}

func TestSessionTokenEnvOverridesCredentials(t *testing.T) {
	h := newHarness(t)
	t.Setenv("WALLAPOP_SESSION_TOKEN", fakewallapop.ValidCookie)
	r := h.must("", "me", "show")
	if !strings.Contains(r.stdout, fakewallapop.UserHash) {
		t.Fatalf("me show:\n%s", r.stdout)
	}
	if _, err := os.Stat(h.credentialsPath()); !os.IsNotExist(err) {
		t.Fatal("env session must never be written to disk")
	}
}

// session

func TestWatchCheckUsesManagedTokenAndWarnsWhenRenewalFails(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.must("", "watch", "add", "search", "bike", "--name", "bikes")
	mints := len(h.fake.RequestsTo("/api/auth/session"))

	// The managed daemon can reuse a still-valid token across CLI invocations.
	h.must("", "watch", "check", "--all")
	if got := len(h.fake.RequestsTo("/api/auth/session")) - mints; got != 0 {
		t.Fatalf("watch check should reuse the daemon token, got %d renewals", got)
	}
	raw, _ := os.ReadFile(h.credentialsPath())
	if strings.Contains(string(raw), "session_cookie") || !strings.Contains(string(raw), "galleton_id") {
		t.Fatalf("expected a managed session reference:\n%s", raw)
	}

	// A rejected session is a warning: the watches still ran, exit stays 0.
	h.fake.MintEmpty = true
	h.run("", "auth", "refresh")
	r := h.must("", "watch", "check", "--all")
	if !strings.Contains(r.stderr, "keepalive") || !strings.Contains(r.stderr, "auth login") {
		t.Fatalf("expected a keepalive warning on stderr, got: %q", r.stderr)
	}

	h.fake.MintEmpty = false
	h.must("", "auth", "logout")
	mints = len(h.fake.RequestsTo("/api/auth/session"))
	h.must("", "watch", "check", "--all")
	if got := len(h.fake.RequestsTo("/api/auth/session")) - mints; got != 0 {
		t.Fatalf("watch check without a session minted %d times, want 0", got)
	}
}

func TestAuthRefreshUsesDaemonAndDoesNotInventCookieExpiry(t *testing.T) {
	h := newHarness(t)
	h.login()
	mints := len(h.fake.RequestsTo("/api/auth/session"))
	r := h.must("", "auth", "refresh")
	if !strings.Contains(r.stdout, `"source": "galleton"`) || strings.Contains(r.stdout, "session_expires") {
		t.Fatalf("managed refresh must not invent cookie expiry: %s", r.stdout)
	}
	if got := len(h.fake.RequestsTo("/api/auth/session")) - mints; got != 1 {
		t.Fatalf("explicit renewal calls = %d, want 1", got)
	}
	r = h.must("", "auth", "status")
	if strings.Contains(r.stdout, "session_expires") {
		t.Fatal("cookie expiry is not exposed by the daemon")
	}
	h.fake.MintEmpty = true
	if r := h.run("", "auth", "refresh"); r.code != 3 {
		t.Fatalf("invalid session exit %d: %s", r.code, r.stderr)
	}
}

// schedule

func TestWatchCheckRotatesTheServiceLogAtTheCap(t *testing.T) {
	h := newHarness(t)
	logDir := filepath.Join(h.home, "state", "wallapop-cli")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(logDir, "wallapop-watch-default.log")
	if err := os.WriteFile(logFile, bytes.Repeat([]byte("x"), 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	h.must("", "watch", "check", "--all")
	if _, err := os.Stat(logFile + ".1"); err != nil {
		t.Fatalf("oversized log should rotate to .1: %v", err)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Fatal("the scheduler should get a fresh log on its next run")
	}
	// A second rotation overwrites .1 rather than growing a chain.
	if err := os.WriteFile(logFile, bytes.Repeat([]byte("y"), 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	h.must("", "watch", "check", "--all")
	if raw, _ := os.ReadFile(logFile + ".1"); len(raw) == 0 || raw[0] != 'y' {
		t.Fatal("second rotation should replace .1")
	}
	if entries, _ := os.ReadDir(logDir); len(entries) != 1 {
		t.Fatalf("expected only the rotated log, got %d files", len(entries))
	}
}

func TestServiceStatusAndDoctorReportNotInstalledWithoutUnitFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no scheduler integration on windows")
	}
	h := newHarness(t)
	r := h.must("", "watch", "service", "status")
	var v struct {
		State string `json:"state"`
	}
	decode(t, r.stdout, &v)
	if v.State != "not installed" {
		t.Fatalf("status without unit files: %q", v.State)
	}
	h.login()
	r = h.must("", "doctor")
	if !strings.Contains(r.stdout, `"name": "schedule"`) || !strings.Contains(r.stdout, `"detail": "not installed"`) {
		t.Fatalf("doctor should report the schedule state:\n%s", r.stdout)
	}
}

// alerts (saved searches)

func TestAlertListAndWatchFromAlertReuseTheSavedQuery(t *testing.T) {
	h := newHarness(t)
	h.login()
	r := h.must("", "alert", "list")
	var alerts []struct {
		ID       string                `json:"id"`
		Keywords string                `json:"keywords"`
		Label    string                `json:"location_label"`
		Location struct{ Lat float64 } `json:"location"`
		RadiusKm int                   `json:"radius_km"`
		Filters  map[string]string     `json:"filters"`
		Enabled  bool                  `json:"enabled"`
	}
	decode(t, r.stdout, &alerts)
	if len(alerts) != 1 || alerts[0].ID != fakewallapop.SavedSearchID || alerts[0].Keywords != "thinkpad x1" || alerts[0].Label == "" || alerts[0].Location.Lat != 41.39 || alerts[0].RadiusKm != 50 || !alerts[0].Enabled {
		t.Fatalf("alert list: %s", r.stdout)
	}
	if alerts[0].Filters["max_sale_price"] != "400" || alerts[0].Filters["category_id"] != "24200" || alerts[0].Filters["country_code"] != "" {
		t.Fatalf("filters should carry the query minus the location and bookkeeping keys: %v", alerts[0].Filters)
	}

	before := len(h.fake.RequestsTo("/api/v3/search"))
	h.must("", "watch", "add", "search", "--from-alert", fakewallapop.SavedSearchID, "--name", "tp")
	reqs := h.fake.RequestsTo("/api/v3/search")
	if len(reqs) != before+1 {
		t.Fatalf("the baseline check should run one search, got %d", len(reqs)-before)
	}
	q := reqs[len(reqs)-1].Query
	want := map[string]string{"keywords": "thinkpad x1", "latitude": "41.39", "longitude": "2.17", "distance_in_km": "50", "max_sale_price": "400", "order_by": "newest", "category_id": "24200", "condition": "good,fair"}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v)
		}
	}
	for _, k := range []string{"country_code", "saved_search_id", "category_ids"} {
		if q.Has(k) {
			t.Errorf("query must not forward %s", k)
		}
	}

	if r := h.run("", "watch", "add", "search", "--from-alert", "00000000-0000-0000-0000-000000000000", "--name", "nope"); r.code != 4 {
		t.Fatalf("unknown alert should exit 4, got %d: %s", r.code, r.stderr)
	}
	if r := h.run("", "watch", "add", "search", "bici", "--from-alert", fakewallapop.SavedSearchID, "--name", "mixed"); r.code != 2 {
		t.Fatalf("keywords plus --from-alert should be a usage error, got %d", r.code)
	}
	if r := h.run("", "watch", "add", "search", "--from-alert=", "--name", "empty"); r.code != 2 {
		t.Fatalf("an empty --from-alert must not fall through to a keyword-less watch, got %d", r.code)
	}
}

func TestSellerActionsOnAnotherSellersItemFailBeforeWriting(t *testing.T) {
	h := newHarness(t)
	h.login()
	theirs := h.fake.AddItem(fakewallapop.Item{Hash: "hashtheirs00", Title: "Theirs", Price: 5, Seller: fakewallapop.OtherHash})
	for _, args := range [][]string{{"item", "sold", theirs.Hash, "--yes"}, {"item", "delete", theirs.Hash, "--yes"}, {"item", "reserve", theirs.Hash}} {
		r := h.run("", args...)
		if r.code != 2 || !strings.Contains(r.stderr, "another seller") {
			t.Fatalf("%v: exit %d stderr %q", args, r.code, r.stderr)
		}
	}
	for _, rq := range h.fake.RequestsUnder("/api/v3/items/" + theirs.Hash) {
		if rq.Method != "GET" {
			t.Fatalf("no write may reach wallapop for someone else's item, saw %s %s", rq.Method, rq.Path)
		}
	}
}

func TestItemReactivateRelistsExpiredOwnItem(t *testing.T) {
	h := newHarness(t)
	h.login()
	mine := h.fake.AddItem(fakewallapop.Item{Hash: "hashexpired0", Slug: "old-thing-123", Title: "Old", Price: 5, Seller: fakewallapop.UserHash, Expired: true})
	if r := h.run("", "item", "show", mine.Hash); r.code != 4 {
		t.Fatalf("an expired item should not resolve publicly before reactivation, got exit %d", r.code)
	}
	r := h.must("", "item", "reactivate", h.fake.URL+"/item/"+mine.Slug+"?utm_source=test")
	var got struct{ Action, Item string }
	decode(t, r.stdout, &got)
	if got.Action != "reactivated" || got.Item != mine.Hash {
		t.Fatalf("expected reactivated %s, got %s", mine.Hash, r.stdout)
	}
	h.must("", "item", "show", mine.Hash)
	if r := h.must("", "item", "reactivate", mine.Hash); !strings.Contains(r.stdout, "already active") {
		t.Fatalf("second reactivate should be a no-op, got %s", r.stdout)
	}
	if n := len(h.fake.RequestsUnder("/api/v3/items/" + mine.Hash + "/reactivate")); n != 1 {
		t.Fatalf("expected one reactivate write, saw %d", n)
	}
	theirs := h.fake.AddItem(fakewallapop.Item{Hash: "hashtheirs01", Title: "Theirs", Price: 5, Seller: fakewallapop.OtherHash, Expired: true})
	if r := h.run("", "item", "reactivate", theirs.Hash); r.code != 2 || !strings.Contains(r.stderr, "not one of your listings") {
		t.Fatalf("reactivating someone else's item must be a usage error, got exit %d stderr %q", r.code, r.stderr)
	}
	for _, rq := range h.fake.RequestsUnder("/api/v3/items/" + theirs.Hash) {
		if rq.Method != "GET" {
			t.Fatalf("no write may reach wallapop for someone else's item, saw %s %s", rq.Method, rq.Path)
		}
	}
}

func TestItemReactivateFindsListingOnLaterPageByNumericURL(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 1
	h.fake.AddItem(fakewallapop.Item{Hash: "hashactive00", Slug: "active-thing-111", Title: "Active", Price: 5, Seller: fakewallapop.UserHash})
	mine := h.fake.AddItem(fakewallapop.Item{Hash: "hashexpired1", Slug: "old-thing-222", Title: "Old", Price: 5, Seller: fakewallapop.UserHash, Expired: true})
	r := h.must("", "item", "reactivate", h.fake.URL+"/item/222")
	var got struct{ Action, Item string }
	decode(t, r.stdout, &got)
	if got.Action != "reactivated" || got.Item != mine.Hash {
		t.Fatalf("expected reactivated %s, got %s", mine.Hash, r.stdout)
	}
}

func testPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestItemCreatePublishesWithImages(t *testing.T) {
	h := newHarness(t)
	h.login()
	img1 := filepath.Join(h.home, "a.png")
	img2 := filepath.Join(h.home, "b.png")
	testPNG(t, img1)
	testPNG(t, img2)
	r := h.must("", "item", "create",
		"--title", "Test Bike", "--description", "A test bike", "--price", "120",
		"--category", "17001", "--condition", "good",
		"--image", img1, "--image", img2)
	var created struct {
		Hash string
		URL  string
	}
	decode(t, r.stdout, &created)
	if len(created.Hash) != 12 || created.URL == "" {
		t.Fatalf("bad created item: %s", r.stdout)
	}
	if got := h.fake.CreateCalls; got != 1 {
		t.Fatalf("CreateCalls = %d, want 1", got)
	}
	total := 0
	for _, n := range h.fake.Uploads {
		total += n
	}
	if total != 2 {
		t.Fatalf("uploaded pictures = %d, want 2", total)
	}
	// The create carries only the first picture; the rest go to the created
	// item's picture2 endpoint, the way the web's upload queue does.
	var picture2 int
	for _, rq := range h.fake.RequestsUnder("/api/v3/items/" + created.Hash) {
		if strings.HasSuffix(rq.Path, "/picture2") && rq.Method == "POST" {
			picture2++
		}
	}
	if picture2 != 1 {
		t.Fatalf("picture2 calls = %d, want 1", picture2)
	}
	listed := h.must("", "me", "items")
	if !strings.Contains(listed.stdout, created.Hash) {
		t.Fatalf("created item missing from me items:\n%s", listed.stdout)
	}
	shown := h.must("", "item", "show", created.Hash)
	var detail struct {
		Title     string
		Price     float64
		Condition string
	}
	decode(t, shown.stdout, &detail)
	if detail.Title != "Test Bike" || detail.Price != 120 || detail.Condition != "good" {
		t.Fatalf("wrong detail: %s", shown.stdout)
	}
}

func TestItemCreateMissingFieldsIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.login()
	r := h.run("", "item", "create", "--title", "Half")
	if r.code != 2 {
		t.Fatalf("exit %d, want 2: %s", r.code, r.stderr)
	}
	for _, want := range []string{"--description", "--price", "--category", "--condition", "--image"} {
		if !strings.Contains(r.stderr, want) {
			t.Fatalf("stderr missing %s: %s", want, r.stderr)
		}
	}
	if h.fake.CreateCalls != 0 {
		t.Fatal("create reached Wallapop despite missing fields")
	}
}

func TestItemCreateRejectsUnknownAttr(t *testing.T) {
	h := newHarness(t)
	h.login()
	img := filepath.Join(h.home, "a.png")
	testPNG(t, img)
	r := h.run("", "item", "create",
		"--title", "T", "--description", "D", "--price", "5",
		"--category", "17001", "--condition", "good",
		"--attr", "wingspan=2", "--image", img)
	if r.code != 2 || !strings.Contains(r.stderr, "wingspan") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	if h.fake.CreateCalls != 0 {
		t.Fatal("create reached Wallapop despite bad attr")
	}
}

// The common fields have typed flags; --attr must not be a second way in,
// or `--attr title=` would silently beat `--title`.
// Half a coordinate pair would publish the listing at a real latitude and a
// zero longitude, so it is refused before anything is sent.
// A listing published seconds ago whose page has not propagated is fresh,
// not expired: the page 404 that means "hidden" for an old listing means
// "not there yet" for this one.
func TestItemCreateIsNotExpiredWhileThePageLags(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.NewItemPageLags = true
	img := filepath.Join(h.home, "a.png")
	testPNG(t, img)
	r := h.must("", "item", "create",
		"--title", "T", "--description", "D", "--price", "5",
		"--category", "17001", "--condition", "good", "--image", img)
	var got struct {
		Hash    string
		Expired bool
	}
	decode(t, r.stdout, &got)
	if got.Hash == "" || got.Expired {
		t.Fatalf("fresh listing reported as %+v", got)
	}
}

func TestItemCreateRejectsHalfACoordinatePair(t *testing.T) {
	h := newHarness(t)
	h.login()
	img := filepath.Join(h.home, "a.png")
	testPNG(t, img)
	r := h.run("", "item", "create",
		"--title", "T", "--description", "D", "--price", "5",
		"--category", "17001", "--condition", "good",
		"--lat", "41.39", "--image", img)
	if r.code != 2 || !strings.Contains(r.stderr, "--lng") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	if h.fake.CreateCalls != 0 {
		t.Fatal("create reached Wallapop with half a coordinate pair")
	}
}

// An image whose name carries a quote must still arrive as a readable
// multipart part.
func TestItemCreateAcceptsQuotedImageName(t *testing.T) {
	h := newHarness(t)
	h.login()
	img := filepath.Join(h.home, `a"b.png`)
	testPNG(t, img)
	h.must("", "item", "create",
		"--title", "T", "--description", "D", "--price", "5",
		"--category", "17001", "--condition", "good", "--image", img)
	if h.fake.CreateCalls != 1 {
		t.Fatalf("create calls = %d, want 1", h.fake.CreateCalls)
	}
}

func TestItemCreateRejectsCommonAttr(t *testing.T) {
	h := newHarness(t)
	h.login()
	img := filepath.Join(h.home, "a.png")
	testPNG(t, img)
	r := h.run("", "item", "create",
		"--title", "T", "--description", "D", "--price", "5",
		"--category", "17001", "--condition", "good",
		"--attr", "Price_Amount=9", "--image", img)
	if r.code != 2 || !strings.Contains(r.stderr, "--price") {
		t.Fatalf("exit %d stderr %q", r.code, r.stderr)
	}
	if h.fake.CreateCalls != 0 {
		t.Fatal("create reached Wallapop despite a common --attr key")
	}
}

func TestItemEditChangesFields(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddddd", Title: "Old", Description: "Old desc", Price: 10, Seller: fakewallapop.UserHash})
	img := filepath.Join(h.home, "new.png")
	testPNG(t, img)
	r := h.must("", "item", "edit", it.Hash, "--title", "New", "--description", "New desc", "--price", "50", "--condition", "new", "--image", img)
	var edited struct {
		Title       string
		Description string
		Price       float64
		Condition   string
		Images      []string
	}
	decode(t, r.stdout, &edited)
	if edited.Title != "New" || edited.Description != "New desc" || edited.Price != 50 || edited.Condition != "new" {
		t.Fatalf("wrong edit result: %s", r.stdout)
	}
	if len(edited.Images) != 1 {
		t.Fatalf("edited images = %d, want 1: %s", len(edited.Images), r.stdout)
	}
	shown := h.must("", "item", "show", it.Hash)
	var detail struct {
		Description string
		Images      []string
	}
	decode(t, shown.stdout, &detail)
	if detail.Description != "New desc" {
		t.Fatalf("description not served back: %s", shown.stdout)
	}
	if len(detail.Images) != 1 {
		t.Fatalf("shown images = %d, want 1: %s", len(detail.Images), shown.stdout)
	}
}

// An edit resends the whole attribute set, so a title-only change must not
// drop the listing's category attributes.
func TestItemEditKeepsCategoryAttrs(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hasheeeddddw", Title: "Old", Price: 10, Seller: fakewallapop.UserHash,
		Attrs: map[string]string{"brand": "Volkswagen"},
	})
	h.must("", "item", "edit", it.Hash, "--title", "New")
	if got := h.fake.Items[it.Hash].Attrs["brand"]; got != "Volkswagen" {
		t.Fatalf("brand after title edit = %q, want Volkswagen", got)
	}
}

// Editing one field must leave the seller's shipping alone: Wallapop turns it
// off when the write carries no delivery block, and rejects the weight tier in
// the string form its own detail endpoint reports.
func TestItemEditKeepsShipping(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hasheeeddddk", Title: "Bike", Price: 10, Seller: fakewallapop.UserHash,
		CostConfig: "cost-1", Attrs: map[string]string{"brand": "Acme", "up_to_kg": "5.0"},
	})
	h.must("", "item", "edit", it.Hash, "--price", "20")
	got := h.fake.Items[it.Hash]
	if got.NoShipping || got.CostConfig != "cost-1" || got.MaxWeightKg == nil || *got.MaxWeightKg != 5.0 {
		t.Fatalf("shipping after a price edit: off=%v cost=%q maxWeight=%v", got.NoShipping, got.CostConfig, got.MaxWeightKg)
	}
	if got.Attrs["up_to_kg"] != "5.0" || got.Attrs["brand"] != "Acme" {
		t.Fatalf("attributes after a price edit = %v", got.Attrs)
	}
}

func TestItemEditKeepsShippingWithoutWeight(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hasheeeddddm", Title: "Bike", Price: 10, Seller: fakewallapop.UserHash,
		CostConfig: "cost-2",
	})
	h.must("", "item", "edit", it.Hash, "--price", "20")
	got := h.fake.Items[it.Hash]
	if got.NoShipping || got.CostConfig != "cost-2" || got.MaxWeightKg != nil {
		t.Fatalf("shipping after a price edit without weight: off=%v cost=%q maxWeight=%v", got.NoShipping, got.CostConfig, got.MaxWeightKg)
	}
}

func TestItemEditKeepsShippingOff(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddddj", Title: "Bike", Price: 10, Seller: fakewallapop.UserHash, NoShipping: true})
	r := h.must("", "item", "edit", it.Hash, "--price", "20")
	if !h.fake.Items[it.Hash].NoShipping {
		t.Fatal("a price edit turned shipping on")
	}
	var shown struct{ Shippable bool }
	decode(t, r.stdout, &shown)
	if shown.Shippable {
		t.Fatalf("shippable reported for a listing with shipping off: %s", r.stdout)
	}
}

func TestItemEditReplacesWholeGallery(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddddh", Title: "Bike", Price: 10, Seller: fakewallapop.UserHash, Images: 8})
	img := filepath.Join(h.home, "new.png")
	testPNG(t, img)
	h.must("", "item", "edit", it.Hash, "--image", img, "--image", img)
	if got := h.fake.Items[it.Hash].Images; got != 2 {
		t.Fatalf("gallery after replacement = %d pictures, want 2", got)
	}
}

// An edit resends the fields it is not changing, so those must come from the
// detail endpoint: a stale rendered page would revert the listing's title.
func TestItemEditDoesNotRevertToAStalePageTitle(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{
		Hash: "hasheeeddddq", Title: "Fresh", PageTitle: "Stale",
		Price: 10, Seller: fakewallapop.UserHash,
	})
	h.must("", "item", "edit", it.Hash, "--price", "50")
	if got := h.fake.Items[it.Hash].Title; got != "Fresh" {
		t.Fatalf("title after a price-only edit = %q, want Fresh", got)
	}
}

func TestItemEditForeignIsRefused(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(bike("hasheeeeeeff", 20))
	r := h.run("", "item", "edit", it.Hash, "--title", "Mine now")
	if r.code != 2 {
		t.Fatalf("exit %d, want 2: %s", r.code, r.stderr)
	}
	for _, rq := range h.fake.RequestsUnder("/api/v3/items/" + it.Hash) {
		if rq.Method == "PUT" {
			t.Fatal("PUT sent for another seller's item")
		}
	}
}

func TestItemEditNoChangesIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddaaa", Title: "Mine", Price: 5, Seller: fakewallapop.UserHash})
	r := h.run("", "item", "edit", it.Hash)
	if r.code != 2 {
		t.Fatalf("exit %d, want 2: %s", r.code, r.stderr)
	}
}

// The item already exists when picture2 fails. Keep its id in stdout so
// callers can recover without publishing a duplicate.
func TestItemGalleryFailureReturnsPublishedItem(t *testing.T) {
	for _, action := range []string{"create", "edit"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			img := filepath.Join(h.home, "gallery.png")
			testPNG(t, img)
			h.fake.PictureStatus = 500
			args := []string{"item", action}
			if action == "create" {
				args = append(args, "--title", "Bike", "--description", "Bike", "--price", "10", "--category", "17001", "--condition", "good")
			} else {
				it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddddz", Title: "Bike", Seller: fakewallapop.UserHash})
				args = append(args, it.Hash)
			}
			args = append(args, "--image", img, "--image", img)
			r := h.must("", args...)
			var item struct {
				Hash   string
				Images []string
			}
			decode(t, r.stdout, &item)
			if len(item.Hash) != 12 || len(item.Images) != 1 {
				t.Fatalf("missing published item or wrong gallery: %s", r.stdout)
			}
			if !strings.Contains(r.stderr, item.Hash) || !strings.Contains(r.stderr, "picture 2 failed") {
				t.Fatalf("missing recovery warning: %s", r.stderr)
			}
			if action == "create" && h.fake.CreateCalls != 1 {
				t.Fatalf("creates = %d", h.fake.CreateCalls)
			}
		})
	}
}

func TestItemEditExplicitCategoryControlsAttrs(t *testing.T) {
	h := newHarness(t)
	h.login()
	it := h.fake.AddItem(fakewallapop.Item{Hash: "hasheeeddddy", Title: "Bike", Seller: fakewallapop.UserHash})
	// Bikes accepts size; Cars accepts brand. The explicit leaf must win.
	h.must("", "item", "edit", it.Hash, "--category", "100", "--attr", "brand=Volkswagen")
	if got := h.fake.Items[it.Hash].Attrs["brand"]; got != "Volkswagen" {
		t.Fatalf("brand = %q", got)
	}
	for _, category := range []string{"0", "-1"} {
		r := h.run("", "item", "edit", it.Hash, "--category", category)
		if r.code != 2 {
			t.Fatalf("category %s: exit %d, stderr %s", category, r.code, r.stderr)
		}
	}
}

func TestDebugStepsMissingArguments(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{{"get"}, {"upload"}, {"upload", "/api/v3/steps"}} {
		r := h.run("", append([]string{"debug-steps"}, args...)...)
		if r.code != 2 {
			t.Fatalf("args %v: exit %d, stderr %s", args, r.code, r.stderr)
		}
	}
}

func TestDebugStepsPreservesJSONNumbers(t *testing.T) {
	h := newHarness(t)
	// Echo the actual HTTP body rather than decode it through float64.
	fake := h.fake.Config.Handler
	h.fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/steps" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, r.Body)
			return
		}
		fake.ServeHTTP(w, r)
	})
	h.login()
	payload := `{"id":9007199254740993}`
	file := filepath.Join(h.home, "payload.json")
	if err := os.WriteFile(file, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{payload}, {"--payload-file", file}} {
		r := h.must("", append([]string{"debug-steps"}, args...)...)
		if strings.TrimSpace(r.stdout) != payload {
			t.Fatalf("payload changed: %s", r.stdout)
		}
	}
}

func TestSearchWatchDeduplicatesRepeatedItemsWithinCheck(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.AddItem(bike("hashllllllll", 100))
	h.fake.SearchOrder = []string{"hashllllllll", "hashllllllll"}
	r := h.must("", "watch", "add", "search", "bici", "--name", "duplicates", "--emit-initial", "--format", "jsonl")
	if strings.Count(r.stdout, `"item.new"`) != 1 {
		t.Fatalf("duplicate events: %s", r.stdout)
	}
	r = h.must("", "watch", "check", "duplicates")
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("second check should be silent: %s", r.stdout)
	}
}

func TestItemReactivateReportsIncompleteOwnershipLookup(t *testing.T) {
	h := newHarness(t)
	h.login()
	h.fake.UserItemsPageSize = 1
	for i := 0; i < 51; i++ {
		h.fake.AddItem(fakewallapop.Item{Hash: fmt.Sprintf("%012d", i), Title: "Expired", Seller: fakewallapop.UserHash, Expired: true})
	}
	r := h.run("", "item", "reactivate", "000000000050")
	if r.code != 2 || !strings.Contains(r.stderr, "first 50 pages") {
		t.Fatalf("expected an explicit lookup cap, got exit %d stderr %q", r.code, r.stderr)
	}
	if n := len(h.fake.RequestsUnder("/api/v3/user/items")); n != 50 {
		t.Fatalf("expected bounded lookup of 50 pages, saw %d", n)
	}
	if n := len(h.fake.RequestsUnder("/api/v3/items/000000000050/reactivate")); n != 0 {
		t.Fatalf("incomplete ownership lookup must not write, saw %d requests", n)
	}
}
