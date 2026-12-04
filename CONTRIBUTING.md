# Contributing

Run the checks CI runs before you open a pull request: `go mod tidy -diff`, `go vet ./...`,
`go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...`, `out=$(gofmt -l .) && test -z "$out"`
and `go test -race -count=1 ./...`. CI also checks that the package links no test package. The
tests use in-memory SQLite and local HTTP fakes. They need no services and no Klaviyo account, and
they never call Klaviyo.

- Each Go block in the README that runs on its own is also an `Example` in `example_test.go` or
  `klaviyotest/example_test.go`. Change both.
- Request bodies are written by hand from Klaviyo's OpenAPI file for the pinned revision. A change
  to a body changes its golden test in `item_test.go`, with the OpenAPI field names.
- No error text the package prints, log line it writes or delivery-event field that is serialised
  may hold text from Klaviyo's answer, the key, an email or a phone. The tests search for sentinel values; add a sentinel test for a new error path.
- Add a line to `CHANGELOG.md` under `## Unreleased`. Create that heading above the latest release if
  it is missing.
