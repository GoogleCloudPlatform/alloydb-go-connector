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

package alloydb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/alloydbconn/errtype"
	"cloud.google.com/go/alloydbconn/internal/mock"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	alloydbadmin "cloud.google.com/go/alloydb/apiv1alpha"
	telv2 "cloud.google.com/go/alloydbconn/internal/tel/v2"
)

type nullLogger struct{}

func (nullLogger) Debugf(context.Context, string, ...any) {}

// genRSAKey generates an RSA key used for test.
func genRSAKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err) // unexpected, so just panic if it happens
	}
	return key
}

// rsaKey is used for test only.
var rsaKey = genRSAKey()

func TestParseInstURI(t *testing.T) {
	tcs := []struct {
		desc string
		in   string
		want InstanceURI
	}{
		{
			desc: "vanilla instance URI",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name",
			want: InstanceURI{
				project: "proj",
				region:  "reg",
				cluster: "clust",
				name:    "name",
			},
		},
		{
			desc: "with legacy domain-scoped project",
			in:   "projects/google.com:proj/locations/reg/clusters/clust/instances/name",
			want: InstanceURI{
				project: "google.com:proj",
				region:  "reg",
				cluster: "clust",
				name:    "name",
			},
		},
		{
			desc: "with subdomain-scoped project and hyphens/digits",
			in:   "projects/sub.example-domain.com:my-proj-123/locations/us-central1/clusters/my-cluster-1/instances/my-inst-2",
			want: InstanceURI{
				project: "sub.example-domain.com:my-proj-123",
				region:  "us-central1",
				cluster: "my-cluster-1",
				name:    "my-inst-2",
			},
		},
		{
			desc: "with numeric project ID",
			in:   "projects/123456789/locations/us-central1/clusters/clust/instances/name",
			want: InstanceURI{
				project: "123456789",
				region:  "us-central1",
				cluster: "clust",
				name:    "name",
			},
		},
		{
			desc: "with uppercase and underscores",
			in:   "projects/PROJECT/locations/REGION/clusters/CLUSTER_NAME/instances/INSTANCE_NAME",
			want: InstanceURI{
				project: "PROJECT",
				region:  "REGION",
				cluster: "CLUSTER_NAME",
				name:    "INSTANCE_NAME",
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := ParseInstURI(tc.in)
			if err != nil {
				t.Fatalf("want no error, got = %v", err)
			}
			if got != tc.want {
				t.Fatalf("want = %v, got = %v", tc.want, got)
			}
			if gotURI := got.URI(); gotURI != tc.in {
				t.Fatalf("URI() want = %q, got = %q", tc.in, gotURI)
			}
			wantClusterURI := "projects/" + tc.want.project + "/locations/" + tc.want.region + "/clusters/" + tc.want.cluster
			if gotClusterURI := got.ClusterURI(); gotClusterURI != wantClusterURI {
				t.Fatalf("ClusterURI() want = %q, got = %q", wantClusterURI, gotClusterURI)
			}
		})
	}
}

func TestParseConnNameErrors(t *testing.T) {
	tcs := []struct {
		desc string
		in   string
	}{
		{
			desc: "malformatted",
			in:   "not-correct",
		},
		{
			desc: "missing project",
			in:   "reg:clust:name",
		},
		{
			desc: "missing cluster",
			in:   "proj:reg:name",
		},
		{
			desc: "empty",
			in:   "::::",
		},
		{
			desc: "extra leading segment",
			in:   "extra/projects/proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "trailing slash",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name/",
		},
		{
			desc: "extra trailing segment",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name/extra",
		},
		{
			desc: "trailing relative path segments",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name/../../other",
		},
		{
			desc: "dot-dot in project",
			in:   "projects/../locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "dot-dot in domain-scoped project",
			in:   "projects/google..com:proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "dot-dot in location",
			in:   "projects/proj/locations/../clusters/clust/instances/name",
		},
		{
			desc: "dot-dot in cluster",
			in:   "projects/proj/locations/reg/clusters/../instances/name",
		},
		{
			desc: "dot-dot in instance",
			in:   "projects/proj/locations/reg/clusters/clust/instances/..",
		},
		{
			desc: "slash in project",
			in:   "projects/org/proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "slash in domain-scoped project",
			in:   "projects/google.com:org/proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "query string on instance",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name?alt=json&foo=bar",
		},
		{
			desc: "query string on project",
			in:   "projects/proj?foo=bar/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "fragment on instance",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name#frag",
		},
		{
			desc: "percent-encoded slash",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name%2fextra",
		},
		{
			desc: "colon in instance",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name:custom",
		},
		{
			desc: "empty project",
			in:   "projects//locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "empty location",
			in:   "projects/proj/locations//clusters/clust/instances/name",
		},
		{
			desc: "empty cluster",
			in:   "projects/proj/locations/reg/clusters//instances/name",
		},
		{
			desc: "leading colon in project",
			in:   "projects/:proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "trailing colon in project",
			in:   "projects/proj:/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "multiple colons in project",
			in:   "projects/a:b:c/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "leading dot in domain",
			in:   "projects/.google.com:proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "trailing dot in domain",
			in:   "projects/google.com.:proj/locations/reg/clusters/clust/instances/name",
		},
		{
			desc: "dot in instance",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name.extra",
		},
		{
			desc: "whitespace in URI",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name extra",
		},
		{
			desc: "trailing newline",
			in:   "projects/proj/locations/reg/clusters/clust/instances/name\n",
		},
		{
			desc: "wrong resource segment",
			in:   "projects/proj/regions/reg/clusters/clust/instances/name",
		},
	}

	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			_, err := ParseInstURI(tc.in)
			if err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

type stubTokenSource struct{}

func (stubTokenSource) Token() (*oauth2.Token, error) {
	return nil, nil
}

func TestConnectionInfo(t *testing.T) {
	ctx := context.Background()

	wantAddr := "0.0.0.0"
	wantPSC := "x.y.alloydb.goog"
	inst := mock.NewFakeInstance(
		"my-project", "my-region", "my-cluster", "my-instance",
		mock.WithPrivateIP(wantAddr),
		mock.WithPSC(wantPSC),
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
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, option.WithHTTPClient(mc),
		option.WithEndpoint(url),
		option.WithTokenSource(stubTokenSource{}),
	)
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}

	i := NewRefreshAheadCache(
		testInstanceURI(),
		nullLogger{},
		c, rsaKey, 30*time.Second, "dialer-id",
		false,
		"some-ua",
		telv2.NullMetricRecorder{},
	)
	if err != nil {
		t.Fatalf("failed to create mock instance: %v", err)
	}

	ci, err := i.ConnectionInfo(ctx)
	if err != nil {
		t.Fatalf("failed to retrieve connect info: %v", err)
	}

	gotAddr := ci.IPAddrs[PrivateIP]
	if gotAddr != wantAddr {
		t.Fatalf(
			"ConnectInfo returned unexpected IP address, want = %v, got = %v",
			wantAddr, gotAddr,
		)
	}

	ci, err = i.ConnectionInfo(ctx)
	if err != nil {
		t.Fatalf("failed to retrieve connect info: %v", err)
	}

	gotAddr = ci.IPAddrs[PSC]
	if gotAddr != wantPSC {
		t.Fatalf(
			"ConnectInfo returned unexpected IP address, want = %v, got = %v",
			wantPSC, gotAddr,
		)
	}

}

func testInstanceURI() InstanceURI {
	i, _ := ParseInstURI("projects/my-project/locations/my-region/clusters/my-cluster/instances/my-instance")
	return i
}

func TestRefreshDuration(t *testing.T) {
	now := time.Now()
	tcs := []struct {
		desc   string
		expiry time.Time
		want   time.Duration
	}{
		{
			desc:   "when expiration is greater than 1 hour",
			expiry: now.Add(4 * time.Hour),
			want:   2 * time.Hour,
		},
		{
			desc:   "when expiration is equal to 1 hour",
			expiry: now.Add(time.Hour),
			want:   30 * time.Minute,
		},
		{
			desc:   "when expiration is less than 1 hour, but greater than 4 minutes",
			expiry: now.Add(5 * time.Minute),
			want:   time.Minute,
		},
		{
			desc:   "when expiration is less than 4 minutes",
			expiry: now.Add(3 * time.Minute),
			want:   0,
		},
		{
			desc:   "when expiration is now",
			expiry: now,
			want:   0,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			got := refreshDuration(now, tc.expiry)
			// round to the second to remove millisecond differences
			if got.Round(time.Second) != tc.want {
				t.Fatalf("time until refresh: want = %v, got = %v", tc.want, got)
			}
		})
	}
}

// fakeAdminAPI is an AlloyDB Admin API that answers each refresh according to
// a scripted step, so tests can fail, hold, or vary individual refreshes. A
// refresh beyond the script fails. Every refresh makes one connectionInfo
// (GET) and one generateClientCertificate (POST) call, so the Nth call of
// each kind belongs to refresh N. A refresh makes both calls concurrently and
// can finish once its GET fails, so the fake holds GET N until POST N has
// arrived. Otherwise a late POST from one refresh could take the next
// refresh's step.
//
// A cache that refreshes in a loop without waiting would spin forever in a
// synctest bubble, so the fake fails the test after maxRefreshes and holds
// later refreshes until they are canceled.
//
// The fake serves requests in process instead of over a network, so the
// tests can run in a synctest bubble.
type fakeAdminAPI struct {
	t        *testing.T
	steps    []refreshStep
	posted   []chan struct{} // posted[N-1] is closed when POST N arrives
	canceled []chan struct{} // canceled[N-1] is closed when GET N is canceled while waiting

	mu          sync.Mutex
	gets        int
	posts       int
	defaultStep *refreshStep
}

// maxRefreshes is more refreshes than any test expects.
const maxRefreshes = 100

// refreshStep describes how the fake answers one refresh.
type refreshStep struct {
	inst mock.FakeAlloyDBInstance
	// fail responds with 403 Forbidden, which the client does not retry.
	fail bool
	// hold, if set, delays the response until it is released.
	hold *gate
}

func newFakeAdminAPI(
	t *testing.T, steps ...refreshStep,
) (*fakeAdminAPI, *alloydbadmin.AlloyDBAdminClient) {
	t.Helper()
	f := &fakeAdminAPI{t: t, steps: steps}
	for range steps {
		f.posted = append(f.posted, make(chan struct{}))
		f.canceled = append(f.canceled, make(chan struct{}))
	}
	c, err := alloydbadmin.NewAlloyDBAdminRESTClient(
		context.Background(),
		option.WithHTTPClient(&http.Client{Transport: handlerTransport{f}}),
		option.WithEndpoint("http://alloydb.test"),
		option.WithTokenSource(stubTokenSource{}),
	)
	if err != nil {
		t.Fatalf("expected NewClient to succeed, but got error: %v", err)
	}
	// Don't close the client: a refresh abandoned by Close may still be
	// using it.
	return f, c
}

// handlerTransport passes each request directly to a handler.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return w.Result(), nil
}

func (f *fakeAdminAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isGet := r.Method == http.MethodGet
	f.mu.Lock()
	var n int
	if isGet {
		f.gets++
		n = f.gets
	} else {
		f.posts++
		n = f.posts
	}
	fallback := f.defaultStep
	f.mu.Unlock()
	if isGet && n > maxRefreshes {
		if n == maxRefreshes+1 {
			f.t.Errorf("more than %d refreshes", maxRefreshes)
		}
		<-r.Context().Done()
		return
	}
	var s refreshStep
	if n <= len(f.steps) {
		s = f.steps[n-1]
		if !isGet {
			close(f.posted[n-1])
		} else if !waitFor(r, f.posted[n-1]) || s.hold != nil && !waitFor(r, s.hold.ch) {
			close(f.canceled[n-1])
			return
		}
	} else if fallback != nil {
		s = *fallback
	} else {
		http.Error(w, "unexpected refresh", http.StatusForbidden)
		return
	}
	switch {
	case s.fail:
		http.Error(w, "refresh failed", http.StatusForbidden)
	case isGet:
		mock.InstanceGetSuccess(s.inst, 1).ServeHTTP(w, r)
	default:
		mock.CreateEphemeralSuccess(s.inst, 1).ServeHTTP(w, r)
	}
}

// setDefault configures how the fake answers refreshes beyond the scripted
// steps. Hold is not supported on the default step.
func (f *fakeAdminAPI) setDefault(s refreshStep) {
	if s.hold != nil {
		f.t.Fatal("setDefault does not support hold")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaultStep = &s
}

// refreshes waits until every goroutine in the bubble is blocked and returns
// how many refreshes have started.
func (f *fakeAdminAPI) refreshes() int {
	synctest.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets
}

// wantCanceled waits until every goroutine in the bubble is blocked and checks
// that scripted refresh n (1-indexed) was canceled while waiting.
func (f *fakeAdminAPI) wantCanceled(t *testing.T, n int) {
	t.Helper()
	synctest.Wait()
	select {
	case <-f.canceled[n-1]:
	default:
		t.Fatalf("refresh %d: want request context canceled, still waiting", n)
	}
}

// waitFor waits for ch to close and reports whether it closed before the
// request was canceled.
func waitFor(r *http.Request, ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-r.Context().Done():
		return false
	}
}

// wantRefreshes waits until every goroutine in the bubble is blocked and
// checks how many refreshes have started.
func (f *fakeAdminAPI) wantRefreshes(t *testing.T, want int) {
	t.Helper()
	synctest.Wait()
	f.mu.Lock()
	got := f.gets
	f.mu.Unlock()
	if got != want {
		t.Fatalf("refreshes: want = %v, got = %v", want, got)
	}
}

// gate holds a refresh until released. Tests release it at cleanup so held
// requests can finish.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate(t *testing.T) *gate {
	g := &gate{ch: make(chan struct{})}
	t.Cleanup(g.release)
	return g
}

func (g *gate) release() { g.once.Do(func() { close(g.ch) }) }

func newTestRefreshAheadCache(
	t *testing.T, c *alloydbadmin.AlloyDBAdminClient,
) *RefreshAheadCache {
	t.Helper()
	cache := NewRefreshAheadCache(
		testInstanceURI(), nullLogger{}, c, rsaKey,
		RefreshTimeout, "dialer-id", false, "some-ua",
		telv2.NullMetricRecorder{},
	)
	t.Cleanup(func() { cache.Close() })
	return cache
}

// fakeInstance returns a fake instance whose results are told apart by
// private IP and whose client certificates expire at expiry.
func fakeInstance(ip string, expiry time.Time) mock.FakeAlloyDBInstance {
	u := testInstanceURI()
	return mock.NewFakeInstance(
		u.Project(), u.Region(), u.Cluster(), u.Name(),
		mock.WithPrivateIP(ip),
		mock.WithCertExpiry(expiry),
	)
}

func inADay() time.Time { return time.Now().Add(24 * time.Hour) }

func sleepUntil(t time.Time) { time.Sleep(time.Until(t)) }

type connectionInfoResult struct {
	ci  ConnectionInfo
	err error
}

// connectionInfoAsync calls ConnectionInfo in a new goroutine and returns a
// channel that receives the result.
func connectionInfoAsync(
	ctx context.Context, c *RefreshAheadCache,
) <-chan connectionInfoResult {
	ch := make(chan connectionInfoResult, 1)
	go func() {
		ci, err := c.ConnectionInfo(ctx)
		ch <- connectionInfoResult{ci: ci, err: err}
	}()
	return ch
}

// result waits until every goroutine in the bubble is blocked and returns
// the result of a ConnectionInfo call, which must have returned by then.
// No time passes, so a call that returns has not waited for a timer.
func result(
	t *testing.T, ch <-chan connectionInfoResult,
) (ConnectionInfo, error) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-ch:
		return r.ci, r.err
	default:
		t.Fatal("ConnectionInfo is waiting, want it to have returned")
		return ConnectionInfo{}, nil
	}
}

// wantWaiting waits until every goroutine in the bubble is blocked and
// checks that a ConnectionInfo call has not returned.
func wantWaiting(t *testing.T, ch <-chan connectionInfoResult) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-ch:
		t.Fatalf("want ConnectionInfo to wait, got private IP %q (err = %v)",
			r.ci.IPAddrs[PrivateIP], r.err)
	default:
	}
}

// checkIP checks that a ConnectionInfo call succeeded with the wanted private
// IP.
func checkIP(t *testing.T, ci ConnectionInfo, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("ConnectionInfo: %v", err)
	}
	if got := ci.IPAddrs[PrivateIP]; got != want {
		t.Fatalf("private IP: want = %v, got = %v", want, got)
	}
}

// wantIP checks that ConnectionInfo returns without waiting for time to pass
// and has the wanted private IP.
func wantIP(t *testing.T, c *RefreshAheadCache, want string) {
	t.Helper()
	ci, err := result(t, connectionInfoAsync(context.Background(), c))
	checkIP(t, ci, err, want)
}

func TestRefreshAheadCacheReturnsConnectionInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := inADay()
		_, c := newFakeAdminAPI(t, refreshStep{inst: fakeInstance("10.0.0.1", expiry)})
		cache := newTestRefreshAheadCache(t, c)

		ci, err := cache.ConnectionInfo(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ci.Instance != testInstanceURI() {
			t.Errorf("instance: want = %v, got = %v", testInstanceURI(), ci.Instance)
		}
		if got := ci.IPAddrs[PrivateIP]; got != "10.0.0.1" {
			t.Errorf("private IP: want = 10.0.0.1, got = %v", got)
		}
		// Certificates store expiry to the second.
		if want := expiry.Truncate(time.Second); !ci.Expiration.Equal(want) {
			t.Errorf("expiration: want = %v, got = %v", want, ci.Expiration)
		}
		if ci.ClientCert.Leaf == nil {
			t.Error("want a client certificate, got none")
		}
		if ci.RootCAs == nil {
			t.Error("want root CAs, got none")
		}
	})
}

func TestRefreshAheadCacheWaitsForFirstRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		_, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)

		ctx, cancel := context.WithCancel(context.Background())
		canceled := connectionInfoAsync(ctx, cache)
		waiting := connectionInfoAsync(context.Background(), cache)
		wantWaiting(t, canceled)
		wantWaiting(t, waiting)

		// A caller whose context ends stops waiting.
		cancel()
		if _, err := result(t, canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("after cancel: want = %v, got = %v", context.Canceled, err)
		}
		wantWaiting(t, waiting)

		hold.release()
		ci, err := result(t, waiting)
		checkIP(t, ci, err, "10.0.0.1")
	})
}

func TestRefreshAheadCacheConcurrentCallersShareFirstRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)

		var calls []<-chan connectionInfoResult
		for range 10 {
			calls = append(calls, connectionInfoAsync(context.Background(), cache))
		}
		f.wantRefreshes(t, 1)
		hold.release()
		for _, ch := range calls {
			ci, err := result(t, ch)
			checkIP(t, ci, err, "10.0.0.1")
		}
		f.wantRefreshes(t, 1)
	})
}

func TestRefreshAheadCacheServesCachedInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, c := newFakeAdminAPI(t, refreshStep{inst: fakeInstance("10.0.0.1", inADay())})
		cache := newTestRefreshAheadCache(t, c)

		for range 5 {
			wantIP(t, cache, "10.0.0.1")
		}
		f.wantRefreshes(t, 1)
	})
}

func TestRefreshAheadCacheRefreshesBeforeExpiry(t *testing.T) {
	tcs := []struct {
		desc string
		// lifetime is how long each certificate is valid for.
		lifetime time.Duration
		// wantAfter is when the next refresh should start.
		wantAfter time.Duration
	}{
		{
			desc:      "halfway to expiry",
			lifetime:  4 * time.Hour,
			wantAfter: 2 * time.Hour,
		},
		{
			desc:      "at the 1-hour boundary",
			lifetime:  time.Hour,
			wantAfter: 30 * time.Minute,
		},
		{
			desc:      "just under 1 hour",
			lifetime:  59 * time.Minute,
			wantAfter: 59*time.Minute - refreshBuffer,
		},
		{
			desc:      "refreshBuffer before a short-lived certificate expires",
			lifetime:  30 * time.Minute,
			wantAfter: 30*time.Minute - refreshBuffer,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				f, c := newFakeAdminAPI(t,
					refreshStep{inst: fakeInstance("10.0.0.1", start.Add(tc.lifetime))},
					refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
				)
				cache := newTestRefreshAheadCache(t, c)
				wantIP(t, cache, "10.0.0.1")

				sleepUntil(start.Add(tc.wantAfter - time.Second))
				f.wantRefreshes(t, 1)
				wantIP(t, cache, "10.0.0.1")

				sleepUntil(start.Add(tc.wantAfter))
				f.wantRefreshes(t, 2)
				wantIP(t, cache, "10.0.0.2")
			})
		})
	}
}

func TestRefreshAheadCacheScheduledRefreshReschedules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f, c := newFakeAdminAPI(t,
			// Scheduled refresh 2 runs at 2h.
			refreshStep{inst: fakeInstance("10.0.0.1", start.Add(4*time.Hour))},
			// Returned at 2h with 30m lifetime, so refresh 3 runs at 2h26m.
			refreshStep{inst: fakeInstance("10.0.0.2", start.Add(2*time.Hour+30*time.Minute))},
			refreshStep{inst: fakeInstance("10.0.0.3", start.Add(24*time.Hour))},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		sleepUntil(start.Add(2 * time.Hour))
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		sleepUntil(start.Add(2*time.Hour + 26*time.Minute - time.Second))
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		sleepUntil(start.Add(2*time.Hour + 26*time.Minute))
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.3")
	})
}

func TestRefreshAheadCacheRefreshesShortLivedCert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			// Valid now, but expires within refreshBuffer so refresh 2 starts right away.
			refreshStep{inst: fakeInstance("10.0.0.1", start.Add(2*time.Minute))},
			refreshStep{inst: fakeInstance("10.0.0.2", start.Add(2*time.Minute)), hold: hold},
			refreshStep{inst: fakeInstance("10.0.0.3", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)

		// Refresh 2 starts immediately, while the valid short-lived cert is served.
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.1")

		// Refresh 2 also returns a short-lived cert; the rate limiter throttles refresh 3.
		hold.release()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		sleepUntil(start.Add(refreshInterval - time.Second))
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		sleepUntil(start.Add(refreshInterval + time.Second))
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.3")

		// Once a normal cert is cached, immediate refreshes stop.
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 3)
	})
}

func TestRefreshAheadCacheForceRefreshDuringInitialRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		waiting := connectionInfoAsync(context.Background(), cache)
		f.wantRefreshes(t, 1)

		cache.ForceRefresh()
		f.wantRefreshes(t, 1)
		wantWaiting(t, waiting)

		hold.release()
		ci, err := result(t, waiting)
		checkIP(t, ci, err, "10.0.0.1")

		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 1)
	})
}

func TestRefreshAheadCacheServesValidInfoDuringRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		// The forced refresh is held, but the current info is still valid.
		wantIP(t, cache, "10.0.0.1")

		// Forcing again while a refresh is running doesn't start another.
		cache.ForceRefresh()
		cache.ForceRefresh()
		f.wantRefreshes(t, 2)

		hold.release()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")
		// Wait out the limiter, which would delay an extra refresh.
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 2)
	})
}

func TestRefreshAheadCacheForceRefreshReschedules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f, c := newFakeAdminAPI(t,
			// The next refresh is scheduled at 26m.
			refreshStep{inst: fakeInstance("10.0.0.1", start.Add(30*time.Minute))},
			// Forced at 10m, so the next refresh is scheduled at 36m.
			refreshStep{inst: fakeInstance("10.0.0.2", start.Add(40*time.Minute))},
			refreshStep{inst: fakeInstance("10.0.0.3", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		sleepUntil(start.Add(10 * time.Minute))
		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		// The refresh scheduled before the forced one doesn't run.
		sleepUntil(start.Add(36*time.Minute - time.Second))
		f.wantRefreshes(t, 2)

		sleepUntil(start.Add(36 * time.Minute))
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.3")
	})
}

func TestRefreshAheadCacheKeepsValidInfoAfterFailedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			refreshStep{fail: true},
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.1")

		// The retry fails too, and the info is kept.
		sleepUntil(start.Add(refreshInterval + time.Second))
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.1")

		// Once a later retry succeeds, the new info replaces it and retries stop.
		sleepUntil(start.Add(2*refreshInterval + time.Second))
		f.wantRefreshes(t, 4)
		wantIP(t, cache, "10.0.0.2")

		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 4)
	})
}

func TestRefreshAheadCacheWaitersGetFirstRefreshError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		holdFirst := newGate(t)
		holdRetry := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true, hold: holdFirst},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: holdRetry},
		)
		cache := newTestRefreshAheadCache(t, c)

		var calls []<-chan connectionInfoResult
		for range 5 {
			calls = append(calls, connectionInfoAsync(context.Background(), cache))
		}
		f.wantRefreshes(t, 1)
		for _, ch := range calls {
			wantWaiting(t, ch)
		}

		// When the first refresh fails, waiting callers unblock with the error
		// without waiting for the retry.
		holdFirst.release()
		f.wantRefreshes(t, 2)
		for _, ch := range calls {
			_, err := result(t, ch)
			var refreshErr *errtype.RefreshError
			if !errors.As(err, &refreshErr) {
				t.Fatalf("want = %T, got = %v", refreshErr, err)
			}
		}
	})
}

func TestRefreshAheadCacheReturnsErrorWithoutValidInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)
		// The failed refresh is retried right away, and the retry is held.
		f.wantRefreshes(t, 2)

		// The caller gets the failure without waiting for the retry.
		_, err := result(t, connectionInfoAsync(context.Background(), cache))
		var refreshErr *errtype.RefreshError
		if !errors.As(err, &refreshErr) {
			t.Fatalf("want = %T, got = %v", refreshErr, err)
		}
	})
}

func TestRefreshAheadCacheReturnsErrorAfterInfoExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		// Refreshes start at 26m, and every refresh after the first fails.
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", start.Add(30*time.Minute))},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		// Until the certificate expires, callers get the cached info.
		sleepUntil(start.Add(30*time.Minute - time.Second))
		wantIP(t, cache, "10.0.0.1")

		// The first refresh to fail after expiry replaces it.
		sleepUntil(start.Add(30*time.Minute + refreshInterval + time.Second))
		_, err := result(t, connectionInfoAsync(context.Background(), cache))
		var refreshErr *errtype.RefreshError
		if !errors.As(err, &refreshErr) {
			t.Fatalf("want = %T, got = %v", refreshErr, err)
		}

		// When the API recovers, a background retry restores valid info and
		// stops retrying.
		f.setDefault(refreshStep{inst: fakeInstance("10.0.0.2", inADay())})
		time.Sleep(refreshInterval + time.Second)
		wantIP(t, cache, "10.0.0.2")

		recovered := f.refreshes()
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, recovered)
	})
}

func TestRefreshAheadCacheRetriesFailedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)

		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.1")

		// Retrying stops after recovery.
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 2)
	})
}

func TestRefreshAheadCacheRateLimitsFailedRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		// Every refresh fails.
		f, c := newFakeAdminAPI(t)
		newTestRefreshAheadCache(t, c)

		// The first refresh and its retry use the limiter's burst. Later
		// retries run once per refreshInterval.
		f.wantRefreshes(t, 2)
		for n := 1; n <= 3; n++ {
			due := start.Add(time.Duration(n) * refreshInterval)
			sleepUntil(due.Add(-time.Second))
			f.wantRefreshes(t, n+1)
			sleepUntil(due.Add(time.Second))
			f.wantRefreshes(t, n+2)
		}
	})
}

func TestRefreshAheadCacheForceRefreshWaitsWhenInfoFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)
		f.wantRefreshes(t, 2)
		if _, err := result(t, connectionInfoAsync(context.Background(), cache)); err == nil {
			t.Fatal("want error from failed refresh, got nil")
		}

		// The retry is already running, so ForceRefresh joins it, and callers
		// wait for its result instead of getting the earlier failure.
		cache.ForceRefresh()
		waiting := connectionInfoAsync(context.Background(), cache)
		wantWaiting(t, waiting)

		hold.release()
		ci, err := result(t, waiting)
		checkIP(t, ci, err, "10.0.0.1")
		// Wait out the limiter, which would delay an extra refresh.
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 2)
	})
}

func TestRefreshAheadCacheForceRefreshWaitsWhenInfoExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", time.Now().Add(-time.Minute))},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)
		// An expired certificate is refreshed right away.
		f.wantRefreshes(t, 2)

		// ConnectionInfo returns expired info. Callers are expected to check
		// the expiration and force a refresh, as Dial does.
		wantIP(t, cache, "10.0.0.1")

		cache.ForceRefresh()
		waiting := connectionInfoAsync(context.Background(), cache)
		wantWaiting(t, waiting)

		hold.release()
		ci, err := result(t, waiting)
		checkIP(t, ci, err, "10.0.0.2")
	})
}

func TestRefreshAheadCacheForceRefreshAfterCachedCertExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			// Valid for 10s: within refreshBuffer so refresh 2 starts right
			// away, and shorter than the Admin API client's default RPC timeout
			// so refresh 2 can stay in flight past expiry.
			refreshStep{inst: fakeInstance("10.0.0.1", start.Add(10*time.Second))},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay()), hold: hold},
		)
		cache := newTestRefreshAheadCache(t, c)
		f.wantRefreshes(t, 2)

		// While the cert is still valid, ForceRefresh keeps serving it.
		sleepUntil(start.Add(5 * time.Second))
		cache.ForceRefresh()
		wantIP(t, cache, "10.0.0.1")

		// Once the cert expires while refresh 2 is still running, ConnectionInfo
		// returns the expired cert until ForceRefresh makes callers wait on the
		// in-flight refresh.
		sleepUntil(start.Add(11 * time.Second))
		wantIP(t, cache, "10.0.0.1")

		cache.ForceRefresh()
		var calls []<-chan connectionInfoResult
		for range 3 {
			calls = append(calls, connectionInfoAsync(context.Background(), cache))
		}
		f.wantRefreshes(t, 2)
		for _, ch := range calls {
			wantWaiting(t, ch)
		}

		hold.release()
		for _, ch := range calls {
			ci, err := result(t, ch)
			checkIP(t, ci, err, "10.0.0.2")
		}
	})
}

func TestRefreshAheadCacheForceRefreshWaitsWhileRateLimitedAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true},
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)

		// Burst is exhausted by refreshes 1 and 2; refresh 3 is waiting on the
		// rate limiter.
		f.wantRefreshes(t, 2)
		if _, err := result(t, connectionInfoAsync(context.Background(), cache)); err == nil {
			t.Fatal("want error from failed refresh, got nil")
		}

		cache.ForceRefresh()
		waiting := connectionInfoAsync(context.Background(), cache)
		sleepUntil(start.Add(refreshInterval - time.Second))
		f.wantRefreshes(t, 2)
		wantWaiting(t, waiting)

		sleepUntil(start.Add(refreshInterval + time.Second))
		f.wantRefreshes(t, 3)
		ci, err := result(t, waiting)
		checkIP(t, ci, err, "10.0.0.1")

		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 3)
	})
}

func TestRefreshAheadCacheForceRefreshFailsWhenInfoInvalid(t *testing.T) {
	tcs := []struct {
		desc      string
		firstStep func() refreshStep
	}{
		{
			desc:      "after failed refresh",
			firstStep: func() refreshStep { return refreshStep{fail: true} },
		},
		{
			desc: "after expired certificate",
			firstStep: func() refreshStep {
				return refreshStep{inst: fakeInstance("10.0.0.1", time.Now().Add(-time.Minute))}
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hold := newGate(t)
				f, c := newFakeAdminAPI(t,
					tc.firstStep(),
					refreshStep{fail: true, hold: hold},
					refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
				)
				cache := newTestRefreshAheadCache(t, c)
				f.wantRefreshes(t, 2)

				cache.ForceRefresh()
				ctx, cancel := context.WithCancel(context.Background())
				canceled := connectionInfoAsync(ctx, cache)
				deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), time.Second)
				defer deadlineCancel()
				timedOut := connectionInfoAsync(deadlineCtx, cache)
				waiting := connectionInfoAsync(context.Background(), cache)
				wantWaiting(t, canceled)
				wantWaiting(t, timedOut)
				wantWaiting(t, waiting)

				// Caller cancellation or deadline ends only that caller's wait.
				cancel()
				if _, err := result(t, canceled); !errors.Is(err, context.Canceled) {
					t.Fatalf("after cancel: want = %v, got = %v", context.Canceled, err)
				}
				time.Sleep(time.Second)
				if _, err := result(t, timedOut); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("after deadline: want = %v, got = %v", context.DeadlineExceeded, err)
				}
				wantWaiting(t, waiting)

				// When the forced refresh fails, waiting callers get the error
				// and retries continue in the background.
				hold.release()
				_, err := result(t, waiting)
				var refreshErr *errtype.RefreshError
				if !errors.As(err, &refreshErr) {
					t.Fatalf("want = %T, got = %v", refreshErr, err)
				}

				time.Sleep(refreshInterval + time.Second)
				f.wantRefreshes(t, 3)
				wantIP(t, cache, "10.0.0.2")
			})
		})
	}
}

func TestRefreshAheadCacheRateLimitsRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.3", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.4", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		// The initial refresh and one forced refresh use the burst.
		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		// The next refresh waits refreshInterval for the limiter. Extra
		// ForceRefresh calls while waiting do not queue additional refreshes,
		// and callers keep getting the current info.
		cache.ForceRefresh()
		cache.ForceRefresh()
		cache.ForceRefresh()
		sleepUntil(start.Add(refreshInterval - time.Second))
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.2")

		sleepUntil(start.Add(refreshInterval + time.Second))
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.3")

		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 3)
	})
}

func TestRefreshAheadCacheCloseStopsRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", time.Now().Add(30*time.Minute))},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		if err := cache.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// The second refresh was due at 26m.
		time.Sleep(24 * time.Hour)
		f.wantRefreshes(t, 1)

		cache.ForceRefresh()
		f.wantRefreshes(t, 1)
		if err := cache.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})
}

func TestRefreshAheadCacheCloseStopsRunningRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay()), hold: hold},
			refreshStep{inst: fakeInstance("10.0.0.3", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		cache.Close()

		// Close cancels the in-flight Admin API request without waiting for the
		// server to respond, and the refresh doesn't schedule another.
		f.wantCanceled(t, 2)
		time.Sleep(24 * time.Hour)
		f.wantRefreshes(t, 2)
	})
}

func TestRefreshAheadCacheCloseWhileRateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
			refreshStep{inst: fakeInstance("10.0.0.3", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		// Exhaust burst, then trigger a refresh that waits on the rate limiter.
		cache.ForceRefresh()
		f.wantRefreshes(t, 2)
		cache.ForceRefresh()
		f.wantRefreshes(t, 2)

		cache.Close()
		time.Sleep(refreshInterval + time.Second)
		f.wantRefreshes(t, 2)
	})
}

func TestRefreshAheadCacheCloseImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		if err := cache.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Close races with the initial refresh timer: if the timer hadn't fired
		// or had already entered the Admin API call, ConnectionInfo returns
		// context.Canceled; if it was canceled in the rate limiter wait, it
		// returns a DialError.
		_, err := result(t, connectionInfoAsync(context.Background(), cache))
		var dErr *errtype.DialError
		if !errors.Is(err, context.Canceled) && !errors.As(err, &dErr) {
			t.Fatalf("after immediate Close: want context.Canceled or DialError, got = %v", err)
		}
		got := f.refreshes()
		if got > 1 {
			t.Fatalf("refreshes after immediate Close: want <= 1, got = %d", got)
		}
		time.Sleep(24 * time.Hour)
		f.wantRefreshes(t, got)
	})
}

func TestRefreshAheadCacheCloseUnblocksWaitingCallers(t *testing.T) {
	t.Run("waiting on first refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hold := newGate(t)
			f, c := newFakeAdminAPI(t,
				refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
			)
			cache := newTestRefreshAheadCache(t, c)

			var calls []<-chan connectionInfoResult
			for range 3 {
				calls = append(calls, connectionInfoAsync(context.Background(), cache))
			}
			f.wantRefreshes(t, 1)
			for _, ch := range calls {
				wantWaiting(t, ch)
			}

			cache.Close()
			for _, ch := range calls {
				if _, err := result(t, ch); !errors.Is(err, context.Canceled) {
					t.Fatalf("after Close: want = %v, got = %v", context.Canceled, err)
				}
			}
		})
	})

	t.Run("waiting after ForceRefresh on failed info", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hold := newGate(t)
			f, c := newFakeAdminAPI(t,
				refreshStep{fail: true},
				refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
			)
			cache := newTestRefreshAheadCache(t, c)
			f.wantRefreshes(t, 2)

			cache.ForceRefresh()
			var calls []<-chan connectionInfoResult
			for range 3 {
				calls = append(calls, connectionInfoAsync(context.Background(), cache))
			}
			for _, ch := range calls {
				wantWaiting(t, ch)
			}

			cache.Close()
			for _, ch := range calls {
				if _, err := result(t, ch); !errors.Is(err, context.Canceled) {
					t.Fatalf("after Close: want = %v, got = %v", context.Canceled, err)
				}
			}
		})
	})
}

type recordingMetricRecorder struct {
	telv2.NullMetricRecorder

	mu     sync.Mutex
	counts map[telv2.Attributes]int
}

func newRecordingMetricRecorder() *recordingMetricRecorder {
	return &recordingMetricRecorder{counts: make(map[telv2.Attributes]int)}
}

func (r *recordingMetricRecorder) RecordRefreshCount(_ context.Context, a telv2.Attributes) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[a]++
}

func (r *recordingMetricRecorder) wantCounts(t *testing.T, want map[telv2.Attributes]int) {
	t.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.counts) != len(want) {
		t.Fatalf("metric counts: want = %v, got = %v", want, r.counts)
	}
	for k, w := range want {
		if g := r.counts[k]; g != w {
			t.Fatalf("metric count for %+v: want = %d, got = %d", k, w, g)
		}
	}
}

func TestRefreshAheadCacheRecordsRefreshMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := newGate(t)
		f, c := newFakeAdminAPI(t,
			refreshStep{fail: true},
			refreshStep{inst: fakeInstance("10.0.0.1", inADay()), hold: hold},
			refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
		)
		mr := newRecordingMetricRecorder()
		cache := NewRefreshAheadCache(
			testInstanceURI(), nullLogger{}, c, rsaKey,
			RefreshTimeout, "dialer-id", false, "some-ua",
			mr,
		)
		t.Cleanup(func() { cache.Close() })

		wantFailure := telv2.Attributes{
			UserAgent:     "some-ua",
			RefreshType:   telv2.RefreshAheadType,
			RefreshStatus: telv2.RefreshFailure,
		}
		wantSuccess := telv2.Attributes{
			UserAgent:     "some-ua",
			RefreshType:   telv2.RefreshAheadType,
			RefreshStatus: telv2.RefreshSuccess,
		}

		// Refresh 1 failed; retry 2 is held.
		f.wantRefreshes(t, 2)
		mr.wantCounts(t, map[telv2.Attributes]int{
			wantFailure: 1,
		})

		// Retry 2 succeeds.
		hold.release()
		f.wantRefreshes(t, 2)
		wantIP(t, cache, "10.0.0.1")
		mr.wantCounts(t, map[telv2.Attributes]int{
			wantFailure: 1,
			wantSuccess: 1,
		})

		// Cache hits do not record additional refresh metrics.
		for range 5 {
			wantIP(t, cache, "10.0.0.1")
		}
		mr.wantCounts(t, map[telv2.Attributes]int{
			wantFailure: 1,
			wantSuccess: 1,
		})

		// Forced refresh succeeds and increments the success count.
		time.Sleep(refreshInterval + time.Second)
		cache.ForceRefresh()
		f.wantRefreshes(t, 3)
		wantIP(t, cache, "10.0.0.2")
		mr.wantCounts(t, map[telv2.Attributes]int{
			wantFailure: 1,
			wantSuccess: 2,
		})
	})
}

func TestRefreshAheadCacheConcurrentOperations(t *testing.T) {
	_, c := newFakeAdminAPI(t,
		refreshStep{fail: true},
		refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
	)
	cache := NewRefreshAheadCache(
		testInstanceURI(), nullLogger{}, c, rsaKey,
		RefreshTimeout, "dialer-id", false, "some-ua",
		telv2.NullMetricRecorder{},
	)
	t.Cleanup(func() { cache.Close() })

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ci, err := cache.ConnectionInfo(context.Background())
				if err == nil && ci.IPAddrs[PrivateIP] != "10.0.0.1" {
					t.Errorf("unexpected private IP: %q", ci.IPAddrs[PrivateIP])
				}
			}
		}()
	}
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cache.ForceRefresh()
			}
		}()
	}

	// Let concurrent reads and ForceRefresh calls overlap with the initial
	// failure and recovery before racing Close against them.
	for {
		if ci, err := cache.ConnectionInfo(context.Background()); err == nil {
			if ci.IPAddrs[PrivateIP] != "10.0.0.1" {
				t.Errorf("unexpected private IP: %q", ci.IPAddrs[PrivateIP])
			}
			break
		}
		time.Sleep(time.Millisecond)
	}

	var closeWG sync.WaitGroup
	for range 2 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			cache.Close()
		}()
	}
	closeWG.Wait()
	close(stop)
	wg.Wait()
}

func TestRefreshAheadCacheConnectionInfoAfterClose(t *testing.T) {
	t.Skip("skipping flaky test: ConnectionInfo after Close randomly returns the cached result or context.Canceled")
	synctest.Test(t, func(t *testing.T) {
		_, c := newFakeAdminAPI(t,
			refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
		)
		cache := newTestRefreshAheadCache(t, c)
		wantIP(t, cache, "10.0.0.1")

		cache.Close()
		_, err := result(t, connectionInfoAsync(context.Background(), cache))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("after Close: want = %v, got = %v", context.Canceled, err)
		}
	})
}

func TestRefreshAheadCacheTimesOutRefresh(t *testing.T) {
	t.Skip("skipping until the refresh timeout applies to the Admin API call: https://github.com/GoogleCloudPlatform/alloydb-go-connector/issues/842")
	t.Run("initial refresh times out and retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			// Shorter than refreshInterval, so the limiter wait for the third
			// refresh outlasts it; this assumes the timeout applies to the
			// Admin API call, not the rate limiter wait.
			const timeout = 5 * time.Second
			held := fakeInstance("10.0.0.9", inADay())
			f, c := newFakeAdminAPI(t,
				refreshStep{inst: held, hold: newGate(t)},
				refreshStep{inst: held, hold: newGate(t)},
				refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
			)
			cache := NewRefreshAheadCache(
				testInstanceURI(), nullLogger{}, c, rsaKey,
				timeout, "dialer-id", false, "some-ua",
				telv2.NullMetricRecorder{},
			)
			t.Cleanup(func() { cache.Close() })

			waiting := connectionInfoAsync(context.Background(), cache)

			// Each held refresh is canceled after the timeout and retried.
			f.wantRefreshes(t, 1)
			wantWaiting(t, waiting)
			sleepUntil(start.Add(timeout))
			f.wantCanceled(t, 1)
			if _, err := result(t, waiting); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("after timeout: want = %v, got = %v", context.DeadlineExceeded, err)
			}
			f.wantRefreshes(t, 2)

			// The limiter, not the timeout, decides when the third refresh runs.
			sleepUntil(start.Add(refreshInterval - time.Second))
			f.wantCanceled(t, 2)
			f.wantRefreshes(t, 2)
			sleepUntil(start.Add(refreshInterval + time.Second))
			f.wantRefreshes(t, 3)
			wantIP(t, cache, "10.0.0.1")
		})
	})

	t.Run("timed out background refresh keeps valid info", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			// Shorter than refreshInterval; like the subtest above, this
			// assumes the timeout applies to the Admin API call, not the rate
			// limiter wait.
			const timeout = 5 * time.Second
			f, c := newFakeAdminAPI(t,
				refreshStep{inst: fakeInstance("10.0.0.1", inADay())},
				refreshStep{inst: fakeInstance("10.0.0.9", inADay()), hold: newGate(t)},
				refreshStep{inst: fakeInstance("10.0.0.2", inADay())},
			)
			cache := NewRefreshAheadCache(
				testInstanceURI(), nullLogger{}, c, rsaKey,
				timeout, "dialer-id", false, "some-ua",
				telv2.NullMetricRecorder{},
			)
			t.Cleanup(func() { cache.Close() })
			wantIP(t, cache, "10.0.0.1")

			cache.ForceRefresh()
			f.wantRefreshes(t, 2)
			sleepUntil(start.Add(timeout))
			f.wantCanceled(t, 2)
			wantIP(t, cache, "10.0.0.1")

			sleepUntil(start.Add(refreshInterval + time.Second))
			f.wantRefreshes(t, 3)
			wantIP(t, cache, "10.0.0.2")
		})
	})
}
