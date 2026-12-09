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
		f := &fakeNetResolver{}
		got, err := NewDNSResolver(f).Resolve(ctx, testURI)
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
		got, err := NewDNSResolver(f).Resolve(ctx, testEndpoint)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != want {
			t.Errorf("Resolve() = %+v, want %+v", got, want)
		}
		if f.lastQuery != testEndpoint {
			t.Errorf("LookupTXT query = %q, want %q", f.lastQuery, testEndpoint)
		}
	})

	t.Run("whitespace around the record is trimmed", func(t *testing.T) {
		f := &fakeNetResolver{records: []string{"  " + testURI + "  "}}
		got, err := NewDNSResolver(f).Resolve(ctx, testEndpoint)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != want {
			t.Errorf("Resolve() = %+v, want %+v", got, want)
		}
	})

	t.Run("domain name normalizes case and preserves trailing dot", func(t *testing.T) {
		f := &fakeNetResolver{records: []string{testURI}}
		r := NewDNSResolver(f)
		for _, tc := range []struct {
			name       string
			wantQuery  string
			wantDomain string
		}{
			{
				name:       testEndpoint + ".",
				wantQuery:  testEndpoint + ".",
				wantDomain: testEndpoint + ".",
			},
			{
				name:       "MY-ENDPOINT.Global.AlloyDB-PSA.goog.",
				wantQuery:  "MY-ENDPOINT.Global.AlloyDB-PSA.goog.",
				wantDomain: testEndpoint + ".",
			},
			{
				name:       "MY-ENDPOINT.Global.AlloyDB-PSA.goog",
				wantQuery:  "MY-ENDPOINT.Global.AlloyDB-PSA.goog",
				wantDomain: testEndpoint,
			},
		} {
			got, err := r.Resolve(ctx, tc.name)
			if err != nil {
				t.Fatalf("Resolve(%q) unexpected error: %v", tc.name, err)
			}
			wantTarget := DialTarget{URI: mustParse(t, testURI), DomainName: tc.wantDomain}
			if got != wantTarget {
				t.Errorf("Resolve(%q) = %+v, want %+v", tc.name, got, wantTarget)
			}
			if f.lastQuery != tc.wantQuery {
				t.Errorf("Resolve(%q) LookupTXT query = %q, want %q", tc.name, f.lastQuery, tc.wantQuery)
			}
		}
	})

	t.Run("single TXT record with domain-scoped project", func(t *testing.T) {
		domainURI := "projects/google.com:my-proj/locations/us-central1/clusters/my-cluster/instances/my-inst"
		f := &fakeNetResolver{records: []string{domainURI}}
		got, err := NewDNSResolver(f).Resolve(ctx, testEndpoint)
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
	}
	for _, tc := range errTCs {
		t.Run(tc.desc, func(t *testing.T) {
			_, err := NewDNSResolver(tc.resolver).Resolve(ctx, tc.name)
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
