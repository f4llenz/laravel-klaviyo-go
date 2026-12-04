package klaviyo_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

var defaultBackoff = []time.Duration{5 * time.Minute}

// startErr builds an application with pkg and env and returns the error of laravel.New.
func startErr(env map[string]string, pkg *klaviyo.Package) error {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(env),
		Packages: []laravel.Package{pkg},
	})
	return err
}

func TestDefaults(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New())
	got := klaviyo.From(client.Context()).Config()
	want := klaviyo.Config{
		Revision:  "2026-10-15",
		BaseURL:   "https://a.klaviyo.com",
		Enabled:   false,
		Timeout:   10 * time.Second,
		RetryFor:  24 * time.Hour,
		MaxErrors: 5,
		Backoff:   defaultBackoff,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Config() = %+v\nwant       %+v", got, want)
	}
}

func TestDefaultsWithKey(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New(), laraveltest.Env(credentials))
	got := klaviyo.From(client.Context()).Config()
	if !got.Enabled || got.PrivateKey != testKey || got.Revision != "2026-10-15" {
		t.Errorf("Config() = Enabled %v, Revision %q, want an enabled client at 2026-10-15 with the key", got.Enabled, got.Revision)
	}
}

func TestEnvironment(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New(), laraveltest.Env(map[string]string{
		"KLAVIYO_PRIVATE_API_KEY":  testKey,
		"KLAVIYO_API_REVISION":     "2027-01-15",
		"KLAVIYO_BASE_URL":         "http://127.0.0.1:9999/",
		"KLAVIYO_ENABLED":          "true",
		"KLAVIYO_QUEUE_CONNECTION": "database",
		"KLAVIYO_QUEUE":            "klaviyo",
		"KLAVIYO_DEBOUNCE":         "10s",
	}))
	got := klaviyo.From(client.Context()).Config()
	want := klaviyo.Config{
		PrivateKey: testKey,
		Revision:   "2027-01-15",
		BaseURL:    "http://127.0.0.1:9999",
		Enabled:    true,
		Timeout:    10 * time.Second,
		Connection: "database",
		Queue:      "klaviyo",
		RetryFor:   24 * time.Hour,
		MaxErrors:  5,
		Backoff:    defaultBackoff,
		Debounce:   10 * time.Second,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Config() = %+v\nwant       %+v", got, want)
	}
}

func TestEnabled(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"key", credentials, true},
		{"key, enabled true", map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "true"}, true},
		{"no key", nil, false},
		{"no key, enabled false", map[string]string{"KLAVIYO_ENABLED": "false"}, false},
		{"kill switch", map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := newApp(t, klaviyo.New(), laraveltest.Env(tc.env))
			if got := klaviyo.From(client.Context()).Config().Enabled; got != tc.want {
				t.Errorf("Enabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStartupChecks(t *testing.T) {
	t.Parallel()
	with := func(change func(cfg *klaviyo.Config)) *klaviyo.Package {
		return klaviyo.New(func(cfg *klaviyo.Config) {
			cfg.PrivateKey = testKey
			change(cfg)
		})
	}
	env := func(vars map[string]string) map[string]string {
		merged := map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey}
		for name, value := range vars {
			merged[name] = value
		}
		return merged
	}
	tests := []struct {
		name string
		env  map[string]string
		pkg  *klaviyo.Package
		want string // "" when the application starts
	}{
		{name: "key without pk_", env: map[string]string{"KLAVIYO_PRIVATE_API_KEY": "SECRET-91zq"}, want: "the private key (KLAVIYO_PRIVATE_API_KEY) doesn't start with pk_"},
		{name: "public key", env: map[string]string{"KLAVIYO_PRIVATE_API_KEY": "AbC123"}, want: "KLAVIYO_PRIVATE_API_KEY"},
		{name: "key without pk_, disabled", env: map[string]string{"KLAVIYO_PRIVATE_API_KEY": "SECRET-91zq", "KLAVIYO_ENABLED": "false"}, want: "KLAVIYO_PRIVATE_API_KEY"},
		{name: "key without pk_ by configure", pkg: klaviyo.New(func(cfg *klaviyo.Config) { cfg.PrivateKey = "sk_x" }), want: "KLAVIYO_PRIVATE_API_KEY"},
		{name: "key with pk_", env: env(nil)},

		{name: "enabled true without key", env: map[string]string{"KLAVIYO_ENABLED": "true"}, want: "KLAVIYO_ENABLED is true and the private key (KLAVIYO_PRIVATE_API_KEY) is empty"},
		{name: "enabled false without key", env: map[string]string{"KLAVIYO_ENABLED": "false"}},
		{name: "enabled unset without key", env: nil},
		{name: "enabled maybe", env: map[string]string{"KLAVIYO_ENABLED": "maybe"}, want: `config: KLAVIYO_ENABLED is set to "maybe", which isn't true or false`},

		{name: "revision pinned", env: env(map[string]string{"KLAVIYO_API_REVISION": "2026-10-15"})},
		{name: "revision later", env: env(map[string]string{"KLAVIYO_API_REVISION": "2027-01-15"})},
		{name: "revision v3", env: env(map[string]string{"KLAVIYO_API_REVISION": "v3"}), want: `the API revision (KLAVIYO_API_REVISION) "v3" isn't a date`},
		{name: "revision not a date", env: env(map[string]string{"KLAVIYO_API_REVISION": "2026-13-45"}), want: "KLAVIYO_API_REVISION"},
		{name: "revision a day early", env: env(map[string]string{"KLAVIYO_API_REVISION": "2026-10-14"}), want: "the API revision (KLAVIYO_API_REVISION) 2026-10-14 is older than 2026-10-15"},
		{name: "revision a year early", env: env(map[string]string{"KLAVIYO_API_REVISION": "2025-10-15"}), want: "KLAVIYO_API_REVISION"},
		{name: "revision beta", env: env(map[string]string{"KLAVIYO_API_REVISION": "2026-10-15.pre"}), want: "KLAVIYO_API_REVISION"},
		{name: "revision empty", pkg: with(func(cfg *klaviyo.Config) { cfg.Revision = "" }), want: "KLAVIYO_API_REVISION"},
		{name: "revision checked while disabled", env: map[string]string{"KLAVIYO_API_REVISION": "v3"}, want: "KLAVIYO_API_REVISION"},

		{name: "base URL https", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://klaviyo.example.com:8443"})},
		{name: "base URL localhost", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://localhost:1"})},
		{name: "base URL 127.0.0.1", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://127.0.0.1:1"})},
		{name: "base URL 127.1.2.3", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://127.1.2.3"})},
		{name: "base URL ::1", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://[::1]:1"})},
		{name: "base URL http elsewhere", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://example.com"}), want: "the base URL (KLAVIYO_BASE_URL) must use https"},
		{name: "base URL http proxy", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://proxy.example.com"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL http 10.0.0.1", env: env(map[string]string{"KLAVIYO_BASE_URL": "http://10.0.0.1"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL path", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://a.klaviyo.com/api"}), want: "the base URL (KLAVIYO_BASE_URL) isn't an origin"},
		{name: "base URL query", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://a.klaviyo.com?x=1"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL empty query", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://a.klaviyo.com?"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL fragment", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://a.klaviyo.com#x"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL user", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://user:pw@a.klaviyo.com"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL ftp", env: env(map[string]string{"KLAVIYO_BASE_URL": "ftp://a.klaviyo.com"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL without scheme", env: env(map[string]string{"KLAVIYO_BASE_URL": "a.klaviyo.com"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL without host", env: env(map[string]string{"KLAVIYO_BASE_URL": "https://:443"}), want: "KLAVIYO_BASE_URL"},
		{name: "base URL checked while disabled", env: map[string]string{"KLAVIYO_BASE_URL": "http://example.com"}, want: "KLAVIYO_BASE_URL"},

		{name: "timeout under 1s", pkg: with(func(cfg *klaviyo.Config) { cfg.Timeout = 999 * time.Millisecond }), want: "the request timeout (Config.Timeout) is 999ms"},
		{name: "timeout over 30s", pkg: with(func(cfg *klaviyo.Config) { cfg.Timeout = 30*time.Second + 1 }), want: "Config.Timeout"},
		{name: "timeout 1s", pkg: with(func(cfg *klaviyo.Config) { cfg.Timeout = time.Second })},
		{name: "timeout 30s", pkg: with(func(cfg *klaviyo.Config) { cfg.Timeout = 30 * time.Second })},

		{name: "retry for 59s", pkg: with(func(cfg *klaviyo.Config) { cfg.RetryFor = 59 * time.Second }), want: "the retry window (Config.RetryFor) is 59s"},
		{name: "retry for 24h1s", pkg: with(func(cfg *klaviyo.Config) { cfg.RetryFor = 24*time.Hour + time.Second }), want: "Config.RetryFor"},
		{name: "retry for 25h", pkg: with(func(cfg *klaviyo.Config) { cfg.RetryFor = 25 * time.Hour }), want: "Config.RetryFor"},
		{name: "retry for checked while disabled", pkg: klaviyo.New(func(cfg *klaviyo.Config) { cfg.RetryFor = time.Second }), want: "Config.RetryFor"},
		{name: "retry for 1m", pkg: with(func(cfg *klaviyo.Config) { cfg.RetryFor = time.Minute })},
		{name: "retry for 24h", pkg: with(func(cfg *klaviyo.Config) { cfg.RetryFor = 24 * time.Hour })},

		{name: "max errors 0", pkg: with(func(cfg *klaviyo.Config) { cfg.MaxErrors = 0 }), want: "the error limit (Config.MaxErrors) is 0"},
		{name: "max errors 1", pkg: with(func(cfg *klaviyo.Config) { cfg.MaxErrors = 1 })},

		{name: "negative backoff", pkg: with(func(cfg *klaviyo.Config) { cfg.Backoff = []time.Duration{time.Second, -time.Second} }), want: "Config.Backoff[1] is -1s"},
		{name: "zero backoff", pkg: with(func(cfg *klaviyo.Config) { cfg.Backoff = []time.Duration{0} })},
		{name: "no backoff", pkg: with(func(cfg *klaviyo.Config) { cfg.Backoff = nil })},
		{name: "four backoff steps", pkg: with(func(cfg *klaviyo.Config) {
			cfg.Backoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute}
		})},

		{name: "debounce 0", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "0"})},
		{name: "debounce 1s", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "1s"})},
		{name: "debounce 1h", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "1h"})},
		{name: "debounce 50ms", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "50ms"}), want: "the debounce time (KLAVIYO_DEBOUNCE) is 50ms"},
		{name: "debounce 500ms", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "500ms"}), want: "KLAVIYO_DEBOUNCE"},
		{name: "debounce 1500ms", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "1500ms"}), want: "the debounce time (KLAVIYO_DEBOUNCE) is 1.5s"},
		{name: "debounce 61m", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "61m"}), want: "KLAVIYO_DEBOUNCE"},
		{name: "debounce equal to RetryFor", pkg: with(func(cfg *klaviyo.Config) { cfg.Debounce, cfg.RetryFor = time.Minute, time.Minute }), want: "KLAVIYO_DEBOUNCE) is 1m0s and the retry window (Config.RetryFor) is 1m0s"},
		{name: "debounce above RetryFor", pkg: with(func(cfg *klaviyo.Config) { cfg.Debounce, cfg.RetryFor = 2*time.Minute, time.Minute }), want: "Config.RetryFor"},
		{name: "debounce under RetryFor", pkg: with(func(cfg *klaviyo.Config) { cfg.Debounce, cfg.RetryFor = 59*time.Second, time.Minute })},
		{name: "debounce negative", pkg: with(func(cfg *klaviyo.Config) { cfg.Debounce = -time.Second }), want: "KLAVIYO_DEBOUNCE"},
		{name: "debounce soon", env: env(map[string]string{"KLAVIYO_DEBOUNCE": "soon"}), want: `config: KLAVIYO_DEBOUNCE is set to "soon", which isn't a duration such as 10s`},
		{name: "debounce checked while disabled", env: map[string]string{"KLAVIYO_DEBOUNCE": "500ms"}, want: "KLAVIYO_DEBOUNCE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pkg := tc.pkg
			if pkg == nil {
				pkg = klaviyo.New()
			}
			err := startErr(tc.env, pkg)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("laravel.New: %v, want no error", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("laravel.New: %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestStartupErrorsHideTheKey(t *testing.T) {
	t.Parallel()
	for _, env := range []map[string]string{
		{"KLAVIYO_PRIVATE_API_KEY": "SECRET-91zq~key"},
		{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_BASE_URL": "http://example.com"},
	} {
		err := startErr(env, klaviyo.New())
		if err == nil || strings.Contains(err.Error(), "SECRET-91zq") {
			t.Errorf("laravel.New: %v, want an error without the key", err)
		}
	}
}

func TestStartupErrorNamesThePackage(t *testing.T) {
	t.Parallel()
	err := startErr(map[string]string{"KLAVIYO_PRIVATE_API_KEY": "sk_x"}, klaviyo.New())
	if err == nil || !strings.HasPrefix(err.Error(), "laravel: the package *klaviyo.Package: ") {
		t.Fatalf("laravel.New: %v, want the package's prefix", err)
	}
}

func TestBaseURLIsStoredAsItsOrigin(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"https://a.klaviyo.com/":       "https://a.klaviyo.com",
		"https://a.klaviyo.com":        "https://a.klaviyo.com",
		"HTTPS://a.klaviyo.com:443/":   "https://a.klaviyo.com:443",
		"http://localhost:8080/":       "http://localhost:8080",
		"http://[::1]:1":               "http://[::1]:1",
		"https://klaviyo.example.test": "https://klaviyo.example.test",
	}
	for raw, want := range tests {
		client, _ := newApp(t, klaviyo.New(), laraveltest.Env(map[string]string{"KLAVIYO_BASE_URL": raw}))
		if got := klaviyo.From(client.Context()).Config().BaseURL; got != want {
			t.Errorf("BaseURL for %q = %q, want %q", raw, got, want)
		}
	}
}

func TestConfigureOverridesEnvironment(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New(
		func(cfg *klaviyo.Config) { cfg.Queue, cfg.Debounce = "first", 5*time.Second },
		func(cfg *klaviyo.Config) {
			cfg.Queue = cfg.Queue + "-second"
			cfg.MaxErrors, cfg.Backoff, cfg.Timeout, cfg.RetryFor = 3, []time.Duration{10 * time.Second, time.Minute}, 5*time.Second, time.Hour
		},
	), laraveltest.Env(map[string]string{"KLAVIYO_QUEUE": "klaviyo", "KLAVIYO_DEBOUNCE": "10s"}))
	got := klaviyo.From(client.Context()).Config()
	if got.Queue != "first-second" || got.Debounce != 5*time.Second || got.MaxErrors != 3 || got.Timeout != 5*time.Second ||
		got.RetryFor != time.Hour || !slices.Equal(got.Backoff, []time.Duration{10 * time.Second, time.Minute}) {
		t.Errorf("Config() = %+v, want the callbacks' values, in order", got)
	}
}

func TestSettingsDoNotAlias(t *testing.T) {
	t.Parallel()

	t.Run("a callback that keeps the slice", func(t *testing.T) {
		t.Parallel()
		var kept *time.Duration
		client, _ := newApp(t, klaviyo.New(func(cfg *klaviyo.Config) { kept = &cfg.Backoff[0] }))
		*kept = time.Hour
		if got := klaviyo.From(client.Context()).Config().Backoff; !slices.Equal(got, defaultBackoff) {
			t.Errorf("Backoff = %v after the callback's write, want %v", got, defaultBackoff)
		}
	})

	t.Run("the caller's slice", func(t *testing.T) {
		t.Parallel()
		caller := []time.Duration{time.Second, time.Minute}
		client, _ := newApp(t, klaviyo.New(func(cfg *klaviyo.Config) { cfg.Backoff = caller }))
		caller[0] = time.Hour
		if got := klaviyo.From(client.Context()).Config().Backoff; !slices.Equal(got, []time.Duration{time.Second, time.Minute}) {
			t.Errorf("Backoff = %v after the caller's write, want [1s 1m0s]", got)
		}
	})

	t.Run("the copy Config returns", func(t *testing.T) {
		t.Parallel()
		client, _ := newApp(t, klaviyo.New())
		c := klaviyo.From(client.Context())
		got := c.Config()
		got.Backoff[0], got.MaxErrors = time.Hour, 1
		if again := c.Config(); !slices.Equal(again.Backoff, defaultBackoff) || again.MaxErrors != 5 {
			t.Errorf("Config() = %v, %d after a change to an earlier copy, want %v, 5", again.Backoff, again.MaxErrors, defaultBackoff)
		}
	})
}

func TestNewKeepsItsOwnCallbacks(t *testing.T) {
	t.Parallel()
	callbacks := []func(*klaviyo.Config){func(cfg *klaviyo.Config) { cfg.Queue = "klaviyo" }}
	pkg := klaviyo.New(callbacks...)
	callbacks[0] = func(cfg *klaviyo.Config) { cfg.Queue = "other" }
	client, _ := newApp(t, pkg)
	if got := klaviyo.From(client.Context()).Config().Queue; got != "klaviyo" {
		t.Errorf("Queue = %q after the caller replaced its callback, want klaviyo", got)
	}
}

func TestPackageReusedByTwoApplications(t *testing.T) {
	t.Parallel()
	pkg := klaviyo.New()
	first, _ := newApp(t, pkg, laraveltest.Env(map[string]string{"KLAVIYO_QUEUE": "first"}))
	second, _ := newApp(t, pkg, laraveltest.Env(map[string]string{"KLAVIYO_QUEUE": "second"}))
	a, b := klaviyo.From(first.Context()), klaviyo.From(second.Context())
	if a == b {
		t.Fatal("two applications share one *Client")
	}
	if a.Config().Queue != "first" || b.Config().Queue != "second" {
		t.Errorf("queues %q and %q, want first and second", a.Config().Queue, b.Config().Queue)
	}
}

func TestFromWithoutThePackage(t *testing.T) {
	t.Parallel()
	client := laraveltest.New(t, laravel.Options{})
	defer func() {
		msg, _ := recover().(string)
		if !strings.Contains(msg, "install the package that registers them") {
			t.Errorf("recover() = %q, want the framework's install message", msg)
		}
	}()
	klaviyo.From(client.Context())
}
