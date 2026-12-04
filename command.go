package klaviyo

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
)

// checkCommand is klaviyo:check: it checks the cache store and reads the account the private key
// belongs to. It writes nothing to Klaviyo.
type checkCommand struct{}

func (checkCommand) Name() string { return "klaviyo:check" }

func (checkCommand) Description() string {
	return "Check the Klaviyo key and the cache store, and print the account ID"
}

func (checkCommand) Run(ctx context.Context, c *console.Console) error {
	client := From(ctx)
	cfg := client.Config()
	if !cfg.Enabled {
		return ErrDisabled
	}
	store := config.From(ctx).Cache.Store
	switch cache.From(ctx).Store().(type) {
	case cache.DiscardStore, *cache.DiscardStore:
		return fmt.Errorf("klaviyo: cache store `%s` keeps nothing, so the consent marks and debounce cannot work; set CACHE_STORE to a shared store, such as `database`", store)
	case *cache.MemoryStore:
		c.Warnf("Cache store `%s` only reaches this process, so a worker in another process sees no consent mark and no debounce. Set CACHE_STORE to a shared store, such as `database`.", store)
	case *cache.FailoverStore:
		c.Warnf("Cache store `%s` moves to another store during an outage, so a consent mark written there can be missed once the first store is back. Set CACHE_STORE to one shared store, such as `database`.", store)
	}
	res, err := client.call(ctx, cfg, http.MethodGet, "/api/accounts", nil, nil, http.StatusOK)
	if api, ok := errors.AsType[*APIError](err); ok && api.Status == http.StatusForbidden {
		c.Warn("Klaviyo accepted the key, but it has no accounts:read scope, so the account cannot be shown.")
		return nil
	}
	if err != nil {
		return err
	}
	var answer struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(res.Body, &answer) != nil || len(answer.Data) == 0 || answer.Data[0].ID == "" {
		return fmt.Errorf("%w (status %d)", ErrUnexpectedAnswer, res.Status)
	}
	c.Successf("The key works for Klaviyo account %s (API revision %s).", answer.Data[0].ID, cfg.Revision)
	return nil
}
