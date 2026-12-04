package klaviyo_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.laravel.com/cache"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// account is Klaviyo's answer to GET /api/accounts.
var account = httpclienttest.JSON(map[string]any{"data": []any{map[string]any{"type": "account", "id": "AbC123"}}})

const cacheLine = "CACHE_STORE"

func TestCheckCommand(t *testing.T) {
	t.Parallel()

	t.Run("listed", func(t *testing.T) {
		t.Parallel()
		client, _ := newApp(t, klaviyo.New())
		client.Command("list").AssertSuccessful().AssertOutputContains("klaviyo:check")
	})

	for name, env := range map[string]map[string]string{
		"no key":      nil,
		"kill switch": {"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests := newApp(t, klaviyo.New(), laraveltest.Env(env))
			client.Command("klaviyo:check").AssertExitCode(1).AssertErrorOutputContains(klaviyo.ErrDisabled.Error())
			requests.AssertNothingSent()
		})
	}

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(newSharedStore()))
		requests.Respond(apiURL, account)
		res := client.Command("klaviyo:check").AssertSuccessful().
			AssertErrorOutputContains("The key works for Klaviyo account AbC123 (API revision 2026-10-15).")
		if out := res.Stdout + res.Stderr; strings.Contains(out, cacheLine) || strings.Contains(out, testKey) {
			t.Errorf("output %q has a cache line or the key", out)
		}
		requests.AssertSentCount(1)
		req := requests.Sent()[0]
		if req.Method != "GET" || req.URL != "https://a.klaviyo.com/api/accounts" || len(req.Body) != 0 || req.Header.Get("Content-Type") != "" {
			t.Errorf("request %s %s, body %q, Content-Type %q; want GET /api/accounts with no body", req.Method, req.URL, req.Body, req.Header.Get("Content-Type"))
		}
		if req.Header.Get("Authorization") != "Klaviyo-API-Key "+testKey || req.Header.Get("revision") != "2026-10-15" {
			t.Errorf("request headers %v", req.Header)
		}
	})

	t.Run("401 that repeats the key", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(newSharedStore()))
		requests.Respond(apiURL, klaviyoError(401, "not_authenticated", "Incorrect key "+testKey))
		res := client.Command("klaviyo:check").AssertExitCode(1).AssertErrorOutputContains("klaviyo: Klaviyo answered 401")
		if out := res.Stdout + res.Stderr; strings.Contains(out, "SECRET-91zq") || strings.Contains(out, "Incorrect") {
			t.Errorf("output %q holds Klaviyo's text", out)
		}
	})

	t.Run("403", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(newSharedStore()))
		requests.Respond(apiURL, klaviyoError(403, "permission_denied", "no scope"))
		client.Command("klaviyo:check").AssertSuccessful().AssertErrorOutputContains("no accounts:read scope")
	})

	for name, answer := range map[string]httpclienttest.Answer{
		"429":            throttled("5"),
		"204":            httpclienttest.Status(204),
		"200 without ID": httpclienttest.JSON(map[string]any{"data": []any{}}),
		"200 empty ID":   httpclienttest.JSON(map[string]any{"data": []any{map[string]any{"type": "account"}}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(newSharedStore()))
			requests.Respond(apiURL, answer)
			client.Command("klaviyo:check").AssertExitCode(1)
			requests.AssertSentCount(1)
		})
	}

	t.Run("discard store", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(cache.DiscardStore{}))
		client.Command("klaviyo:check").AssertExitCode(1).AssertErrorOutputContains("keeps nothing").AssertErrorOutputContains(cacheLine)
		requests.AssertNothingSent()
	})

	t.Run("memory store", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials))
		requests.Respond(apiURL, account)
		res := client.Command("klaviyo:check").AssertSuccessful()
		out := res.Stderr
		warn, ok := strings.Index(out, "only reaches this process"), strings.Index(out, "account AbC123")
		if warn < 0 || ok < warn || !strings.Contains(out, cacheLine) {
			t.Errorf("output %q, want the warning naming CACHE_STORE, then the account", out)
		}
	})

	t.Run("failover store", func(t *testing.T) {
		t.Parallel()
		store := cache.NewFailoverStore(newSharedStore(), newSharedStore())
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(store))
		requests.Respond(apiURL, account)
		client.Command("klaviyo:check").AssertSuccessful().
			AssertErrorOutputContains("moves to another store during an outage").
			AssertErrorOutputContains(cacheLine).
			AssertErrorOutputContains("account AbC123")
	})

	t.Run("an attachment in the application defaults", func(t *testing.T) {
		t.Parallel()
		type seen struct {
			body        []byte
			contentType string
			length      int64
		}
		got := make(chan seen, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got <- seen{body, r.Header.Get("Content-Type"), r.ContentLength}
			w.Header().Set("Content-Type", "application/vnd.api+json")
			_, _ = io.WriteString(w, `{"data":[{"type":"account","id":"AbC123"}]}`)
		}))
		defer server.Close()
		client := loopbackApp(t, server.URL, withCache(newSharedStore()),
			httpDefaults(func(c *httpclient.Client) *httpclient.Client {
				return c.Attach("file", httpclient.AttachData([]byte("MARKER-4774ch"), "a.txt"))
			}))
		client.Command("klaviyo:check").AssertSuccessful()
		if r := <-got; len(r.body) != 0 || r.contentType != "" || r.length > 0 {
			t.Errorf("the GET has %d bytes (%q), Content-Type %q, length %d; want no body", len(r.body), r.body, r.contentType, r.length)
		}
	})

	t.Run("application defaults for the HTTP client", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(newSharedStore()),
			httpDefaults(func(c *httpclient.Client) *httpclient.Client {
				return c.Body([]byte("app default body"), "application/json").Header("Content-Type", "application/json")
			}))
		requests.Respond(apiURL, account)
		client.Command("klaviyo:check").AssertSuccessful()
		requests.AssertSentCount(1)
		if req := requests.Sent()[0]; len(req.Body) != 0 || req.Header.Get("Content-Type") != "" {
			t.Errorf("the GET has body %q and Content-Type %q, want neither", req.Body, req.Header.Get("Content-Type"))
		}
	})
}
