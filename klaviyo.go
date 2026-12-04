// Package klaviyo syncs profiles and events to Klaviyo from a Laravel Go application, and
// subscribes profiles to email and SMS with the consent the application collected.
package klaviyo

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	laravel "go.laravel.com"
)

// ErrDisabled is the error of a queued job that runs while sending is disabled, and of Send for a
// consent write while the kill switch is on.
var ErrDisabled = errors.New("klaviyo: sending is disabled")

// pinnedRevision is the Klaviyo API revision this version is written for.
const pinnedRevision = "2026-10-15"

// Config is the package's settings. Register reads them from the environment, then the configure
// functions given to New may change them.
type Config struct {
	// PrivateKey is the private API key: KLAVIYO_PRIVATE_API_KEY. It starts with pk_. Empty: the
	// package is not configured and sends nothing.
	PrivateKey string
	// Revision is the API revision sent with every request: KLAVIYO_API_REVISION, a date not
	// before the default, 2026-10-15.
	Revision string
	// BaseURL is the origin of Klaviyo's API: KLAVIYO_BASE_URL, default https://a.klaviyo.com.
	// It must use https; http is allowed for a loopback host only.
	BaseURL string
	// Enabled is the kill switch: KLAVIYO_ENABLED, default true. It is false whenever the key is
	// empty.
	Enabled bool
	// Timeout is the limit of one request to Klaviyo, from 1s to 30s. Default 10s.
	Timeout time.Duration

	// Connection is the queue connection of queued items: KLAVIYO_QUEUE_CONNECTION, empty for the
	// application's default connection.
	Connection string
	// Queue is the queue of queued items: KLAVIYO_QUEUE, empty for the connection's default.
	Queue string
	// RetryFor is how long a queued job may be retried, from 1m to 24h. Default 24h.
	RetryFor time.Duration
	// MaxErrors is the number of failed attempts after which a queued job fails for good. A wait
	// that Klaviyo asked for is not a failed attempt. Default 5.
	MaxErrors int
	// Backoff is the delay before the next attempt after a failed one, indexed by the attempt
	// number; the last entry repeats. A wait that Klaviyo asked for is an attempt too, so the
	// default is a single step: 5m.
	Backoff []time.Duration
	// Debounce is how long a queued profile waits for a newer one of the same profile:
	// KLAVIYO_DEBOUNCE, in whole seconds up to 1h and shorter than RetryFor. Default 0: off.
	Debounce time.Duration
}

// Package is the value to list in laravel.Options.Packages.
type Package struct{ configure []func(cfg *Config) }

// Client is the package's service in one application.
type Client struct {
	cfg    Config
	jitter func() time.Duration // the random part of a wait, 0 to 5s

	mu  sync.Mutex
	rec Recorder
}

// Recorder receives the items of Send and Queue instead of Klaviyo. It is the hook klaviyotest
// uses.
type Recorder interface {
	Record(item Item, queued bool)
}

// Fake installs r for this application: Send and Queue check and copy their items, hand them to r,
// and send, queue and mark nothing. It reports false when a recorder is already installed.
func (c *Client) Fake(r Recorder) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rec != nil {
		return false
	}
	c.rec = r
	return true
}

func (c *Client) recorder() Recorder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rec
}

// New returns the package. Each configure function changes the settings read from the environment.
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: slices.Clone(configure)}
}

// Register implements laravel.Package.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	draft := Config{
		PrivateKey: env.String("KLAVIYO_PRIVATE_API_KEY", ""),
		Revision:   env.String("KLAVIYO_API_REVISION", pinnedRevision),
		BaseURL:    env.String("KLAVIYO_BASE_URL", "https://a.klaviyo.com"),
		Enabled:    env.Bool("KLAVIYO_ENABLED", true),
		Timeout:    10 * time.Second,
		Connection: env.String("KLAVIYO_QUEUE_CONNECTION", ""),
		Queue:      env.String("KLAVIYO_QUEUE", ""),
		RetryFor:   24 * time.Hour,
		MaxErrors:  5,
		Backoff:    []time.Duration{5 * time.Minute},
		Debounce:   env.Value("KLAVIYO_DEBOUNCE", time.Duration(0), parseDuration),
	}
	for _, configure := range p.configure {
		configure(&draft)
	}
	cfg := draft
	cfg.Backoff = slices.Clone(draft.Backoff)
	if err := cfg.validate(); err != nil {
		return err
	}
	if cfg.PrivateKey == "" {
		if _, set := env.Lookup("KLAVIYO_ENABLED"); set && cfg.Enabled {
			return errors.New("KLAVIYO_ENABLED is true and the private key (KLAVIYO_PRIVATE_API_KEY) is empty: set the key, or remove KLAVIYO_ENABLED to run without Klaviyo")
		}
		cfg.Enabled = false
	}
	app.Services(&Client{cfg: cfg, jitter: func() time.Duration { return rand.N(5 * time.Second) }})
	app.Jobs(Sync{})
	app.Commands(checkCommand{})
	return nil
}

// parseDuration reads a duration such as 10s.
func parseDuration(value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, errors.New("isn't a duration such as 10s")
	}
	return d, nil
}

// validate returns the first setting that cannot work, named as the environment names it. It
// stores the base URL as its origin.
func (cfg *Config) validate() error {
	if cfg.PrivateKey != "" && !strings.HasPrefix(cfg.PrivateKey, "pk_") {
		return errors.New("the private key (KLAVIYO_PRIVATE_API_KEY) doesn't start with pk_: use a private API key, not the public key")
	}
	pinned, _ := time.Parse(time.DateOnly, pinnedRevision)
	if rev, err := time.Parse(time.DateOnly, cfg.Revision); err != nil {
		return fmt.Errorf("the API revision (KLAVIYO_API_REVISION) %q isn't a date such as %s", cfg.Revision, pinnedRevision)
	} else if rev.Before(pinned) {
		return fmt.Errorf("the API revision (KLAVIYO_API_REVISION) %s is older than %s, the revision this version is written for", cfg.Revision, pinnedRevision)
	}
	origin, err := baseURL(cfg.BaseURL)
	if err != nil {
		return err
	}
	cfg.BaseURL = origin
	switch {
	case cfg.Timeout < time.Second || cfg.Timeout > 30*time.Second:
		return fmt.Errorf("the request timeout (Config.Timeout) is %s: give a request 1s to 30s", cfg.Timeout)
	case cfg.RetryFor < time.Minute || cfg.RetryFor > 24*time.Hour:
		return fmt.Errorf("the retry window (Config.RetryFor) is %s: give a queued job 1m to 24h", cfg.RetryFor)
	case cfg.MaxErrors < 1:
		return fmt.Errorf("the error limit (Config.MaxErrors) is %d: a queued job must run at least once", cfg.MaxErrors)
	}
	for i, delay := range cfg.Backoff {
		if delay < 0 {
			return fmt.Errorf("the retry delay Config.Backoff[%d] is %s: a delay can't be negative", i, delay)
		}
	}
	if cfg.Debounce < 0 || cfg.Debounce > time.Hour || cfg.Debounce%time.Second != 0 {
		return fmt.Errorf("the debounce time (KLAVIYO_DEBOUNCE) is %s: use 0, or whole seconds up to 1h", cfg.Debounce)
	}
	if cfg.Debounce > 0 && cfg.Debounce >= cfg.RetryFor {
		// A debounced job waits that long before its first attempt, and the window counts from the push.
		return fmt.Errorf("the debounce time (KLAVIYO_DEBOUNCE) is %s and the retry window (Config.RetryFor) is %s: the debounce time must be shorter", cfg.Debounce, cfg.RetryFor)
	}
	return nil
}

// baseURL returns the origin of raw: scheme://host[:port]. The private key and personal data go
// to it, so it must use https, or http to this machine.
func baseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("the base URL (KLAVIYO_BASE_URL) isn't an origin such as https://a.klaviyo.com: leave out the path, query and user")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return "", errors.New("the base URL (KLAVIYO_BASE_URL) must use https, or http to a loopback host: the private key is sent to it")
	}
	return u.Scheme + "://" + u.Host, nil
}

// loopback reports whether host is this machine: localhost, 127.0.0.0/8 or ::1.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// From returns the client of the package that ctx's application installed.
// It panics if the application did not list the package.
func From(ctx context.Context) *Client {
	return laravel.ServicesOf[*Client](ctx)
}

// Config returns a copy of the client's settings.
func (c *Client) Config() Config {
	cfg := c.cfg
	cfg.Backoff = slices.Clone(c.cfg.Backoff)
	return cfg
}

var _ laravel.Package = (*Package)(nil)
