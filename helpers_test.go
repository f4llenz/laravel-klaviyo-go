package klaviyo_test

import (
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// Sentinels: none can occur in base64, in hex or in an English error message.
const testKey = "pk_SECRET-91zq~key"

// credentials is the environment of an application that sends.
var credentials = map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey}

// newApp boots an application with pkg installed and an HTTP fake that fails every request no
// test answers.
func newApp(t testing.TB, pkg *klaviyo.Package, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()

	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{pkg}}, with...)
	return client, httpclienttest.New(client).PreventStrayRequests()
}
