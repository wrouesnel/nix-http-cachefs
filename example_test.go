package cachefs_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	cachefs "github.com/wrouesnel/nix-http-cachefs"
)

// printHandler is a minimal slog.Handler. Any handler works with WithLogger,
// including bridges to other logging systems, such as zap's zapslog.
type printHandler struct{}

func (printHandler) Enabled(context.Context, slog.Level) bool { return true }
func (printHandler) Handle(_ context.Context, r slog.Record) error {
	fmt.Println(r.Level, r.Message)
	return nil
}
func (h printHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h printHandler) WithGroup(string) slog.Handler      { return h }

// notFound is a transport for a cache that has nothing.
type notFound struct{}

func (notFound) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		Status: "404 Not Found", StatusCode: http.StatusNotFound,
		Body: http.NoBody, Request: r,
	}, nil
}

func ExampleWithLogger() {
	cache, _ := url.Parse("https://cache.example.org/")
	fsys, err := cachefs.New([]*url.URL{cache},
		cachefs.WithLogger(slog.New(printHandler{})),
		cachefs.WithStoreDirectory("/nix/store"),
		cachefs.WithTransport(notFound{}),
	)
	if err != nil {
		panic(err)
	}
	_, err = fsys.Open("/nix/store/s66mzxpvicwk07gjbjfw9izjfa797vsw-hello-2.12.1/bin/hello")
	fmt.Println(errors.Is(err, fs.ErrNotExist), strings.Contains(err.Error(), "404 Not Found"))
	// Output:
	// DEBUG HTTP request
	// DEBUG HTTP request
	// DEBUG cache lookup failed
	// true true
}
