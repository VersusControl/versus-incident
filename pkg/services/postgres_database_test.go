package services

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// isolatedPostgresDSN creates a database of its own on the test server named
// by TEST_POSTGRES_DSN and returns its address; the test skips without one.
// Other packages' tests drop and recreate the tables of the server's default
// database, so a test here that shared it could fail when they run at the
// same time. The database is dropped when the test ends.
func isolatedPostgresDSN(t *testing.T) string {
	t.Helper()
	server := os.Getenv("TEST_POSTGRES_DSN")
	if server == "" {
		t.Skip("TEST_POSTGRES_DSN not set; skipping postgres test")
	}
	target, err := url.Parse(server)
	if err != nil {
		t.Fatal("test server address is not a URL")
	}
	name := fmt.Sprintf("services_test_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(t.Context(), server)
	if err != nil {
		t.Fatal("cannot reach the test server")
	}
	defer admin.Close(context.Background())
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after every provider on it has closed.
	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), server)
		if err != nil {
			t.Errorf("drop %s: cannot reach the test server", name)
			return
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	target.Path = "/" + name
	return target.String()
}
