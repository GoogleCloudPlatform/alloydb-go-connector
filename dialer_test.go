// Copyright 2021 Google LLC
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

package alloydbconn

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/connectors/apiv1alpha/connectorspb"
	"cloud.google.com/go/alloydbconn/errtype"
	"cloud.google.com/go/alloydbconn/internal/alloydb"
	"cloud.google.com/go/alloydbconn/internal/mock"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	alloydbadmin "cloud.google.com/go/alloydb/apiv1alpha"
	telv2 "cloud.google.com/go/alloydbconn/internal/tel/v2"
)

const testInstanceURI = "projects/my-project/locations/my-region/" +
	"clusters/my-cluster/instances/my-instance"

type stubTokenSource struct{}

func (stubTokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{}, nil
}

func TestDialerIncompatibleOptions(t *testing.T) {
	tcs := []struct {
		desc string
		opts []Option
	}{
		{
			desc: "opt out connection check doesn't work with IAM authn",
			opts: []Option{WithOptOutOfAdvancedConnectionCheck(), WithIAMAuthN()},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			_, err := NewDialer(context.Background(), tc.opts...)
			if err == nil {
				t.Fatalf("got = %v, want no error", err)
			}
		})
	}
}

func TestDialerCanConnectToInstance(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c

	// Run several tests to ensure the underlying shared buffer is properly
	// reset between connections.
	for i := range 10 {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			conn, err := d.Dial(ctx, testInstanceURI)
			if err != nil {
				t.Fatalf("expected Dial to succeed, but got error: %v", err)
			}
			defer conn.Close()
			data, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("expected ReadAll to succeed, got error %v", err)
			}
			if string(data) != "my-instance" {
				t.Fatalf("expected known response from the server, but got %v", string(data))
			}
		})
	}
}

func TestDialerPSC(t *testing.T) {
	tcs := []struct {
		desc           string
		instOpts       []mock.Option
		dialOpts       []DialOption
		dialFunc       func(cancel context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error)
		wantDialCounts int
		wantErrSubstrs []string
	}{
		{
			desc: "manual PSC succeeds without fallback",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, network, addr string) (net.Conn, error) {
					*dialCounts++
					if strings.Contains(addr, "manual.alloydb.goog") {
						return net.Dial(network, "127.0.0.1:5433")
					}
					return nil, fmt.Errorf("unexpected dial address: %v", addr)
				}
			},
			wantDialCounts: 1,
		},
		{
			desc: "manual PSC fails and falls back to PSC auto with dual-SAN cert",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, network, addr string) (net.Conn, error) {
					*dialCounts++
					if strings.Contains(addr, "manual.alloydb.goog") {
						return nil, errors.New("manual dial error")
					}
					if strings.Contains(addr, "auto.alloydb.goog") {
						return net.Dial(network, "127.0.0.1:5433")
					}
					return nil, fmt.Errorf("unexpected dial address: %v", addr)
				}
			},
			wantDialCounts: 2,
		},
		{
			desc: "handshake succeeds against auto endpoint with ServerName == autoAddr",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
				mock.WithPSCAuto("auto.alloydb.goog."),
				// Cert has only auto.alloydb.goog. SAN, ensuring TLS verification fails
				// if ServerName is not updated to autoAddr on fallback.
				mock.WithDNSNames("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, network, addr string) (net.Conn, error) {
					*dialCounts++
					if strings.Contains(addr, "manual.alloydb.goog") {
						return nil, errors.New("manual dial error")
					}
					if strings.Contains(addr, "auto.alloydb.goog") {
						return net.Dial(network, "127.0.0.1:5433")
					}
					return nil, fmt.Errorf("unexpected dial address: %v", addr)
				}
			},
			wantDialCounts: 2,
		},
		{
			desc: "instance missing manual PSC DNS name fails config check",
			instOpts: []mock.Option{
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, _, _ string) (net.Conn, error) {
					*dialCounts++
					return nil, errors.New("should not dial")
				}
			},
			wantDialCounts: 0,
			wantErrSubstrs: []string{`instance does not have IP of type "PSC"`},
		},
		{
			desc: "manual fails and no PSCAuto present returns original error",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, _, _ string) (net.Conn, error) {
					*dialCounts++
					return nil, errors.New("manual dial error")
				}
			},
			wantDialCounts: 1,
			wantErrSubstrs: []string{"manual dial error"},
		},
		{
			desc: "both manual and auto fail returns joined error",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, _, addr string) (net.Conn, error) {
					*dialCounts++
					if strings.Contains(addr, "manual.alloydb.goog") {
						return nil, errors.New("manual dial error")
					}
					return nil, errors.New("auto dial error")
				}
			},
			wantDialCounts: 2,
			wantErrSubstrs: []string{"manual dial error", "auto dial error"},
		},
		{
			desc: "non-PSC ip type fails without fallback",
			instOpts: []mock.Option{
				mock.WithPrivateIP("127.0.0.1"),
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPrivateIP()},
			dialFunc: func(_ context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, _, _ string) (net.Conn, error) {
					*dialCounts++
					return nil, errors.New("private ip dial error")
				}
			},
			wantDialCounts: 1,
			wantErrSubstrs: []string{"private ip dial error"},
		},
		{
			desc: "first dial canceled context does not attempt fallback",
			instOpts: []mock.Option{
				mock.WithPSC("manual.alloydb.goog."),
				mock.WithPSCAuto("auto.alloydb.goog."),
			},
			dialOpts: []DialOption{WithPSC()},
			dialFunc: func(cancel context.CancelFunc, dialCounts *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
				return func(_ context.Context, _, _ string) (net.Conn, error) {
					*dialCounts++
					cancel()
					return nil, context.Canceled
				}
			},
			wantDialCounts: 1,
			wantErrSubstrs: []string{"context canceled"},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			inst := mock.NewFakeInstance(
				"my-project", "my-region", "my-cluster", "my-instance",
				tc.instOpts...,
			)
			mc, url, cleanup := mock.HTTPClient(
				mock.InstanceGetSuccess(inst, 1),
				mock.CreateEphemeralSuccess(inst, 1),
			)
			stop := mock.StartServerProxy(t, inst)
			defer func() {
				stop()
				if err := cleanup(); err != nil {
					t.Fatalf("%v", err)
				}
			}()
			c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
				ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
			if err != nil {
				t.Fatalf("expected NewClient to succeed, but got error: %v", err)
			}

			var dialCounts int
			d, err := NewDialer(
				ctx,
				WithTokenSource(stubTokenSource{}),
				WithOptOutOfBuiltInTelemetry(),
				WithDialFunc(tc.dialFunc(cancel, &dialCounts)),
			)
			if err != nil {
				t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
			}
			d.client = c

			conn, err := d.Dial(ctx, testInstanceURI, tc.dialOpts...)
			if len(tc.wantErrSubstrs) > 0 {
				if err == nil {
					conn.Close()
					t.Fatalf("expected Dial to fail with substrings %v, but succeeded", tc.wantErrSubstrs)
				}
				for _, substr := range tc.wantErrSubstrs {
					if !strings.Contains(err.Error(), substr) {
						t.Fatalf("expected error %q to contain %q", err.Error(), substr)
					}
				}
			} else {
				if err != nil {
					t.Fatalf("expected Dial to succeed, but got error: %v", err)
				}
				defer conn.Close()
				data, err := io.ReadAll(conn)
				if err != nil {
					t.Fatalf("expected ReadAll to succeed, got error %v", err)
				}
				if string(data) != "my-instance" {
					t.Fatalf("expected known response from the server, but got %v", string(data))
				}
			}

			if dialCounts != tc.wantDialCounts {
				t.Fatalf("expected %d dial attempts, got %d", tc.wantDialCounts, dialCounts)
			}
		})
	}
}

func writeStaticInfo(t *testing.T, i mock.FakeAlloyDBInstance) io.Reader {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	pub := x509.MarshalPKCS1PublicKey(&key.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: pub})
	if pubPEM == nil {
		t.Fatal("public key encoding failed")
	}
	priv := x509.MarshalPKCS1PrivateKey(key)
	privPEM := pem.EncodeToMemory(
		&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: priv},
	)
	if privPEM == nil {
		t.Fatal("private key encoding failed")
	}

	static := map[string]any{}
	static["publicKey"] = string(pubPEM)
	static["privateKey"] = string(privPEM)
	info := make(map[string]any)
	info["ipAddress"] = "127.0.0.1" // "private" IP is localhost in testing
	chain, err := i.GeneratePEMCertificateChain(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	info["pemCertificateChain"] = chain
	info["caCert"] = chain[len(chain)-1] // CA cert is last in chain
	static[i.String()] = info

	data, err := json.Marshal(static)
	if err != nil {
		t.Fatal(err)
	}

	return bytes.NewReader(data)
}

func TestDialerWorksWithStaticConnectionInfo(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	stop := mock.StartServerProxy(t, inst)
	t.Cleanup(stop)

	staticPath := writeStaticInfo(t, inst)

	d, err := NewDialer(
		ctx,
		WithTokenSource(stubTokenSource{}),
		WithStaticConnectionInfo(staticPath),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}

	conn, err := d.Dial(ctx, testInstanceURI)
	if err != nil {
		t.Fatalf("expected Dial to succeed, but got error: %v", err)
	}
	defer conn.Close()

	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("expected ReadAll to succeed, got error %v", err)
	}
	if string(data) != "my-instance" {
		t.Fatalf("expected known response from the server, but got %v", string(data))
	}
}

func TestDialWithAdminAPIErrors(t *testing.T) {
	ctx := context.Background()
	mc, url, cleanup := mock.HTTPClient()
	defer func() {
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}
	d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c

	_, err = d.Dial(ctx, "bad-instance-name")
	var wantErr1 *errtype.ConfigError
	if !errors.As(err, &wantErr1) {
		t.Fatalf("when instance name is invalid, want = %T, got = %v", wantErr1, err)
	}

	// Refresh will fail because no API responses have been configured above.
	_, err = d.Dial(context.Background(), testInstanceURI)
	var wantErr2 *errtype.RefreshError
	if !errors.As(err, &wantErr2) {
		t.Fatalf("when API call fails, want = %T, got = %v", wantErr2, err)
	}
}

const testWriteEndpoint = "my-endpoint.global.alloydb-psa.goog"

// fakeNetResolver returns canned TXT records for any name.
type fakeNetResolver struct {
	mu      sync.Mutex
	records []string
	err     error
}

func (f *fakeNetResolver) LookupTXT(context.Context, string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.records, f.err
}

// set replaces the canned TXT records and lookup error.
func (f *fakeNetResolver) set(err error, records ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records, f.err = records, err
}

// testAllowedTarget allows the instances of the fake Admin API.
const testAllowedTarget = "projects/my-project"

// newTestDNSResolver returns a DNS resolver that looks up TXT records with r
// and allows the given targets, or testAllowedTarget if none are given.
func newTestDNSResolver(t *testing.T, r alloydb.NetResolver, targets ...string) alloydb.InstanceResolver {
	t.Helper()
	if len(targets) == 0 {
		targets = []string{testAllowedTarget}
	}
	a, err := alloydb.NewAllowlist(targets)
	if err != nil {
		t.Fatalf("NewAllowlist: %v", err)
	}
	return alloydb.NewDNSResolver(r, a)
}

// newDNSTestDialer creates a Dialer wired to a fake Admin API serving inst
// and a fake DNS resolver whose TXT record points at inst.
func newDNSTestDialer(t *testing.T, inst mock.FakeAlloyDBInstance) *Dialer {
	t.Helper()
	ctx := context.Background()
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	t.Cleanup(func() {
		stop()
		if err := cleanup(); err != nil {
			t.Errorf("%v", err)
		}
	})
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}
	d, err := NewDialer(ctx,
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
		WithDNSAllowedTargets(testAllowedTarget),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c
	d.resolver = newTestDNSResolver(t, &fakeNetResolver{records: []string{inst.String()}})
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestDialerCanConnectWithDNSName(t *testing.T) {
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
		mock.WithDNSNames(testWriteEndpoint),
	)
	d := newDNSTestDialer(t, inst)

	// Equivalent DNS spellings (trailing dot, uppercase) must resolve and
	// share a single cache entry: the fake Admin API only serves one refresh.
	for _, name := range []string{testWriteEndpoint, testWriteEndpoint + ".", "MY-ENDPOINT.Global.AlloyDB-PSA.goog"} {
		t.Run(name, func(t *testing.T) {
			conn, err := d.Dial(context.Background(), name)
			if err != nil {
				t.Fatalf("expected Dial to succeed, but got error: %v", err)
			}
			defer conn.Close()
			data, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("expected ReadAll to succeed, got error %v", err)
			}
			if string(data) != "my-instance" {
				t.Fatalf("expected known response from the server, but got %v", string(data))
			}
		})
	}

	d.lock.RLock()
	defer d.lock.RUnlock()
	if n := len(d.cache); n != 1 {
		t.Errorf("len(d.cache) = %d, want 1", n)
	}
}

func TestDialerWithDNSAllowedTargetsAcceptsInstanceURI(t *testing.T) {
	// A Dialer configured with WithDNSAllowedTargets must still accept a plain
	// instance URI and verify TLS against the instance IP rather than a DNS
	// SAN.
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	d := newDNSTestDialer(t, inst)

	conn, err := d.Dial(context.Background(), testInstanceURI)
	if err != nil {
		t.Fatalf("expected Dial to succeed, but got error: %v", err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("expected ReadAll to succeed, got error %v", err)
	}
	if string(data) != "my-instance" {
		t.Fatalf("expected known response from the server, but got %v", string(data))
	}
}

// newSwitchoverTestDialer creates a Dialer that checks DNS names on the given
// period and whose fake DNS resolver points testWriteEndpoint at inst1. The
// fake Admin API serves two refreshes for inst1 and one for inst2.
func newSwitchoverTestDialer(t *testing.T, period time.Duration) (
	d *Dialer, netRes *fakeNetResolver, inst1, inst2 mock.FakeAlloyDBInstance,
) {
	t.Helper()
	ctx := context.Background()
	inst1 = mock.NewFakeInstance(
		"my-project", "my-region-1", "my-cluster-1", "my-instance-1",
		mock.WithDNSNames(testWriteEndpoint),
	)
	inst2 = mock.NewFakeInstance(
		"my-project", "my-region-2", "my-cluster-2", "my-instance-2",
		mock.WithDNSNames(testWriteEndpoint),
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst1, 2),
		mock.CreateEphemeralSuccess(inst1, 2),
		mock.InstanceGetSuccess(inst2, 1),
		mock.CreateEphemeralSuccess(inst2, 1),
	)
	t.Cleanup(func() { _ = cleanup() })
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}
	d, err = NewDialer(ctx,
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
		WithDNSAllowedTargets(testAllowedTarget),
		WithFailoverPeriod(period),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	netRes = &fakeNetResolver{records: []string{inst1.String()}}
	d.client = c
	d.resolver = newTestDNSResolver(t, netRes)
	t.Cleanup(func() { _ = d.Close() })
	return d, netRes, inst1, inst2
}

// isClosedLocally reports whether conn was closed on the client side. A TLS
// connection rejects writes with net.ErrClosed once it has been closed.
func isClosedLocally(conn net.Conn) bool {
	_, err := conn.Write(nil)
	return errors.Is(err, net.ErrClosed)
}

// eventuallyClosed reports whether conn is closed on the client side within a
// few seconds. Watchers close connections in the background.
func eventuallyClosed(conn net.Conn) bool {
	return eventuallyClosedWithin(conn, 5*time.Second)
}

// eventuallyClosedWithin reports whether conn is closed on the client side
// within d.
func eventuallyClosedWithin(conn net.Conn, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if isClosedLocally(conn) {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

func TestDialerDNSNameChangeClosesConnections(t *testing.T) {
	// Evicting the connection info cache (e.g. after a refresh error) must
	// not detach earlier connections from the DNS name's watcher.
	ctx := context.Background()
	d, netRes, inst1, inst2 := newSwitchoverTestDialer(t, time.Millisecond)

	stop1 := mock.StartServerProxy(t, inst1)
	conn1, err := d.Dial(ctx, testWriteEndpoint)
	if err != nil {
		stop1()
		t.Fatalf("expected Dial to inst1 to succeed, got: %v", err)
	}
	defer conn1.Close()

	uri1, _ := alloydb.ParseInstURI(inst1.String())
	d.lock.RLock()
	c := d.cache[uri1]
	d.lock.RUnlock()
	d.removeCached(ctx, uri1, c, errors.New("refresh failed"))

	conn2, err := d.Dial(ctx, testWriteEndpoint)
	stop1()
	if err != nil {
		t.Fatalf("expected second Dial to inst1 to succeed, got: %v", err)
	}
	defer conn2.Close()

	netRes.set(nil, inst2.String())
	stop2 := mock.StartServerProxy(t, inst2)
	defer stop2()
	conn3, err := d.Dial(ctx, testWriteEndpoint)
	if err != nil {
		t.Fatalf("expected Dial to inst2 to succeed, got: %v", err)
	}
	defer conn3.Close()

	if !eventuallyClosed(conn1) {
		t.Error("expected conn1 (dialed before cache eviction) to be closed")
	}
	if !eventuallyClosed(conn2) {
		t.Error("expected conn2 (dialed after cache eviction) to be closed")
	}
	if isClosedLocally(conn3) {
		t.Error("expected conn3 to inst2 to stay open")
	}
	// Closing through the watcher must run the same bookkeeping as a close
	// by the caller.
	d.lock.RLock()
	c = d.cache[uri1]
	d.lock.RUnlock()
	if got := atomic.LoadUint64(c.openConns); got != 0 {
		t.Errorf("open connections to inst1 = %d, want 0", got)
	}
	if err := conn3.Close(); err != nil {
		t.Fatalf("expected conn3.Close to succeed, got: %v", err)
	}
	d.connsMu.Lock()
	tracked := len(d.conns)
	d.connsMu.Unlock()
	if tracked != 0 {
		t.Errorf("tracked connections after closing all conns = %d, want 0", tracked)
	}
}

// splitDNSResolver returns dialRecord for contexts tagged with dialCtxKey (used
// by Dial) and watchRecord for all other lookups (such as DNSWatcher.check,
// which derives its context from context.Background).
type splitDNSResolver struct {
	dialRecord  string
	watchRecord string
}

type dialCtxKey struct{}

func (s *splitDNSResolver) LookupTXT(ctx context.Context, _ string) ([]string, error) {
	if ctx.Value(dialCtxKey{}) != nil {
		return []string{s.dialRecord}, nil
	}
	return []string{s.watchRecord}, nil
}

func TestDialerConcurrentDNSFailoverDoesNotLeakTrackedConns(t *testing.T) {
	// If a DNS TXT record switches to another instance while Dial is in
	// progress, the watcher may close the new connection immediately upon
	// registration. That concurrent close must still untrack the connection
	// from d.conns rather than leaking it for the life of the Dialer.
	ctx := context.Background()
	d, _, inst1, inst2 := newSwitchoverTestDialer(t, time.Microsecond)
	d.resolver = newTestDNSResolver(t, &splitDNSResolver{
		dialRecord:  inst1.String(),
		watchRecord: inst2.String(),
	})
	stop1 := mock.StartServerProxy(t, inst1)
	defer stop1()

	// Seed the watcher with a connection to inst2 so check() continuously
	// polls the resolver while Dial registers new connections to inst1.
	uri2, err := alloydb.ParseInstURI(inst2.String())
	if err != nil {
		t.Fatalf("ParseInstURI: %v", err)
	}
	w, err := d.watchDomain(testWriteEndpoint)
	if err != nil {
		t.Fatalf("watchDomain: %v", err)
	}
	w.Add(nopConn{}, uri2)

	dialCtx := context.WithValue(ctx, dialCtxKey{}, true)
	dialAndAwaitClose := func() {
		for range 10 {
			conn, err := d.Dial(dialCtx, testWriteEndpoint)
			if err != nil {
				t.Errorf("concurrent Dial failed: %v", err)
				return
			}
			if !eventuallyClosed(conn) {
				_ = conn.Close()
				t.Error("expected watcher to close connection after DNS switchover")
				return
			}
		}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(dialAndAwaitClose)
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	d.connsMu.Lock()
	got := len(d.conns)
	d.connsMu.Unlock()
	if got != 0 {
		t.Fatalf("tracked connections after failover closes = %d, want 0", got)
	}
}

func TestDialerDNSNameToDisallowedTargetErrors(t *testing.T) {
	// When a DNS name's TXT record points to an instance outside the allowed
	// targets, Dial must fail, and the watcher must neither follow the record
	// nor close connections to the allowed instance.
	ctx := context.Background()
	d, netRes, inst1, inst2 := newSwitchoverTestDialer(t, time.Millisecond)
	d.resolver = newTestDNSResolver(t, netRes,
		"projects/my-project/locations/my-region-1/clusters/my-cluster-1")
	stop := mock.StartServerProxy(t, inst1)
	defer stop()

	conn, err := d.Dial(ctx, testWriteEndpoint)
	if err != nil {
		t.Fatalf("expected Dial to inst1 to succeed, got: %v", err)
	}
	defer conn.Close()

	netRes.set(nil, inst2.String())
	_, err = d.Dial(ctx, testWriteEndpoint)
	var cfgErr *errtype.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("want %T, got = %v", cfgErr, err)
	}
	if eventuallyClosedWithin(conn, 100*time.Millisecond) {
		t.Error("expected connection to the allowed instance to stay open")
	}
}

func TestDialerFailoverPeriodZeroDisablesWatching(t *testing.T) {
	ctx := context.Background()
	d, _, inst1, _ := newSwitchoverTestDialer(t, 0)
	stop := mock.StartServerProxy(t, inst1)
	defer stop()

	conn, err := d.Dial(ctx, testWriteEndpoint)
	if err != nil {
		t.Fatalf("expected Dial to succeed, got: %v", err)
	}
	defer conn.Close()

	d.domainsMu.Lock()
	defer d.domainsMu.Unlock()
	if len(d.domains) != 0 {
		t.Errorf("watched DNS names = %d, want 0", len(d.domains))
	}
}

func TestDialerWatchDomainAfterClose(t *testing.T) {
	// A Dial racing with Close must not start a watcher that Close missed.
	d := &Dialer{closed: make(chan struct{})}
	close(d.closed)
	_, err := d.watchDomain(testWriteEndpoint)
	if !errors.Is(err, ErrDialerClosed) {
		t.Fatalf("watchDomain() after Close: got = %v, want = %v", err, ErrDialerClosed)
	}
}

func TestDialerDNSNameRequiresMatchingCertSAN(t *testing.T) {
	// The server cert does not carry the write endpoint name, so TLS
	// verification against the DNS name must fail.
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	d := newDNSTestDialer(t, inst)

	_, err := d.Dial(context.Background(), testWriteEndpoint)
	var dialErr *errtype.DialError
	if !errors.As(err, &dialErr) {
		t.Fatalf("want %T, got = %v", dialErr, err)
	}
}

func TestDialerDNSNameErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("DNS names are rejected without WithDNSAllowedTargets", func(t *testing.T) {
		d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
		if err != nil {
			t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
		}
		defer d.Close()
		_, err = d.Dial(ctx, testWriteEndpoint)
		var cfgErr *errtype.ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("want %T, got = %v", cfgErr, err)
		}
	})

	t.Run("DNS lookup failure returns RefreshError", func(t *testing.T) {
		d, err := NewDialer(ctx,
			WithTokenSource(stubTokenSource{}),
			WithOptOutOfBuiltInTelemetry(),
			WithDNSAllowedTargets(testAllowedTarget),
		)
		if err != nil {
			t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
		}
		defer d.Close()
		d.resolver = newTestDNSResolver(t, &fakeNetResolver{err: errors.New("dns down")})
		_, err = d.Dial(ctx, testWriteEndpoint)
		var refErr *errtype.RefreshError
		if !errors.As(err, &refErr) {
			t.Fatalf("want %T, got = %v", refErr, err)
		}
	})
}

func TestWithDNSAllowedTargetsSelectsResolver(t *testing.T) {
	ctx := context.Background()
	d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if want := alloydb.NewURIResolver(); d.resolver != want {
		t.Errorf("default resolver = %T, want %T", d.resolver, want)
	}

	want := newTestDNSResolver(t, net.DefaultResolver)
	tcs := []struct {
		desc string
		opts []Option
	}{
		{
			desc: "WithDNSAllowedTargets",
			opts: []Option{WithDNSAllowedTargets(testAllowedTarget)},
		},
		{
			desc: "deprecated WithDNSResolver and WithDNSAllowedTargets",
			opts: []Option{WithDNSResolver(), WithDNSAllowedTargets(testAllowedTarget)}, //nolint:staticcheck // testing the deprecated option
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			opts := append([]Option{WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry()}, tc.opts...)
			d2, err := NewDialer(ctx, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer d2.Close()
			if !reflect.DeepEqual(d2.resolver, want) {
				t.Errorf("resolver = %v, want %v", d2.resolver, want)
			}
		})
	}
}

func TestDialWithUnavailableServerErrors(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	// Don't use the cleanup function. Because this test is about error
	// cases, API requests (started in two separate goroutines) will
	// sometimes succeed and clear the mock, and sometimes not.
	// This test is about error return values from Dial, not API interaction.
	mc, url, _ := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 2),
		mock.CreateEphemeralSuccess(inst, 2),
	)
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c

	_, err = d.Dial(ctx, testInstanceURI)
	var wantErr2 *errtype.DialError
	if !errors.As(err, &wantErr2) {
		t.Fatalf("when server proxy socket is unavailable, want = %T, got = %v", wantErr2, err)
	}
}

func TestDialerWithCustomDialFunc(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx,
		WithDialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("sentinel error")
		}),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c

	_, err = d.Dial(ctx, testInstanceURI)
	if !strings.Contains(err.Error(), "sentinel error") {
		t.Fatalf("want = sentinel error, got = %v", err)
	}
}

func TestDialerUserAgent(t *testing.T) {
	data, err := os.ReadFile("version.txt")
	if err != nil {
		t.Fatalf("failed to read version.txt: %v", err)
	}
	ver := strings.TrimSpace(string(data))
	want := "alloydb-go-connector/" + ver
	if want != userAgent {
		t.Errorf("embed version mismatched: want %q, got %q", want, userAgent)
	}
}

func TestDialerRemovesInvalidInstancesFromCache(t *testing.T) {
	// When a dialer attempts to retrieve connection info for a
	// non-existent instance, it should delete the instance from
	// the cache and ensure no background refresh happens (which would be
	// wasted cycles).
	d, err := NewDialer(context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithRefreshTimeout(time.Second),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	defer func(d *Dialer) {
		err := d.Close()
		if err != nil {
			t.Log(err)
		}
	}(d)

	// Populate instance map with connection info cache that will always fail.
	// This allows the test to verify the error case path invoking close.
	badInstanceName := "projects/bad/locations/bad/clusters/bad/instances/bad"
	tcs := []struct {
		desc string
		uri  string
		resp connectionInfoResp
		opts []DialOption
	}{
		{
			desc: "dialing a bad instance URI",
			uri:  badInstanceName,
			resp: connectionInfoResp{
				err: errors.New("connect info failed"),
			},
		},
		{
			desc: "specifying an invalid IP type",
			uri:  testInstanceURI,
			resp: connectionInfoResp{
				info: alloydb.ConnectionInfo{
					IPAddrs: map[string]string{
						// no public IP
						alloydb.PrivateIP: "10.0.0.1",
					},
					Expiration: time.Now().Add(time.Hour),
				},
			},
			opts: []DialOption{WithPublicIP()},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			// Manually populate the internal cache with a spy
			inst, _ := alloydb.ParseInstURI(tc.uri)
			spy := &spyConnectionInfoCache{
				connectInfoCalls: []connectionInfoResp{tc.resp},
			}
			d.cache[inst] = monitoredCache{
				connectionInfoCache: spy,
			}

			_, err = d.Dial(context.Background(), tc.uri, tc.opts...)
			if err == nil {
				t.Fatal("expected Dial to return error")
			}
			// Verify that the connection info cache was closed (to prevent
			// further failed refresh operations)
			if got, want := spy.CloseWasCalled(), true; got != want {
				t.Fatal("Close was not called")
			}

			// Now verify that bad connection name has been deleted from map.
			d.lock.RLock()
			_, ok := d.cache[inst]
			d.lock.RUnlock()
			if ok {
				t.Fatal("connection info was not removed from cache")
			}
		})
	}

}

func TestDialRefreshesExpiredCertificates(t *testing.T) {
	d, err := NewDialer(
		context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}

	sentinel := errors.New("connect info failed")
	inst := testInstanceURI
	cn, _ := alloydb.ParseInstURI(inst)
	spy := &spyConnectionInfoCache{
		connectInfoCalls: []connectionInfoResp{
			// First call returns expired certificate
			{
				info: alloydb.ConnectionInfo{
					Expiration: time.Now().Add(-10 * time.Hour),
				},
			},
			// Second call errors to validate error path
			{
				err: sentinel,
			},
		},
	}
	d.cache[cn] = monitoredCache{
		connectionInfoCache: spy,
	}

	_, err = d.Dial(context.Background(), inst)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected Dial to return sentinel error, instead got = %v", err)
	}

	// Verify that the cache was refreshed
	if got, want := spy.ForceRefreshWasCalled(), true; got != want {
		t.Fatal("ForceRefresh was not called")
	}

	// Verify that the connection info cache was closed (to prevent
	// further failed refresh operations)
	if got, want := spy.CloseWasCalled(), true; got != want {
		t.Fatal("Close was not called")
	}

	// Now verify that bad connection name has been deleted from map.
	d.lock.RLock()
	_, ok := d.cache[cn]
	d.lock.RUnlock()
	if ok {
		t.Fatal("bad instance was not removed from the cache")
	}
}

func TestDialerKeepsCacheWhenCallerContextEnds(t *testing.T) {
	// The connection info cache is shared by every caller dialing the same
	// instance. When a caller's context ends while it waits for connection
	// info, the dialer must not close the cache, since that would fail the
	// other callers too.
	d, err := NewDialer(context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	defer func() { _ = d.Close() }()

	tcs := []struct {
		desc  string
		calls []connectionInfoResp
	}{
		{
			desc:  "initial connection info",
			calls: []connectionInfoResp{{err: context.Canceled}},
		},
		{
			desc: "connection info after expired certificate",
			calls: []connectionInfoResp{
				{info: alloydb.ConnectionInfo{
					Expiration: time.Now().Add(-10 * time.Hour),
				}},
				{err: context.Canceled},
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			inst, _ := alloydb.ParseInstURI(testInstanceURI)
			spy := &spyConnectionInfoCache{connectInfoCalls: tc.calls}
			d.lock.Lock()
			d.cache[inst] = monitoredCache{connectionInfoCache: spy}
			d.lock.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := d.Dial(ctx, testInstanceURI)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want = %v, got = %v", context.Canceled, err)
			}
			if spy.CloseWasCalled() {
				t.Fatal("Close was called, want cache left open")
			}
			d.lock.RLock()
			_, ok := d.cache[inst]
			d.lock.RUnlock()
			if !ok {
				t.Fatal("cache was removed, want cache kept")
			}
		})
	}
}

func TestDialerCallerContextDoesNotFailConcurrentDial(t *testing.T) {
	// An Admin API that never answers keeps the first refresh in flight, so
	// both Dial calls below wait on the same refresh-ahead cache.
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-done:
			}
		},
	))
	defer srv.Close()
	defer close(done)

	ctx := context.Background()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx,
		option.WithHTTPClient(srv.Client()),
		option.WithEndpoint(srv.URL),
	)
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}
	d, err := NewDialer(ctx,
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
		WithRefreshTimeout(time.Minute),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	defer func() { _ = d.Close() }()
	d.client = c

	const longTimeout = time.Second
	longErr := make(chan error, 1)
	var longElapsed time.Duration
	go func() {
		ctx, cancel := context.WithTimeout(ctx, longTimeout)
		defer cancel()
		start := time.Now()
		_, err := d.Dial(ctx, testInstanceURI)
		longElapsed = time.Since(start)
		longErr <- err
	}()

	// Give the long Dial time to start waiting on the cache, then start and
	// abandon a short Dial for the same instance.
	time.Sleep(50 * time.Millisecond)
	shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := d.Dial(shortCtx, testInstanceURI); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short Dial: want = %v, got = %v", context.DeadlineExceeded, err)
	}

	err = <-longErr
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("long Dial: want = %v, got = %v", context.DeadlineExceeded, err)
	}
	// Allow for the 50ms head start and some scheduling slack.
	if floor := longTimeout - 100*time.Millisecond; longElapsed < floor {
		t.Fatalf("long Dial returned after %v, want at least %v", longElapsed, floor)
	}
}

type connectionInfoResp struct {
	info alloydb.ConnectionInfo
	err  error
}

type spyConnectionInfoCache struct {
	mu                    sync.Mutex
	connectInfoIndex      int
	connectInfoCalls      []connectionInfoResp
	closed                bool
	forceRefreshWasCalled bool
	// embed interface to avoid having to implement irrelevant methods
	connectionInfoCache
}

func (s *spyConnectionInfoCache) ConnectionInfo(context.Context) (alloydb.ConnectionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.connectInfoCalls[s.connectInfoIndex]
	s.connectInfoIndex++
	return res.info, res.err
}

func (s *spyConnectionInfoCache) ForceRefresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forceRefreshWasCalled = true
}

func (s *spyConnectionInfoCache) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *spyConnectionInfoCache) CloseWasCalled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *spyConnectionInfoCache) ForceRefreshWasCalled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forceRefreshWasCalled
}

func TestDialerSupportsOneOffDialFunction(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx,
		WithDialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("sentinel error")
		}),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c
	defer func() {
		if err := d.Close(); err != nil {
			t.Log(err)
		}
		_ = cleanup()
	}()

	sentinelErr := errors.New("dial func was called")
	f := func(context.Context, string, string) (net.Conn, error) {
		return nil, sentinelErr
	}

	_, err = d.Dial(ctx, testInstanceURI, WithOneOffDialFunc(f))
	if !errors.Is(err, sentinelErr) {
		t.Fatal("one-off dial func was not called")
	}
}

func TestDialerCloseReportsFriendlyError(t *testing.T) {
	d, err := NewDialer(
		context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	_, err = d.Dial(context.Background(), testInstanceURI)
	if !errors.Is(err, ErrDialerClosed) {
		t.Fatalf("want = %v, got = %v", ErrDialerClosed, err)
	}

	// Ensure multiple calls to close don't panic
	_ = d.Close()

	_, err = d.Dial(context.Background(), testInstanceURI)
	if !errors.Is(err, ErrDialerClosed) {
		t.Fatalf("want = %v, got = %v", ErrDialerClosed, err)
	}
}

func TestDialerClose(t *testing.T) {
	d, err := NewDialer(
		context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatal(err)
	}
	inst, _ := alloydb.ParseInstURI(testInstanceURI)
	d.metricRecorders[inst] = &mockMetricRecorder{shutdownErr: errors.New("sorry")}

	err = d.Close()

	if err != nil {
		t.Fatalf("expected no error, got = %v", err)
	}
}

// TestDialerWithUniverseDomainOption verifies NewDialer succeeds when WithUniverseDomain is used.
func TestDialerWithUniverseDomainOption(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance("my-project", "my-region", "my-cluster", "my-instance")
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx,
		option.WithHTTPClient(mc),
		option.WithEndpoint(url),
		option.WithUniverseDomain("my-universe.cloud"),
	)
	if err != nil {
		t.Fatalf("expected NewClient to succeed, got: %v", err)
	}
	d, err := NewDialer(
		ctx,
		WithTokenSource(stubTokenSource{}),
		WithUniverseDomain("my-universe.cloud"),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, got: %v", err)
	}
	d.client = c
	conn, err := d.Dial(ctx, testInstanceURI)
	if err != nil {
		t.Fatalf("expected Dial to succeed, got: %v", err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("expected ReadAll to succeed, got: %v", err)
	}
	if string(data) != "my-instance" {
		t.Fatalf("expected known response 'my-instance', got %v", string(data))
	}
}

// TestDialerWithUniverseDomainEnvVar verifies NewDialer resolves the domain via GOOGLE_CLOUD_UNIVERSE_DOMAIN.
func TestDialerWithUniverseDomainEnvVar(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "sovereign-cloud.de")
	inst := mock.NewFakeInstance("my-project", "my-region", "my-cluster", "my-instance")
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx,
		option.WithHTTPClient(mc),
		option.WithEndpoint(url),
		option.WithUniverseDomain("sovereign-cloud.de"),
	)
	if err != nil {
		t.Fatalf("expected NewClient to succeed, got: %v", err)
	}
	d, err := NewDialer(
		ctx,
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, got: %v", err)
	}
	d.client = c
	conn, err := d.Dial(ctx, testInstanceURI)
	if err != nil {
		t.Fatalf("expected Dial to succeed, got: %v", err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("expected ReadAll to succeed, got: %v", err)
	}
	if string(data) != "my-instance" {
		t.Fatalf("expected known response 'my-instance', got %v", string(data))
	}
}

// TestDialerBuiltInTelemetryUniverseDomain verifies that the built-in metric
// client is only created for the default universe when telemetry is enabled.
func TestDialerBuiltInTelemetryUniverseDomain(t *testing.T) {
	tcs := []struct {
		desc        string
		envUD       string
		opts        []Option
		wantEnabled bool
	}{
		{
			desc:        "default universe",
			wantEnabled: true,
		},
		{
			desc:        "explicit default universe",
			opts:        []Option{WithUniverseDomain("googleapis.com")},
			wantEnabled: true,
		},
		{
			desc: "opted out of telemetry",
			opts: []Option{WithOptOutOfBuiltInTelemetry()},
		},
		{
			desc: "TPC universe option",
			opts: []Option{WithUniverseDomain("my-universe.cloud")},
		},
		{
			desc:  "TPC universe env var",
			envUD: "sovereign-cloud.de",
		},
		{
			desc:  "TPC universe option takes precedence over env var",
			envUD: "googleapis.com",
			opts:  []Option{WithUniverseDomain("my-universe.cloud")},
		},
		{
			desc:        "default universe option takes precedence over env var",
			envUD:       "sovereign-cloud.de",
			opts:        []Option{WithUniverseDomain("googleapis.com")},
			wantEnabled: true,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.envUD)
			ctx := context.Background()
			opts := append([]Option{WithTokenSource(stubTokenSource{})}, tc.opts...)
			d, err := NewDialer(ctx, opts...)
			if err != nil {
				t.Fatalf("expected NewDialer to succeed, got: %v", err)
			}
			defer d.Close()

			if gotEnabled := d.mClient != nil; gotEnabled != tc.wantEnabled {
				t.Fatalf("metric client created = %v, want = %v", gotEnabled, tc.wantEnabled)
			}
			if d.disableBuiltInMetrics == tc.wantEnabled {
				t.Fatalf("disableBuiltInMetrics = %v, want = %v",
					d.disableBuiltInMetrics, !tc.wantEnabled)
			}
			inst, err := alloydb.ParseInstURI(testInstanceURI)
			if err != nil {
				t.Fatalf("failed to parse instance URI: %v", err)
			}
			mr := d.metricRecorder(ctx, inst)
			_, isNull := mr.(telv2.NullMetricRecorder)
			if isNull == tc.wantEnabled {
				t.Fatalf("metric recorder = %T, want enabled = %v", mr, tc.wantEnabled)
			}
		})
	}
}

type mockMetricRecorder struct {
	mu          sync.Mutex
	gotAttrs    telv2.Attributes
	shutdownErr error
}

func (m *mockMetricRecorder) Shutdown(context.Context) error                              { return m.shutdownErr }
func (m *mockMetricRecorder) RecordBytesRxCount(context.Context, int64, telv2.Attributes) {}
func (m *mockMetricRecorder) RecordBytesTxCount(context.Context, int64, telv2.Attributes) {}
func (m *mockMetricRecorder) RecordDialLatency(context.Context, int64, telv2.Attributes)  {}
func (m *mockMetricRecorder) RecordOpenConnection(context.Context, telv2.Attributes)      {}
func (m *mockMetricRecorder) RecordClosedConnection(context.Context, telv2.Attributes)    {}
func (m *mockMetricRecorder) RecordRefreshCount(context.Context, telv2.Attributes)        {}
func (m *mockMetricRecorder) RecordDialCount(_ context.Context, a telv2.Attributes) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gotAttrs = a
}

func (m *mockMetricRecorder) Verify(t *testing.T, wantAttrs telv2.Attributes) {
	for range 10 {
		m.mu.Lock()
		gotAttrs := m.gotAttrs
		m.mu.Unlock()
		if gotAttrs == wantAttrs {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	t.Fatalf("got = %v, want = %v", m.gotAttrs, wantAttrs)
}

func TestDialerDialMetrics(t *testing.T) {
	u, _ := alloydb.ParseInstURI(testInstanceURI)
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		u.Project(), u.Region(), u.Cluster(), u.Name(),
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx, WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	mockRecorder := &mockMetricRecorder{}
	d.metricRecorders[u] = mockRecorder
	d.client = c
	d.userAgent = "some-ua"

	conn, err := d.Dial(ctx, u.URI())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	wantAttrs := telv2.Attributes{
		UserAgent:   "some-ua",
		IAMAuthN:    false,
		CacheHit:    false,
		DialStatus:  "success",
		RefreshType: "refresh_ahead",
	}
	mockRecorder.Verify(t, wantAttrs)
}

// openConnsRecorder mimics the cumulative, non-monotonic sum the OTel SDK
// keeps for the open_connections up/down counter, so that a decrement
// arriving before its matching increment shows up as a negative value.
type openConnsRecorder struct {
	telv2.NullMetricRecorder // no-ops for everything but open/close

	mu      sync.Mutex
	value   int64
	minimum int64
}

func (o *openConnsRecorder) RecordOpenConnection(context.Context, telv2.Attributes) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.value++
}

func (o *openConnsRecorder) RecordClosedConnection(context.Context, telv2.Attributes) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.value--
	o.minimum = min(o.minimum, o.value)
}

func (o *openConnsRecorder) read() (value, minimum int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.value, o.minimum
}

// TestDialRecordsOpenConnectionBeforeReturning ensures the open_connections
// up/down counter is incremented on the synchronous path. If the increment
// happens in a background goroutine, a caller that closes the connection
// immediately records the decrement first, and the exporter ships a negative
// value for that interval.
func TestDialRecordsOpenConnectionBeforeReturning(t *testing.T) {
	ctx := context.Background()
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
	)
	mc, url, cleanup := mock.HTTPClient(
		mock.InstanceGetSuccess(inst, 1),
		mock.CreateEphemeralSuccess(inst, 1),
	)
	stop := mock.StartServerProxy(t, inst)
	defer func() {
		stop()
		if err := cleanup(); err != nil {
			t.Fatalf("%v", err)
		}
	}()
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		ctx, option.WithHTTPClient(mc), option.WithEndpoint(url))
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	d, err := NewDialer(ctx,
		WithTokenSource(stubTokenSource{}), WithOptOutOfBuiltInTelemetry())
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, but got error: %v", err)
	}
	d.client = c

	uri, err := alloydb.ParseInstURI(testInstanceURI)
	if err != nil {
		t.Fatalf("%v", err)
	}
	rec := &openConnsRecorder{}
	// Seed the recorder cache so Dial reports to the test recorder.
	d.metricsMu.Lock()
	d.metricRecorders[uri] = rec
	d.metricsMu.Unlock()

	for range 50 {
		conn, err := d.Dial(ctx, testInstanceURI)
		if err != nil {
			t.Fatalf("expected Dial to succeed, but got error: %v", err)
		}
		if got, _ := rec.read(); got != 1 {
			t.Fatalf("open connections after Dial = %v, want 1", got)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("expected Close to succeed, but got error: %v", err)
		}
	}

	got, minimum := rec.read()
	if minimum < 0 {
		t.Errorf("open connections reached %v, want no value below 0", minimum)
	}
	if got != 0 {
		t.Errorf("open connections after closing all conns = %v, want 0", got)
	}
}

// TestDialerCloseClosesMetricClient verifies that Close closes the metric
// client shared by the Dialer's metric recorders.
func TestDialerCloseClosesMetricClient(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	d, err := NewDialer(context.Background(), WithTokenSource(stubTokenSource{}))
	if err != nil {
		t.Fatalf("expected NewDialer to succeed, got: %v", err)
	}
	if d.mClient == nil {
		t.Fatal("expected a metric client")
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	// Closing an already closed client returns an error.
	if err := d.mClient.Close(); err == nil {
		t.Fatal("expected the metric client to be closed")
	}
}

// wireFrame encodes a metadata exchange message with a 4-byte big-endian
// length header followed by body. size is passed separately so tests can craft
// frames with zero, oversized, or mismatched length headers.
func wireFrame(size uint32, body []byte) []byte {
	out := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(out[:4], size)
	copy(out[4:], body)
	return out
}

func TestMetadataExchangeResponse(t *testing.T) {
	d, err := NewDialer(
		context.Background(),
		WithTokenSource(stubTokenSource{}),
		WithOptOutOfBuiltInTelemetry(),
	)
	if err != nil {
		t.Fatalf("NewDialer() = %v", err)
	}
	defer d.Close()

	okBytes, err := proto.Marshal(&connectorspb.MetadataExchangeResponse{
		ResponseCode: connectorspb.MetadataExchangeResponse_OK,
	})
	if err != nil {
		t.Fatalf("proto.Marshal() = %v", err)
	}

	// Pad Error so the marshaled response is exactly maxMessageSize bytes.
	// Subtract 16 first so the protobuf varint length stays 2 bytes (< 16384).
	sampleLen := maxMessageSize - 16
	overhead := proto.Size(&connectorspb.MetadataExchangeResponse{
		ResponseCode: connectorspb.MetadataExchangeResponse_OK,
		Error:        strings.Repeat("a", sampleLen),
	}) - sampleLen
	maxBytes, err := proto.Marshal(&connectorspb.MetadataExchangeResponse{
		ResponseCode: connectorspb.MetadataExchangeResponse_OK,
		Error:        strings.Repeat("a", maxMessageSize-overhead),
	})
	if err != nil || len(maxBytes) != maxMessageSize {
		t.Fatalf("proto.Marshal() len = %d, err = %v; want %d", len(maxBytes), err, maxMessageSize)
	}

	tcs := []struct {
		desc       string
		payload    []byte
		byteByByte bool
		wantErr    error
	}{
		{
			desc:    "valid maxMessageSize response",
			payload: wireFrame(uint32(len(maxBytes)), maxBytes),
		},
		{
			desc:       "short reads one byte at a time",
			payload:    wireFrame(uint32(len(okBytes)), okBytes),
			byteByByte: true,
		},
		{
			desc:    "oversized response",
			payload: wireFrame(maxMessageSize+1, nil),
			wantErr: errOversizedMetadataExchangeResponse,
		},
		{
			desc:    "empty response",
			payload: wireFrame(0, nil),
			wantErr: errEmptyMetadataExchangeResponse,
		},
		{
			desc:    "truncated header",
			payload: []byte{0x00, 0x01},
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			desc:    "truncated body",
			payload: wireFrame(16, []byte{0x08, 0x01}),
			wantErr: io.ErrUnexpectedEOF,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()

			errCh := make(chan error, 1)
			go func() {
				defer close(errCh)
				defer serverConn.Close()
				var reqLenBuf [4]byte
				if _, err := io.ReadFull(serverConn, reqLenBuf[:]); err != nil {
					errCh <- err
					return
				}
				reqBody := make([]byte, binary.BigEndian.Uint32(reqLenBuf[:]))
				if _, err := io.ReadFull(serverConn, reqBody); err != nil {
					errCh <- err
					return
				}
				if tc.byteByByte {
					for i := range tc.payload {
						if _, err := serverConn.Write(tc.payload[i : i+1]); err != nil {
							errCh <- err
							return
						}
					}
					errCh <- nil
					return
				}
				_, err := serverConn.Write(tc.payload)
				errCh <- err
			}()

			err := d.metadataExchange(context.Background(), clientConn, true, testInstanceURI)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("metadataExchange() error = %v, want %v", err, tc.wantErr)
			}
			if srvErr := <-errCh; srvErr != nil {
				t.Fatalf("mock server error: %v", srvErr)
			}
		})
	}
}
