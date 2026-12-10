// Copyright 2026 Google LLC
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
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/alloydbconn/errtype"
)

const (
	testURI      = "projects/my-proj/locations/us-central1/clusters/my-cluster/instances/my-inst"
	testEndpoint = "my-endpoint.global.alloydb-psa.goog"
)

type fakeNetResolver struct {
	records   []string
	err       error
	calls     int
	lastQuery string
}

func (f *fakeNetResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	f.calls++
	f.lastQuery = name
	return f.records, f.err
}

func mustParse(t *testing.T, s string) InstanceURI {
	t.Helper()
	u, err := ParseInstURI(s)
	if err != nil {
		t.Fatalf("ParseInstURI(%q): %v", s, err)
	}
	return u
}

// testAllowlist allows any instance in the project of testURI.
func testAllowlist(t *testing.T) Allowlist {
	t.Helper()
	a, err := NewAllowlist([]string{"projects/my-proj"})
	if err != nil {
		t.Fatalf("NewAllowlist: %v", err)
	}
	return a
}

func TestNewAllowlistErrors(t *testing.T) {
	tcs := []string{
		"",
		"my-proj",
		"projects/",
		"projects/my-proj/",
		"projects/my-proj/locations/us-central1",
		"projects/my-proj/locations/us-central1/clusters/",
		"projects/my-proj/locations/us-central1/clusters/my-cluster/",
		"projects/my-proj/locations/us-central1/clusters/my-cluster/instances/",
		"projects/my-proj/locations/us-central1/clusters/my-cluster/instances/my-inst/extra",
		"projects/my-proj/clusters/my-cluster",
		" projects/my-proj",
		"x/projects/my-proj",
	}
	for _, tc := range tcs {
		t.Run(tc, func(t *testing.T) {
			_, err := NewAllowlist([]string{"projects/other-proj", tc})
			var cfgErr *errtype.ConfigError
			if !errors.As(err, &cfgErr) {
				t.Errorf("NewAllowlist(%q): want *errtype.ConfigError, got %T: %v", tc, err, err)
			}
		})
	}
}

func TestAllowlistAllows(t *testing.T) {
	u := mustParse(t, testURI)
	tcs := []struct {
		desc    string
		targets []string
		want    bool
	}{
		{desc: "no targets", targets: nil, want: false},
		{desc: "matching project", targets: []string{"projects/my-proj"}, want: true},
		{desc: "other project", targets: []string{"projects/other-proj"}, want: false},
		{desc: "project prefix is not a match", targets: []string{"projects/my-pro"}, want: false},
		{
			desc:    "matching cluster",
			targets: []string{"projects/my-proj/locations/us-central1/clusters/my-cluster"},
			want:    true,
		},
		{
			desc:    "cluster in other region",
			targets: []string{"projects/my-proj/locations/us-east1/clusters/my-cluster"},
			want:    false,
		},
		{
			desc:    "other cluster",
			targets: []string{"projects/my-proj/locations/us-central1/clusters/other-cluster"},
			want:    false,
		},
		{
			desc:    "cluster prefix is not a match",
			targets: []string{"projects/my-proj/locations/us-central1/clusters/my-clust"},
			want:    false,
		},
		{desc: "matching instance", targets: []string{testURI}, want: true},
		{
			desc:    "other instance in cluster",
			targets: []string{"projects/my-proj/locations/us-central1/clusters/my-cluster/instances/other-inst"},
			want:    false,
		},
		{
			desc:    "any matching target",
			targets: []string{"projects/other-proj", testURI},
			want:    true,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			a, err := NewAllowlist(tc.targets)
			if err != nil {
				t.Fatalf("NewAllowlist(%q): %v", tc.targets, err)
			}
			if got := a.Allows(u); got != tc.want {
				t.Errorf("Allows(%q) with targets %q = %v, want %v", testURI, tc.targets, got, tc.want)
			}
		})
	}

	t.Run("domain-scoped project", func(t *testing.T) {
		const uri = "projects/google.com:my-proj/locations/us-central1/clusters/my-cluster/instances/my-inst"
		a, err := NewAllowlist([]string{"projects/google.com:my-proj"})
		if err != nil {
			t.Fatalf("NewAllowlist: %v", err)
		}
		if !a.Allows(mustParse(t, uri)) {
			t.Errorf("Allows(%q) = false, want true", uri)
		}
	})
}

func TestIsValidDomain(t *testing.T) {
	tcs := []struct {
		in   string
		want bool
	}{
		{in: testEndpoint, want: true},
		{in: testEndpoint + ".", want: true},
		{in: "My-Endpoint.Alloydb-psa.goog", want: true},
		{in: "localhost", want: false},
		{in: "", want: false},
		{in: testURI, want: false},
		{in: "bad_host!.goog", want: false},
	}
	for _, tc := range tcs {
		t.Run(tc.in, func(t *testing.T) {
			if got := IsValidDomain(tc.in); got != tc.want {
				t.Errorf("IsValidDomain(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestDialTarget(t *testing.T) {
	u := mustParse(t, testURI)

	plain := DialTarget{URI: u}
	if plain.HasDomainName() {
		t.Error("HasDomainName() = true for a URI-only instance")
	}
	if got, want := plain.String(), "my-proj.us-central1.my-cluster.my-inst"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}

	viaDNS := DialTarget{URI: u, DomainName: testEndpoint}
	if !viaDNS.HasDomainName() {
		t.Error("HasDomainName() = false for a DNS-resolved instance")
	}
	if got, want := viaDNS.String(), testEndpoint+" -> my-proj.us-central1.my-cluster.my-inst"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	// The instance identity must not depend on how it was addressed.
	if viaDNS.URI != plain.URI {
		t.Errorf("URI differs between DNS and URI addressing: %+v vs %+v", viaDNS.URI, plain.URI)
	}
}

func TestURIResolver(t *testing.T) {
	ctx := context.Background()
	r := NewURIResolver()
	got, err := r.Resolve(ctx, testURI)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := (DialTarget{URI: mustParse(t, testURI)}); got != want {
		t.Errorf("Resolve() = %+v, want %+v", got, want)
	}

	_, err = r.Resolve(ctx, testEndpoint)
	var cfgErr *errtype.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Errorf("NewURIResolver() must not resolve DNS names; got %T: %v", err, err)
	}
}

func TestDNSResolver(t *testing.T) {
	ctx := context.Background()
	want := DialTarget{URI: mustParse(t, testURI), DomainName: testEndpoint}

	t.Run("instance URI is accepted without DNS lookup", func(t *testing.T) {
		// The allowlist only restricts the targets of DNS names.
		f := &fakeNetResolver{}
		got, err := NewDNSResolver(f, Allowlist{}).Resolve(ctx, testURI)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if wantURI := (DialTarget{URI: mustParse(t, testURI)}); got != wantURI {
			t.Errorf("Resolve() = %+v, want %+v", got, wantURI)
		}
		if f.calls != 0 {
			t.Errorf("LookupTXT calls = %d, want 0", f.calls)
		}
	})

	t.Run("single TXT record", func(t *testing.T) {
		f := &fakeNetResolver{records: []string{testURI}}
		got, err := NewDNSResolver(f, testAllowlist(t)).Resolve(ctx, testEndpoint)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != want {
			t.Errorf("Resolve() = %+v, want %+v", got, want)
		}
		if f.lastQuery != testEndpoint+"." {
			t.Errorf("LookupTXT query = %q, want absolute FQDN %q", f.lastQuery, testEndpoint+".")
		}
	})

	t.Run("whitespace around the record is trimmed", func(t *testing.T) {
		f := &fakeNetResolver{records: []string{"  " + testURI + "  "}}
		got, err := NewDNSResolver(f, testAllowlist(t)).Resolve(ctx, testEndpoint)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != want {
			t.Errorf("Resolve() = %+v, want %+v", got, want)
		}
	})

	t.Run("domain name is normalized (case, trailing dot)", func(t *testing.T) {
		f := &fakeNetResolver{records: []string{testURI}}
		r := NewDNSResolver(f, testAllowlist(t))
		for _, tc := range []struct {
			name      string
			wantQuery string
		}{
			{name: testEndpoint + ".", wantQuery: testEndpoint + "."},
			{name: "MY-ENDPOINT.Global.AlloyDB-PSA.goog", wantQuery: "MY-ENDPOINT.Global.AlloyDB-PSA.goog."},
		} {
			got, err := r.Resolve(ctx, tc.name)
			if err != nil {
				t.Fatalf("Resolve(%q) unexpected error: %v", tc.name, err)
			}
			if got != want {
				t.Errorf("Resolve(%q) = %+v, want %+v", tc.name, got, want)
			}
			if f.lastQuery != tc.wantQuery {
				t.Errorf("Resolve(%q) LookupTXT query = %q, want %q", tc.name, f.lastQuery, tc.wantQuery)
			}
		}
	})

	t.Run("single TXT record with domain-scoped project", func(t *testing.T) {
		domainURI := "projects/google.com:my-proj/locations/us-central1/clusters/my-cluster/instances/my-inst"
		f := &fakeNetResolver{records: []string{domainURI}}
		allowed, err := NewAllowlist([]string{domainURI})
		if err != nil {
			t.Fatalf("NewAllowlist: %v", err)
		}
		got, err := NewDNSResolver(f, allowed).Resolve(ctx, testEndpoint)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantDomain := DialTarget{URI: mustParse(t, domainURI), DomainName: testEndpoint}
		if got != wantDomain {
			t.Errorf("Resolve() = %+v, want %+v", got, wantDomain)
		}
	})

	errTCs := []struct {
		desc     string
		name     string
		resolver *fakeNetResolver
		wantCfg  bool // ConfigError if true, RefreshError otherwise
	}{
		{
			desc:     "invalid name",
			name:     "not a domain",
			resolver: &fakeNetResolver{},
			wantCfg:  true,
		},
		{
			desc:     "URI with relative path segments",
			name:     testURI + "/../../other",
			resolver: &fakeNetResolver{},
			wantCfg:  true,
		},
		{
			desc:     "URI with query string",
			name:     testURI + "?alt=json&foo=bar",
			resolver: &fakeNetResolver{},
			wantCfg:  true,
		},
		{
			desc:     "lookup error",
			name:     testEndpoint,
			resolver: &fakeNetResolver{err: errors.New("dns down")},
			wantCfg:  false,
		},
		{
			desc:     "zero records",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{}},
			wantCfg:  true,
		},
		{
			desc:     "multiple records",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{testURI, testURI}},
			wantCfg:  true,
		},
		{
			desc:     "record is not an instance URI",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{"unrelated"}},
			wantCfg:  true,
		},
		{
			desc:     "record has leading prefix",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{"prefix/" + testURI}},
			wantCfg:  true,
		},
		{
			desc:     "record has relative path segments",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{testURI + "/../../other"}},
			wantCfg:  true,
		},
		{
			desc:     "record has dot-dot in location",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{"projects/my-proj/locations/../clusters/my-cluster/instances/my-inst"}},
			wantCfg:  true,
		},
		{
			desc:     "record has query string",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{testURI + "?alt=json&foo=bar"}},
			wantCfg:  true,
		},
		{
			desc:     "record has fragment",
			name:     testEndpoint,
			resolver: &fakeNetResolver{records: []string{testURI + "#frag"}},
			wantCfg:  true,
		},
		{
			desc: "record points to an instance that is not allowed",
			name: testEndpoint,
			resolver: &fakeNetResolver{records: []string{
				"projects/other-proj/locations/us-central1/clusters/my-cluster/instances/my-inst",
			}},
			wantCfg: true,
		},
	}
	for _, tc := range errTCs {
		t.Run(tc.desc, func(t *testing.T) {
			_, err := NewDNSResolver(tc.resolver, testAllowlist(t)).Resolve(ctx, tc.name)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var cfgErr *errtype.ConfigError
			var refErr *errtype.RefreshError
			switch {
			case tc.wantCfg && !errors.As(err, &cfgErr):
				t.Errorf("want *errtype.ConfigError, got %T: %v", err, err)
			case !tc.wantCfg && !errors.As(err, &refErr):
				t.Errorf("want *errtype.RefreshError, got %T: %v", err, err)
			}
		})
	}
}

func TestDNSResolverProjectNumberHint(t *testing.T) {
	ctx := context.Background()
	const numberURI = "projects/123456789/locations/us-central1/clusters/my-cluster/instances/my-inst"
	const hint = "names the project by number"

	tcs := []struct {
		desc     string
		targets  []string
		record   string
		wantHint bool
	}{
		{
			desc:     "record uses number, targets use project ID",
			targets:  []string{"projects/my-proj"},
			record:   numberURI,
			wantHint: true,
		},
		{
			desc:     "record uses number, a target uses a different number",
			targets:  []string{"projects/my-proj", "projects/987654321"},
			record:   numberURI,
			wantHint: false,
		},
		{
			desc:     "record uses project ID",
			targets:  []string{"projects/my-proj"},
			record:   "projects/other-proj/locations/us-central1/clusters/my-cluster/instances/my-inst",
			wantHint: false,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			a, err := NewAllowlist(tc.targets)
			if err != nil {
				t.Fatalf("NewAllowlist(%q): %v", tc.targets, err)
			}
			f := &fakeNetResolver{records: []string{tc.record}}
			_, err = NewDNSResolver(f, a).Resolve(ctx, testEndpoint)
			var cfgErr *errtype.ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("want *errtype.ConfigError, got %T: %v", err, err)
			}
			if got := strings.Contains(err.Error(), hint); got != tc.wantHint {
				t.Errorf("error %q contains hint = %v, want %v", err, got, tc.wantHint)
			}
		})
	}
}

func TestIsProjectNumber(t *testing.T) {
	tcs := map[string]bool{
		"123456789":          true,
		"my-proj":            false,
		"google.com:my-proj": false,
		"proj123":            false,
		"":                   false,
	}
	for in, want := range tcs {
		if got := isProjectNumber(in); got != want {
			t.Errorf("isProjectNumber(%q) = %v, want %v", in, got, want)
		}
	}
}
