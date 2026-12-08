// Copyright 2020 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alloydbconn_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/alloydbconn/driver/pgxv4"
	"cloud.google.com/go/alloydbconn/driver/pgxv5"
	"cloud.google.com/go/alloydbconn/driver/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	skipPrivateIP = os.Getenv("ALLOYDB_SKIP_PRIVATE_IP") != ""

	// AlloyDB instance name, in the form of
	// projects/PROJECT_ID/locations/REGION_ID/clusters/CLUSTER_ID/instances/INSTANCE_ID
	alloydbInstanceName = os.Getenv("ALLOYDB_INSTANCE_NAME")
	// alloydbPSCInstanceName is the name of an instance configured to use PSC.
	// It is a separate instance because PSC does not currently allow PSA
	// attachments in the same cluster.
	alloydbPSCInstanceName = os.Getenv("ALLOYDB_PSC_INSTANCE_URI")
	// alloydbWriteEndpoint is the DNS name of a write endpoint configured on
	// the AlloyDB cluster.
	alloydbWriteEndpoint = os.Getenv("ALLOYDB_PSA_WRITE_ENDPOINT")
	// alloydbWriteEndpointTarget is the allowed target (a project, cluster, or
	// instance URI) that the write endpoint's TXT record must resolve to.
	// Write endpoint TXT records name the project by number, so a project
	// target must use the project number, e.g. projects/123456789.
	alloydbWriteEndpointTarget = os.Getenv("ALLOYDB_PSA_WRITE_ENDPOINT_TARGET")
	// Name of database user.
	alloydbUser = os.Getenv("ALLOYDB_USER")
	// Name of database IAM user.
	alloydbIAMUser = os.Getenv("ALLOYDB_IAM_USER")
	// Private IP address of the instance, used by the direct-connection tests.
	alloydbInstanceIP = os.Getenv("ALLOYDB_INSTANCE_IP")
	// Password for the database user; be careful when entering a password on the
	// command line (it may go into your terminal's history).
	alloydbPass = os.Getenv("ALLOYDB_PASS")
	// Name of the database to connect to.
	alloydbDB = os.Getenv("ALLOYDB_DB")
	// Name of universe domain.
	alloydbUniverseDomain = os.Getenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN")
)

func requireAlloyDBVars(t *testing.T) {
	t.Helper()
	switch "" {
	case alloydbInstanceName:
		t.Fatal("'ALLOYDB_INSTANCE_NAME' env var not set")
	case alloydbUser:
		t.Fatal("'ALLOYDB_USER' env var not set")
	case alloydbIAMUser:
		t.Fatal("'ALLOYDB_IAM_USER' env var not set")
	case alloydbPass:
		t.Fatal("'ALLOYDB_PASS' env var not set")
	case alloydbDB:
		t.Fatal("'ALLOYDB_DB' env var not set")
	}
}

func requirePrivateNetwork(t *testing.T) {
	t.Helper()
	if skipPrivateIP {
		t.Skip("skipping integration test requiring private network access (ALLOYDB_SKIP_PRIVATE_IP is set)")
	}
}

func requirePSCVars(t *testing.T) {
	t.Helper()
	if alloydbPSCInstanceName == "" {
		t.Fatal("'ALLOYDB_PSC_INSTANCE_URI' env var not set")
	}
}

func requireWriteEndpointVars(t *testing.T) {
	t.Helper()
	switch "" {
	case alloydbWriteEndpoint:
		t.Fatal("'ALLOYDB_PSA_WRITE_ENDPOINT' env var not set")
	case alloydbWriteEndpointTarget:
		t.Fatal("'ALLOYDB_PSA_WRITE_ENDPOINT_TARGET' env var not set")
	}
}

func requireDirectAlloyDBVars(t *testing.T) {
	t.Helper()
	switch "" {
	case alloydbInstanceIP:
		t.Fatal("'ALLOYDB_INSTANCE_IP' env var not set")
	case alloydbIAMUser:
		t.Fatal("'ALLOYDB_IAM_USER' env var not set")
	case alloydbDB:
		t.Fatal("'ALLOYDB_DB' env var not set")
	}
}

func TestPgxConnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}
	tcs := []struct {
		desc           string
		privateNetwork bool
		requireVars    func(*testing.T)
		f              func(ctx context.Context) (*pgxpool.Pool, func() error, error)
	}{
		{
			desc:           "private IP",
			privateNetwork: true,
			f: func(ctx context.Context) (*pgxpool.Pool, func() error, error) {
				return connectPgx(
					ctx, alloydbInstanceName,
					alloydbUser, alloydbPass, alloydbDB,
					alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
				)
			},
		},
		{
			desc: "public IP",
			f: func(ctx context.Context) (*pgxpool.Pool, func() error, error) {
				return connectPgxWithPublicIP(
					ctx, alloydbInstanceName,
					alloydbUser, alloydbPass, alloydbDB,
					alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
				)
			},
		},
		{
			desc:           "PSC",
			privateNetwork: true,
			requireVars:    requirePSCVars,
			f: func(ctx context.Context) (*pgxpool.Pool, func() error, error) {
				return connectPgxWithPSC(
					ctx, alloydbPSCInstanceName,
					alloydbUser, alloydbPass, alloydbDB,
					alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
				)
			},
		},
		{
			// Fails every dial to the instance's manual PSC DNS name, so the
			// connection can only be established by falling back to the
			// automatic PSC DNS name. The TLS handshake doubles as the
			// assertion: it only succeeds if the Dialer derived its SNI from
			// the endpoint it actually reached rather than from the manual
			// name it started with.
			//
			// The instance named by ALLOYDB_PSC_INSTANCE_URI must have an
			// automatic PSC DNS name, or there is nothing to fall back to.
			desc:           "PSC with automatic DNS fallback",
			privateNetwork: true,
			requireVars:    requirePSCVars,
			f: func(ctx context.Context) (*pgxpool.Pool, func() error, error) {
				// The manual PSC DNS name is whichever address the Dialer
				// tries first.
				var (
					mu     sync.Mutex
					manual string
				)
				failManualPSC := func(
					ctx context.Context, network, addr string,
				) (net.Conn, error) {
					mu.Lock()
					if manual == "" {
						manual = addr
					}
					isManual := addr == manual
					mu.Unlock()
					if isManual {
						return nil, fmt.Errorf(
							"simulated failure dialing manual PSC DNS name %v",
							addr,
						)
					}
					var d net.Dialer
					return d.DialContext(ctx, network, addr)
				}
				return connectPgxWithPSC(
					ctx, alloydbPSCInstanceName,
					alloydbUser, alloydbPass, alloydbDB,
					alloydbconn.WithDialFunc(failManualPSC),
					alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
				)
			},
		},
		{
			desc: "metadata exchange disabled",
			f: func(ctx context.Context) (*pgxpool.Pool, func() error, error) {
				return connectPgxWithPublicIP(
					ctx, alloydbInstanceName,
					alloydbUser, alloydbPass, alloydbDB,
					alloydbconn.WithOptOutOfAdvancedConnectionCheck(),
					alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
				)
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.privateNetwork {
				requirePrivateNetwork(t)
			}
			requireAlloyDBVars(t)
			if tc.requireVars != nil {
				tc.requireVars(t)
			}
			ctx := t.Context()
			pool, cleanup, err := tc.f(ctx)
			if err != nil {
				_ = cleanup()
				t.Fatal(err)
			}
			defer func() {
				pool.Close()
				// best effort
				_ = cleanup()
			}()

			var now time.Time
			err = pool.QueryRow(context.Background(), "SELECT NOW()").Scan(&now)
			if err != nil {
				t.Fatalf("QueryRow failed: %s", err)
			}
			t.Log(now)
		})
	}

}

// TestDatabaseSQLConnect uses the latest pgx driver under the hood
// We verify older versions separately below.
func TestDatabaseSQLConnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}
	tcs := []struct {
		desc           string
		privateNetwork bool
		f              func(instURI, user, pass, dbname string, opts ...alloydbconn.Option) (*sql.DB, func() error, error)
	}{
		{
			desc:           "private IP",
			privateNetwork: true,
			f:              connectDatabaseSQL,
		},
		{
			desc: "public IP",
			f:    connectDatabaseSQLWithPublicIP,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.privateNetwork {
				requirePrivateNetwork(t)
			}
			requireAlloyDBVars(t)
			db, cleanup, err := tc.f(
				alloydbInstanceName, alloydbUser, alloydbPass, alloydbDB,
				alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
			)
			if err != nil {
				_ = cleanup()
				t.Fatal(err)
			}
			defer func() {
				db.Close()
				// best effort
				_ = cleanup()
			}()

			var tt time.Time
			if err := db.QueryRow("SELECT NOW()").Scan(&tt); err != nil {
				t.Fatal(err)
			}
			t.Log(tt)
		})
	}
}

func TestDatabaseSQLConnectPGXV4(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}

	requireAlloyDBVars(t)

	cleanup, err := pgxv4.RegisterDriver("alloydb-v4",
		alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()),
		alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
	)
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(
		"alloydb-v4",
		fmt.Sprintf(
			// sslmode is disabled, because the Dialer will handle the SSL
			// connection instead.
			"host=%s user=%s password=%s dbname=%s sslmode=disable",
			alloydbInstanceName, alloydbUser, alloydbPass, alloydbDB,
		),
	)
	if err != nil {
		_ = cleanup()
		t.Fatal(err)
	}
	defer func() {
		db.Close()
		// best effort
		_ = cleanup()
	}()

	var tt time.Time
	if err := db.QueryRow("SELECT NOW()").Scan(&tt); err != nil {
		t.Fatal(err)
	}
	t.Log(tt)
}

func TestDatabaseSQLConnectPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}

	requireAlloyDBVars(t)

	cleanup, err := postgres.RegisterDriver("alloydb-postgres",
		alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()),
		alloydbconn.WithIAMAuthN(), alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
	)
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(
		"alloydb-postgres",
		fmt.Sprintf(
			// sslmode is disabled, because the Dialer will handle the SSL
			// connection instead.
			"host=%s user=%s dbname=%s sslmode=disable",
			alloydbInstanceName, alloydbIAMUser, alloydbDB,
		),
	)
	if err != nil {
		_ = cleanup()
		t.Fatal(err)
	}
	defer func() {
		db.Close()
		// best effort
		_ = cleanup()
	}()

	var tt time.Time
	if err := db.QueryRow("SELECT NOW()").Scan(&tt); err != nil {
		t.Fatal(err)
	}
	t.Log(tt)
}

func TestDatabaseSQLConnectPGXV5(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}

	requireAlloyDBVars(t)

	cleanup, err := pgxv5.RegisterDriver("alloydb-v5",
		alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()),
		alloydbconn.WithIAMAuthN(), alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
	)
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(
		"alloydb-v5",
		fmt.Sprintf(
			// sslmode is disabled, because the Dialer will handle the SSL
			// connection instead.
			"host=%s user=%s dbname=%s sslmode=disable",
			alloydbInstanceName, alloydbIAMUser, alloydbDB,
		),
	)
	if err != nil {
		_ = cleanup()
		t.Fatal(err)
	}
	defer func() {
		db.Close()
		// best effort
		_ = cleanup()
	}()

	var tt time.Time
	if err := db.QueryRow("SELECT NOW()").Scan(&tt); err != nil {
		t.Fatal(err)
	}
	t.Log(tt)
}

func TestDirectDatabaseSQLAutoIAMAuthN(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	requirePrivateNetwork(t)
	requireDirectAlloyDBVars(t)
	db, err := connectDirectDatabaseSQLAutoIAMAuthN(
		alloydbInstanceIP, alloydbIAMUser, alloydbDB,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var tt time.Time
	if err := db.QueryRow("SELECT NOW()").Scan(&tt); err != nil {
		t.Fatal(err)
	}
	t.Log(tt)
}

func TestDirectPGXAutoIAMAuthN(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	requirePrivateNetwork(t)
	requireDirectAlloyDBVars(t)
	db, err := connectDirectPGXPoolAutoIAMAuthN(
		context.Background(),
		alloydbInstanceIP, alloydbIAMUser, alloydbDB,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var tt time.Time
	if err := db.QueryRow(context.Background(), "SELECT NOW()").Scan(&tt); err != nil {
		t.Fatal(err)
	}
	t.Log(tt)
}

func TestAutoIAMAuthN(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	requireAlloyDBVars(t)
	tcs := []struct {
		desc         string
		opts         []alloydbconn.Option
		dialOpts     []alloydbconn.DialOption
		wantIAMAuthN bool
	}{
		{
			desc: "default behavior",
			opts: []alloydbconn.Option{
				alloydbconn.WithIAMAuthN(),
				alloydbconn.WithOptOutOfBuiltInTelemetry(),
				alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
			},
			wantIAMAuthN: true,
		},
		{
			desc: "dialer with IAM authn off, dial on",
			opts: []alloydbconn.Option{
				alloydbconn.WithOptOutOfBuiltInTelemetry(),
				alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
			},
			dialOpts: []alloydbconn.DialOption{
				alloydbconn.WithDialIAMAuthN(true),
			},
			wantIAMAuthN: true,
		},
		{
			desc: "dialer with IAM authn on, dial off",
			opts: []alloydbconn.Option{
				alloydbconn.WithIAMAuthN(),
				alloydbconn.WithOptOutOfBuiltInTelemetry(),
				alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
			},
			dialOpts: []alloydbconn.DialOption{
				alloydbconn.WithDialIAMAuthN(false),
			},
			wantIAMAuthN: false,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			ctx := context.Background()

			opts := append([]alloydbconn.Option{}, tc.opts...)
			opts = append(opts, alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()))
			d, err := alloydbconn.NewDialer(ctx, opts...)
			if err != nil {
				t.Fatalf("failed to init Dialer: %v", err)
			}

			var (
				password = "ignored"
				user     = alloydbIAMUser
			)
			if !tc.wantIAMAuthN {
				user = alloydbUser
				password = alloydbPass
			}
			dsn := fmt.Sprintf(
				"user=%s dbname=%s password=%s sslmode=disable",
				user, alloydbDB, password,
			)
			config, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("failed to parse pgx config: %v", err)
			}

			config.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return d.Dial(ctx, alloydbInstanceName, tc.dialOpts...)
			}

			conn, connErr := pgx.ConnectConfig(ctx, config)
			if connErr != nil {
				t.Fatalf("failed to connect: %s", connErr)
			}
			defer conn.Close(ctx)

			var tt time.Time
			if err := conn.QueryRow(context.Background(), "SELECT NOW()").Scan(&tt); err != nil {
				t.Fatal(err)
			}
			t.Log(tt)
		})
	}
}

func TestWriteEndpointReadWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration tests")
	}
	requirePrivateNetwork(t)
	requireAlloyDBVars(t)
	requireWriteEndpointVars(t)

	ctx := t.Context()
	pool, cleanup, err := connectPgx(
		ctx, alloydbWriteEndpoint,
		alloydbUser, alloydbPass, alloydbDB,
		// The write endpoint may point to an instance in any cluster of
		// the project, e.g. after a switchover to a secondary cluster, so
		// the target is typically a project URI using the project number.
		alloydbconn.WithDNSAllowedTargets(alloydbWriteEndpointTarget),
		alloydbconn.WithOptOutOfBuiltInTelemetry(),
		alloydbconn.WithUniverseDomain(alloydbUniverseDomain),
	)
	if err != nil {
		_ = cleanup()
		t.Fatal(err)
	}
	defer func() {
		pool.Close()
		_ = cleanup()
	}()

	_, err = pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS write_endpoint_e2e_test (
			id SERIAL PRIMARY KEY,
			val TEXT NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("CREATE TABLE failed: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DROP TABLE IF EXISTS write_endpoint_e2e_test")
	}()

	var insertedID int
	err = pool.QueryRow(
		ctx,
		"INSERT INTO write_endpoint_e2e_test (val) VALUES ($1) RETURNING id",
		"hello-write-endpoint",
	).Scan(&insertedID)
	if err != nil {
		t.Fatalf("INSERT failed: %v", err)
	}

	var gotVal string
	err = pool.QueryRow(
		ctx,
		"SELECT val FROM write_endpoint_e2e_test WHERE id = $1",
		insertedID,
	).Scan(&gotVal)
	if err != nil {
		t.Fatalf("SELECT failed: %v", err)
	}
	if gotVal != "hello-write-endpoint" {
		t.Fatalf("got %q, want %q", gotVal, "hello-write-endpoint")
	}
}
