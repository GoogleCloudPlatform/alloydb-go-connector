// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package postgres_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"testing"
	"time"

	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/alloydbconn/driver/pgxv4"
	"cloud.google.com/go/alloydbconn/driver/pgxv5"
	"cloud.google.com/go/alloydbconn/driver/postgres"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// TestRegisteredDriverHonorsCallerContext verifies that a connection opened
// through sql.Open uses the caller's context when dialing, so a canceled or
// expired context releases the connection pool slot even when the AlloyDB
// Admin API never responds.
func TestRegisteredDriverHonorsCallerContext(t *testing.T) {
	const dsn = "host=projects/my-project/locations/my-region/clusters/my-cluster/instances/my-instance " +
		"user=test dbname=test sslmode=disable"

	drivers := []struct {
		name     string
		register func(string, ...alloydbconn.Option) (func() error, error)
	}{
		{"postgres", postgres.RegisterDriver},
		{"pgxv5", pgxv5.RegisterDriver},
		{"pgxv4", pgxv4.RegisterDriver},
	}
	modes := []struct {
		name    string
		wantErr error
	}{
		{"cancel", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	}

	for _, drv := range drivers {
		for _, mode := range modes {
			t.Run(drv.name+"/"+mode.name, func(t *testing.T) {
				// The fake Admin API blocks until the request context is
				// done or the test finishes.
				entered, release := make(chan struct{}, 1), make(chan struct{})
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-release:
						return nil, context.Canceled
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				})

				name := "alloydb-context-" + uuid.NewString()
				cleanup, err := drv.register(name,
					alloydbconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"})),
					alloydbconn.WithHTTPClient(&http.Client{Transport: transport}),
					alloydbconn.WithOptOutOfBuiltInTelemetry(),
				)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					close(release)
					if err := cleanup(); err != nil {
						t.Error(err)
					}
				})

				db, err := sql.Open(name, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := db.Close(); err != nil {
						t.Error(err)
					}
				})
				db.SetMaxOpenConns(1)

				var (
					ctx    context.Context
					cancel context.CancelFunc
				)
				if mode.name == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				} else {
					ctx, cancel = context.WithCancel(context.Background())
				}
				defer cancel()

				done := make(chan error, 1)
				go func() { done <- db.PingContext(ctx) }()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("PingContext returned before reaching the Admin API: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("PingContext did not reach the Admin API")
				}
				if mode.name == "cancel" {
					cancel()
				}

				// The Admin API is still blocked, so only the caller's
				// context can end the connection attempt.
				select {
				case err := <-done:
					if !errors.Is(err, mode.wantErr) {
						t.Fatalf("PingContext error = %v, want %v", err, mode.wantErr)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("connection attempt ignored the caller's context")
				}
				if stats := db.Stats(); stats.OpenConnections != 0 || stats.InUse != 0 {
					t.Fatalf("connection attempt retained a pool slot: %+v", stats)
				}
			})
		}
	}
}

// TestOpenConnector verifies the registered driver implements
// driver.DriverContext and that its connectors report the registered driver.
func TestOpenConnector(t *testing.T) {
	name := "alloydb-connector-" + uuid.NewString()
	cleanup, err := postgres.RegisterDriver(name,
		alloydbconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"})),
		alloydbconn.WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	})

	db, err := sql.Open(name, "host=projects/p/locations/r/clusters/c/instances/i user=test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})

	driverCtx, ok := db.Driver().(driver.DriverContext)
	if !ok {
		t.Fatalf("%T does not implement driver.DriverContext", db.Driver())
	}
	c, err := driverCtx.OpenConnector("host=projects/p/locations/r/clusters/c/instances/i user=test")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver() != db.Driver() {
		t.Fatalf("connector Driver() = %T, want the registered driver", c.Driver())
	}
	if _, err := driverCtx.OpenConnector("port=invalid"); err == nil {
		t.Fatal("OpenConnector accepted an invalid DSN")
	}
}
