package cli

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Microck/galleton/client"

	"github.com/Microck/wallapop-cli/internal/wallapop"
)

// galletonRelease is galleton.json from a Galleton release: the exact version
// and checksums the CLI may download. To upgrade, replace the file and the
// module version in go.mod together.
//
//go:embed galleton.json
var galletonRelease []byte

const (
	// providerName is Wallapop's entry in the shared Galleton. Session IDs
	// start with it too, because all programs share one set of IDs.
	providerName = "wallapop"
	proxyEnv     = "WALLAPOP_PROXY"
	// galletonDirEnv moves the CLI to a Galleton with its own state directory.
	galletonDirEnv = "WALLAPOP_GALLETON_DIR"
)

// provider tells Galleton how to renew a Wallapop session. Changing anything
// but proxy, the block settings or min_interval_ms makes every saved session
// unusable, because Galleton ties a credential to the definition it was
// imported under.
func (a *App) provider() (client.ProviderConfig, error) {
	def := map[string]any{
		"name":           providerName,
		"kind":           "http",
		"origins":        slices.Compact([]string{a.Client.WebBase, a.Client.APIBase}),
		"refresh_url":    a.Client.WebBase + "/api/auth/session",
		"refresh_method": "GET",
		"refresh_headers": map[string]string{
			"Accept":     "application/json",
			"X-DeviceOS": "0",
			"User-Agent": "wallapop-cli/galleton (+https://github.com/Microck/wallapop-cli)",
		},
		"response":                 map[string]any{"access_token_pointer": "/token", "require_set_cookie": true},
		"refresh_interval_seconds": 240,
		"refresh_before_seconds":   30,
		"timeout_seconds":          20,
		// CloudFront's 403 page means "try later". Without these, Galleton
		// would take it for a revoked session.
		"block_signatures": []map[string]any{
			{"status": []int{403}, "body_contains": "The request could not be satisfied"},
			{"status": []int{403}, "not_json": true},
		},
		// Without this, a block that no command sees would be retried within seconds.
		"block_pause_seconds": int(blockPause / time.Second),
		"min_interval_ms":     1000,
	}
	if a.proxy != "" {
		def["proxy"] = a.proxy // Galleton stores it encrypted.
	}
	return json.Marshal(def)
}

func galletonDir() (string, error) {
	if dir := os.Getenv(galletonDirEnv); dir != "" {
		return filepath.Abs(dir)
	}
	return client.DefaultDir()
}

// hasGalleton reports whether Galleton can hold a session for this user. If not,
// commands answer "not logged in" instead of downloading it to find that out. A
// directory that cannot be read counts as holding one, so that the command fails
// instead of taking a session for absent.
func (a *App) hasGalleton() bool {
	dir, err := galletonDir()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "api.token"))
	return !errors.Is(err, fs.ErrNotExist) || a.oldSessionDir() != ""
}

// galletonClient connects to the Galleton that all programs of the user share.
// The first use downloads it.
func (a *App) galletonClient(ctx context.Context) (*client.Client, error) {
	if a.sessionClient != nil {
		return a.sessionClient, nil
	}
	var release client.Release
	if err := json.Unmarshal(galletonRelease, &release); err != nil {
		return nil, err
	}
	provider, err := a.provider()
	if err != nil {
		return nil, err
	}
	dir, err := galletonDir()
	if err != nil {
		return nil, err
	}
	// Before Open, because that registers this command's proxy setting and lets
	// scheduled renewals use it.
	if old := a.oldSessionDir(); old != "" && !a.switchProxy && !a.keepsOldProxy(old) {
		return nil, &wallapop.Error{Kind: wallapop.KindGeneric, Msg: "cannot confirm that this command uses the proxy setting that saved sessions had before the upgrade, so nothing was sent. Check WALLAPOP_PROXY and `wallapop config get proxy`, then run `wallapop auth refresh` once to use the current setting from now on"}
	}
	c, err := client.Open(ctx, client.Options{
		Release: release, Dir: dir,
		Providers: []client.ProviderConfig{provider}, Replace: a.switchProxy,
	})
	if err != nil {
		return nil, err
	}
	a.sessionClient = c
	a.moveOldService(ctx)
	if a.moveErr = a.moveOldSessions(ctx); a.moveErr != nil {
		fmt.Fprintf(a.Stderr, "wallapop: %v\n", a.moveErr)
	}
	return c, nil
}

// managedSession is a TokenSource, not a second renewal implementation. Each
// token is obtained from Galleton; its daemon serializes renewal across CLI,
// watch, and MCP processes and durably saves rotated provider credentials.
type managedSession struct {
	mu          sync.Mutex
	id          string
	origin      string
	target      string
	cookie      string // import-only; discarded once Galleton accepts it
	replace     bool   // only an explicit auth login may replace a daemon session
	initialized bool
	client      *client.Client
	connect     func(context.Context) (*client.Client, error)
	redact      func(string)
	lastToken   string
	onReady     func() error
}

var errNoSession = &client.Error{Status: http.StatusNotFound, Code: "not_found", Message: "Session not found."}

func isNotFound(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (s *managedSession) initialize(ctx context.Context) error {
	if s.initialized {
		return nil
	}
	if s.client == nil {
		c, err := s.connect(ctx)
		if err != nil {
			return err
		}
		s.client = c
	}
	meta, err := s.client.Status(ctx, s.id)
	exists := err == nil
	if err != nil && !isNotFound(err) {
		return err
	}
	if exists && meta.Provider != providerName {
		return errors.New("the saved session belongs to another program")
	}
	if !exists || s.replace {
		if s.cookie == "" {
			return errNoSession
		}
		in := client.Credentials{
			Provider: providerName, CookieOrigin: s.origin,
			CookieHeader: wallapop.SessionCookieName + "=" + s.cookie,
		}
		if exists {
			in.Replace, in.ExpectedRevision = true, &meta.Revision
		}
		_, err = s.client.Connect(ctx, s.id, in)
		// Two processes can attempt the same first migration. Use the winner's;
		// never overwrite its possibly already-rotated credential.
		var apiErr *client.Error
		if !s.replace && errors.As(err, &apiErr) && apiErr.Code == "already_exists" {
			err = nil
		}
		if err != nil {
			return err
		}
	}
	s.cookie = ""
	s.initialized = true
	return nil
}

func (s *managedSession) AccessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accessToken(ctx)
}

func (s *managedSession) accessToken(ctx context.Context) (string, error) {
	if err := s.initialize(ctx); err != nil {
		return "", managedError(ctx, err)
	}
	h, err := s.client.Headers(ctx, s.id, s.target)
	if err != nil {
		return "", managedError(ctx, err)
	}
	// Do not forward Cookie or arbitrary daemon-supplied headers. Wallapop's
	// API transport needs only the short-lived bearer token for this origin.
	token, ok := strings.CutPrefix(h.Headers["Authorization"], "Bearer ")
	if !ok || token == "" {
		return "", managedError(ctx, errors.New("galleton did not return a bearer token"))
	}
	if s.redact != nil && token != s.lastToken {
		s.redact(token)
		s.lastToken = token
	}
	if s.onReady != nil {
		if err := s.onReady(); err != nil {
			return "", fmt.Errorf("galleton holds the session, but local migration could not be saved (retry the command): %w", err)
		}
		s.onReady = nil
	}
	return token, nil
}

func (s *managedSession) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.initialize(ctx); err != nil {
		return managedError(ctx, err)
	}
	if _, err := s.client.Refresh(ctx, s.id); err != nil {
		return managedError(ctx, err)
	}
	_, err := s.accessToken(ctx)
	return err
}

// LastRefresh is Galleton's last renewal of the session, zero when none.
func (s *managedSession) LastRefresh(ctx context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.initialize(ctx); err != nil {
		return time.Time{}, managedError(ctx, err)
	}
	meta, err := s.client.Status(ctx, s.id)
	if err != nil {
		return time.Time{}, managedError(ctx, err)
	}
	return meta.LastRefresh, nil
}

// managedError turns a Galleton error into the CLI's exit codes and advice.
// Nothing is retried here: an import or renewal may already have happened.
func managedError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var own *wallapop.Error
	if errors.As(err, &own) {
		return err
	}
	e := &wallapop.Error{Kind: wallapop.KindNetwork, Msg: err.Error()}
	var apiErr *client.Error
	if !errors.As(err, &apiErr) {
		return e
	}
	e.Status = apiErr.Status
	until := ""
	if at, err := time.Parse(time.RFC3339, apiErr.RetryAt); err == nil {
		until = " until " + at.Local().Format(time.RFC3339)
	}
	switch {
	case apiErr.Code == "provider_conflict":
		e.Kind = wallapop.KindGeneric
		e.Msg = "saved sessions renew through another proxy setting than this command uses. Run `wallapop auth refresh` to switch them to this one, or use the same WALLAPOP_PROXY or config proxy as before"
	// Wallapop answers a renewal of a dead session with an empty 200, which
	// Galleton reports as protocol_error and does not retry.
	case slices.Contains([]string{"reauth_required", "renewal_uncertain", "configuration_error", "protocol_error"}, apiErr.Code) || apiErr.Status == http.StatusNotFound:
		e.Kind = wallapop.KindAuth
		e.Msg = "the saved session no longer works. Run `wallapop auth login` with a fresh cookie export"
	case apiErr.Code == "provider_paused":
		e.Kind = wallapop.KindBlocked
		e.Msg = "session renewal is paused" + until + " after wallapop blocked a request. Wait for it to end before retrying"
	case apiErr.Code == "upstream_blocked":
		e.Kind = wallapop.KindBlocked
		e.Msg = "wallapop's bot protection refused the session renewal; the session was kept and renewal waits" + until
	case apiErr.Code == "retry_later":
		e.Retryable = true
		e.Msg = "the session could not be renewed right now and renewal waits" + until + "; nothing was lost"
	case apiErr.Status == http.StatusConflict:
		e.Kind = wallapop.KindAuth
		e.Msg = "another command changed this session at the same time; check it with `wallapop auth status --check`"
	default:
		e.Msg = "the session could not be renewed: " + apiErr.Error()
	}
	return e
}

// Namespace by credentials file as well as profile. Arbitrary profile names
// remain supported without colliding with other CLI homes sharing one daemon.
func (a *App) managedProfileID(profile string) string {
	path, err := filepath.Abs(a.Paths.CredentialsFile)
	if err != nil {
		path = filepath.Clean(a.Paths.CredentialsFile)
	}
	sum := sha256.Sum256([]byte(path + "\x00" + profile))
	return fmt.Sprintf("%s-%x", providerName, sum[:27])
}

func (a *App) bindManagedSession(id, cookie, deviceID string, replace bool, onReady func() error) {
	a.Client.Redact(cookie)
	a.managed = &managedSession{
		id: id, cookie: cookie, origin: a.Client.WebBase, target: a.Client.APIBase,
		replace: replace, onReady: onReady, redact: a.Client.Redact,
		connect: func(ctx context.Context) (*client.Client, error) {
			if cookie == "" && !a.hasGalleton() {
				return nil, errNoSession
			}
			return a.galletonClient(ctx)
		},
	}
	a.Session = wallapop.NewSession(a.Client, "", deviceID)
	a.Session.Delegate = a.managed
	a.Client.Tokens = a.Session
}

func (a *App) attachManagedSession() bool {
	// Preserve the existing ephemeral environment override. Importing it
	// silently would turn a non-persistent secret into persistent daemon state.
	if os.Getenv("WALLAPOP_SESSION_TOKEN") != "" {
		return false
	}
	s, ok := a.Creds.Profiles[a.Profile]
	if !ok || (s.GalletonID == "" && s.SessionCookie == "") {
		return false
	}
	id := s.GalletonID
	if id == "" {
		id = a.managedProfileID(a.Profile)
	}
	var persist func() error
	if s.GalletonID == "" || s.SessionCookie != "" {
		persist = func() error {
			old := a.Creds.Profiles[a.Profile]
			next := old
			next.GalletonID, next.SessionCookie = id, ""
			next.SessionExpires = time.Time{} // daemon metadata does not expose cookie expiry
			next.UpdatedAt = time.Now().UTC()
			a.Creds.Profiles[a.Profile] = next
			if err := a.saveCreds(); err != nil {
				a.Creds.Profiles[a.Profile] = old
				return err
			}
			return nil
		}
	}
	cookie := s.SessionCookie
	if s.GalletonID != "" {
		// A saved reference is authoritative, even if an older process left
		// a stale cookie behind. Only explicit login may recreate it.
		cookie = ""
	}
	a.bindManagedSession(id, cookie, s.DeviceID, false, persist)
	return true
}

func (a *App) managedLogin(cookie, deviceID string) {
	s := a.Creds.Profiles[a.Profile]
	id := s.GalletonID
	if id == "" {
		id = a.managedProfileID(a.Profile)
	}
	a.switchProxy = true
	a.bindManagedSession(id, cookie, deviceID, true, nil)
}

func (a *App) managedID() string {
	if a.managed != nil {
		return a.managed.id
	}
	return ""
}

func (a *App) refreshSession(ctx context.Context) error {
	if a.managed != nil {
		a.switchProxy = true
		return a.managed.Refresh(ctx)
	}
	_, err := a.Session.AccessToken(ctx)
	return err
}

func (a *App) forgetManagedProfile(ctx context.Context, profile string) error {
	s, ok := a.Creds.Profiles[profile]
	if !ok || !a.hasGalleton() {
		return nil
	}
	id := s.GalletonID
	if id == "" {
		// Also clean up a daemon import whose local migration write failed.
		id = a.managedProfileID(profile)
	}
	c, err := a.galletonClient(ctx)
	if err != nil {
		return managedError(ctx, err)
	}
	if a.moveErr != nil {
		// The session may still be in the old directory, and a later command
		// would move it here again.
		return errors.New("nothing was removed, because sessions of an older release could not be moved. Fix the problem above and retry")
	}
	if err := c.Forget(ctx, id); err != nil && !isNotFound(err) {
		return managedError(ctx, err)
	}
	return nil
}

// blockPause is how long session renewals stop after Wallapop's bot
// protection refused one of the CLI's own requests.
const blockPause = 15 * time.Minute

// pauseRenewals asks Galleton to stop renewing for blockPause after a block,
// so renewals do not keep knocking from the same address. Galleton saves the
// pause, so it outlives this process and a daemon restart. A command that
// never needed the session does not start Galleton just for this.
func (a *App) pauseRenewals(ctx context.Context) {
	a.pauseMu.Lock()
	defer a.pauseMu.Unlock()
	if a.sessionClient == nil || time.Now().Before(a.pausedUntil) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	pause, err := a.sessionClient.Pause(ctx, providerName, int(blockPause/time.Second))
	if err != nil || pause.PausedUntil == nil {
		fmt.Fprintf(a.Stderr, "wallapop: could not pause session renewals after the block: %v\n", err)
		return
	}
	a.pausedUntil = *pause.PausedUntil
	fmt.Fprintf(a.Stderr, "wallapop: session renewals are paused until %s so they do not add to the block\n", a.pausedUntil.Local().Format(time.RFC3339))
}
