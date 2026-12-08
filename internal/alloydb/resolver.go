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
	"fmt"
	"regexp"
	"slices"
	"strings"

	"cloud.google.com/go/alloydbconn/errtype"
)

// domainNameRegex matches a well-formed domain name in accordance with
// RFC 1035, RFC 1123 and RFC 2181. A trailing dot is permitted.
var domainNameRegex = regexp.MustCompile(
	`^(?:[_a-z0-9](?:[_a-z0-9-]{0,61}[a-z0-9])?\.)+(?:[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?)?$`,
)

// IsValidDomain reports whether dn is a well-formed domain name.
func IsValidDomain(dn string) bool {
	return domainNameRegex.MatchString(strings.ToLower(dn))
}

// DialTarget is the result of resolving the instance string passed to
// Dial. It keeps the instance identity (URI) separate from how the caller
// addressed it (DomainName), so that InstanceURI remains a pure identity that
// is safe to use as a cache or metrics key.
type DialTarget struct {
	// URI identifies the AlloyDB instance.
	URI InstanceURI
	// DomainName is the normalized DNS name (lowercase, no trailing dot) that
	// resolved to URI, e.g. a write endpoint. It is empty when the caller
	// passed an instance URI.
	DomainName string
}

// HasDomainName reports whether the instance was resolved from a DNS name.
func (r DialTarget) HasDomainName() bool {
	return r.DomainName != ""
}

// String returns a representation for logs: "<domain> -> <instance>" when
// resolved from a DNS name, otherwise the instance short-hand.
func (r DialTarget) String() string {
	if r.HasDomainName() {
		return fmt.Sprintf("%s -> %s", r.DomainName, r.URI.String())
	}
	return r.URI.String()
}

// InstanceResolver resolves a user-provided instance string.
type InstanceResolver interface {
	// Resolve accepts a name and returns the instance it refers to. If the
	// name cannot be resolved, it returns an error.
	Resolve(ctx context.Context, name string) (DialTarget, error)
}

// NewURIResolver returns an InstanceResolver that only parses instance URIs.
// It does not use DNS.
func NewURIResolver() InstanceResolver {
	return uriResolver{}
}

// uriResolver parses instance URIs.
type uriResolver struct{}

// Resolve parses name as an instance URI.
func (uriResolver) Resolve(_ context.Context, name string) (DialTarget, error) {
	u, err := ParseInstURI(name)
	if err != nil {
		return DialTarget{}, err
	}
	return DialTarget{URI: u}, nil
}

// NetResolver groups the methods on net.Resolver that are used by the DNS
// resolver. This allows an application (or a test) to replace
// net.DefaultResolver with a custom implementation.
type NetResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// allowedTargetRegex matches a project URI (projects/<PROJECT>), a cluster
// URI (projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>), or an
// instance URI. Like instURIRegex, it permits legacy "domain-scoped" projects
// (e.g. "google.com:PROJECT").
var allowedTargetRegex = regexp.MustCompile(
	`^projects/([^/]+)(?:/locations/([^/:]+)/clusters/([^/:]+)(?:/instances/([^/:]+))?)?$`,
)

// allowedTarget is a project, cluster, or instance that a DNS name may
// resolve to. Empty fields match any value.
type allowedTarget struct {
	project string
	region  string
	cluster string
	name    string
}

// matches reports whether u is the target instance or belongs to the target
// project or cluster.
func (a allowedTarget) matches(u InstanceURI) bool {
	if a.project != u.project {
		return false
	}
	if a.cluster != "" && (a.region != u.region || a.cluster != u.cluster) {
		return false
	}
	return a.name == "" || a.name == u.name
}

// Allowlist holds the projects, clusters, and instances that DNS names may
// resolve to. The zero value allows no instances.
type Allowlist struct {
	targets []allowedTarget
}

// NewAllowlist parses targets, each of which is a project URI
// (projects/<PROJECT>), a cluster URI
// (projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>), or an instance
// URI. It returns a ConfigError if a target is malformed.
func NewAllowlist(targets []string) (Allowlist, error) {
	a := Allowlist{targets: make([]allowedTarget, 0, len(targets))}
	for _, t := range targets {
		m := allowedTargetRegex.FindStringSubmatch(t)
		if m == nil {
			return Allowlist{}, errtype.NewConfigError(
				"invalid allowed target, expected projects/<PROJECT>, projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>, or projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE>",
				t,
			)
		}
		a.targets = append(a.targets, allowedTarget{
			project: m[1],
			region:  m[2],
			cluster: m[3],
			name:    m[4],
		})
	}
	return a, nil
}

// Allows reports whether u is an allowed instance or belongs to an allowed
// project or cluster.
func (a Allowlist) Allows(u InstanceURI) bool {
	return slices.ContainsFunc(a.targets, func(t allowedTarget) bool {
		return t.matches(u)
	})
}

// hasProjectNumber reports whether any target names its project by number.
func (a Allowlist) hasProjectNumber() bool {
	return slices.ContainsFunc(a.targets, func(t allowedTarget) bool {
		return isProjectNumber(t.project)
	})
}

// isProjectNumber reports whether project is a project number rather than a
// project ID. Project IDs must start with a letter, so an all-digit project
// is a number.
func isProjectNumber(project string) bool {
	if project == "" {
		return false
	}
	for _, r := range project {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// NewDNSResolver returns an InstanceResolver that accepts an instance URI or
// resolves a DNS name (e.g. an AlloyDB write endpoint) whose TXT record holds
// an instance URI. A DNS name must resolve to an instance that allowed
// allows; instance URIs are accepted as is.
func NewDNSResolver(r NetResolver, allowed Allowlist) InstanceResolver {
	return dnsResolver{r: r, allowed: allowed}
}

// dnsResolver resolves DNS names into instance URIs using TXT records.
type dnsResolver struct {
	r NetResolver
	// allowed holds the instances that a DNS name may resolve to. It guards
	// against a tampered or misconfigured TXT record redirecting connections
	// to an unintended instance.
	allowed Allowlist
}

// Resolve returns the instance for name. name may be an instance URI or a
// valid domain name whose TXT record holds the URI of an allowed instance.
// A TXT record holding the URI of an instance that is not allowed returns a
// ConfigError.
func (d dnsResolver) Resolve(ctx context.Context, name string) (DialTarget, error) {
	if u, err := ParseInstURI(name); err == nil {
		return DialTarget{URI: u}, nil
	}
	if !IsValidDomain(name) {
		return DialTarget{}, errtype.NewConfigError(
			"invalid instance URI or domain name, expected projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE> or a valid DNS domain name",
			name,
		)
	}
	u, err := d.queryTXT(ctx, name)
	if err != nil {
		return DialTarget{}, err
	}
	if !d.allowed.Allows(u) {
		msg := fmt.Sprintf("TXT record for %q points to %s, which is not an allowed target", name, u.URI())
		// AlloyDB write endpoint TXT records name the project by number, while
		// users often write the project ID. Matching is exact, so point out
		// the likely mismatch.
		if isProjectNumber(u.project) && !d.allowed.hasProjectNumber() {
			msg += fmt.Sprintf(
				"; the record names the project by number, so allowed targets must too (e.g. projects/%s) rather than by project ID",
				u.project,
			)
		}
		return DialTarget{}, errtype.NewConfigError(msg, name)
	}
	return DialTarget{URI: u, DomainName: normalizeDomain(name)}, nil
}

// normalizeDomain lowercases dn and strips a trailing dot, so that equivalent
// spellings of a DNS name map to the same cache entry and TLS server name.
func normalizeDomain(dn string) string {
	return strings.ToLower(strings.TrimSuffix(dn, "."))
}

// queryTXT looks up the TXT record for domainName and returns the instance
// URI it contains.
//
// AlloyDB write endpoints publish exactly one TXT record holding the instance
// URI.
//
// Errors:
//   - a failed DNS lookup returns a RefreshError (transient)
//   - zero or multiple records, or a record that is not a valid instance URI,
//     returns a ConfigError (non-transient)
func (d dnsResolver) queryTXT(ctx context.Context, domainName string) (InstanceURI, error) {
	// Canonicalize to an absolute FQDN (trailing dot) so DNS resolvers
	// (e.g. Kubernetes ndots: 5) never append /etc/resolv.conf search
	// domains to write-endpoint TXT lookups.
	fqdn := domainName
	if !strings.HasSuffix(fqdn, ".") {
		fqdn += "."
	}
	records, err := d.r.LookupTXT(ctx, fqdn)
	if err != nil {
		return InstanceURI{}, errtype.NewRefreshError(
			fmt.Sprintf("failed to look up TXT record for %q", domainName),
			domainName,
			err,
		)
	}
	if len(records) != 1 {
		return InstanceURI{}, errtype.NewConfigError(
			fmt.Sprintf("expected exactly 1 TXT record for %q, found %d", domainName, len(records)),
			domainName,
		)
	}
	u, err := ParseInstURI(strings.TrimSpace(records[0]))
	if err != nil {
		return InstanceURI{}, errtype.NewConfigError(
			fmt.Sprintf("TXT record for %q is not a valid instance URI", domainName),
			domainName,
		)
	}
	return u, nil
}
