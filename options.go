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

package alloydbconn

import (
	"context"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/alloydbconn/debug"
	"cloud.google.com/go/alloydbconn/errtype"
	"cloud.google.com/go/alloydbconn/internal/alloydb"
	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/oauth2adapt"
	"golang.org/x/net/proxy"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

const (
	// CloudPlatformScope is the default OAuth2 scope set on the API client.
	CloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	// AlloyDBLoginScope is the OAuth2 scope used for IAM Authentication.
	AlloyDBLoginScope = "https://www.googleapis.com/auth/alloydb.login"

	// Default GDU API Domain.
	defaultUniverseDomain = "googleapis.com"
	// universeDomainEnvVar is the environment variable that sets the universe
	// domain when WithUniverseDomain is not used.
	universeDomainEnvVar = "GOOGLE_CLOUD_UNIVERSE_DOMAIN"
	// defaultFailoverPeriod is how often a Dialer checks whether a DNS name
	// passed to Dial points to a different instance.
	defaultFailoverPeriod = 30 * time.Second
)

// An Option is an option for configuring a Dialer.
type Option func(d *dialerConfig)

func newDialerConfig(opts ...Option) (*dialerConfig, error) {
	d := &dialerConfig{
		refreshTimeout: alloydb.RefreshTimeout,
		dialFunc:       proxy.Dial,
		logger:         nullLogger{},
		userAgents:     []string{userAgent},
		failoverPeriod: defaultFailoverPeriod,
	}
	for _, opt := range opts {
		opt(d)
	}

	badPairs := map[bool]string{
		d.disableMetadataExchange && d.useIAMAuthN:                                    "incompatible options: WithOptOutOfAdvancedConnectionCheck cannot be used with WithIAMAuthN",
		d.credentialsFile != "" && d.credentialsJSON != nil:                           "incompatible options: WithCredentialsFile cannot be used with WithCredentialsJSON",
		d.credentialsFile != "" && d.tokenProvider != nil:                             "incompatible options: WithCredentialsFile cannot be used with WithTokenSource",
		d.credentialsJSON != nil && d.tokenProvider != nil:                            "incompatible options: WithCredentialsJSON cannot be used with WithTokenSource",
		d.credentials != nil && d.credentialsFile != "":                               "incompatible options: WithCredentials cannot be used with WithCredentialsFile",
		d.credentials != nil && d.credentialsJSON != nil:                              "incompatible options: WithCredentials cannot be used with WithCredentialsJSON",
		d.credentials != nil && d.tokenProvider != nil:                                "incompatible options: WithCredentials cannot be used with WithTokenSource",
		d.adminAPIEndpoint != "" && d.clientUniverseDomain() != defaultUniverseDomain: "incompatible options: WithAdminAPIEndpoint cannot be used with TPC UniverseDomain",
		d.failoverPeriod < 0:                           "invalid option: WithFailoverPeriod must not be negative",
		d.useDNSResolver && len(d.allowedTargets) == 0: "missing option: DNS resolution requires at least one target in WithDNSAllowedTargets",
	}
	for bad, msg := range badPairs {
		if bad {
			return nil, errors.New(msg)
		}
	}
	if d.useDNSResolver {
		a, err := alloydb.NewAllowlist(d.allowedTargets)
		if err != nil {
			return nil, err
		}
		d.allowlist = a
	}

	// When WithUniverseDomain is not set, fall back to the environment variable
	// that Google Cloud client libraries use for the universe domain. This
	// runs after the checks above so that WithAdminAPIEndpoint is only
	// incompatible with an explicit WithUniverseDomain.
	if d.universeDomain == "" {
		d.universeDomain = os.Getenv(universeDomainEnvVar)
	}

	// When detecting credentials below:
	// - Pass the configured universe domain, which is empty when none is
	//   configured. Passing the default universe domain would override the
	//   universe_domain field of credentials JSON.
	// - Disable async token refresh when lazy refresh is enabled so that
	//   cloud.google.com/go/auth refreshes tokens synchronously within the
	//   caller's request context rather than spawning background goroutines.
	switch {
	case d.credentialsFile != "":
		b, err := os.ReadFile(d.credentialsFile)
		if err != nil {
			return nil, errtype.NewConfigError(err.Error(), "n/a")
		}
		c, err := credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{CloudPlatformScope},
			CredentialsJSON:     b,
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, errtype.NewConfigError(err.Error(), "n/a")
		}
		d.clientOpts = append(d.clientOpts, option.WithAuthCredentials(WithUniverseDomainCredentials(c, d.clientUniverseDomain())))
		// Now rebuild credentials with the Login Scope
		c, err = credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{AlloyDBLoginScope},
			CredentialsJSON:     b,
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, errtype.NewConfigError(err.Error(), "n/a")
		}
		d.iamAuthNTokenProvider = WithUniverseDomainCredentials(c, d.clientUniverseDomain()).TokenProvider
	case d.credentialsJSON != nil:
		c, err := credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{CloudPlatformScope},
			CredentialsJSON:     d.credentialsJSON,
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, errtype.NewConfigError(err.Error(), "n/a")
		}
		d.clientOpts = append(d.clientOpts, option.WithAuthCredentials(WithUniverseDomainCredentials(c, d.clientUniverseDomain())))

		// Now rebuild credentials with the Login Scope
		c, err = credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{AlloyDBLoginScope},
			CredentialsJSON:     d.credentialsJSON,
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, errtype.NewConfigError(err.Error(), "n/a")
		}
		d.iamAuthNTokenProvider = WithUniverseDomainCredentials(c, d.clientUniverseDomain()).TokenProvider
	case d.tokenProvider != nil:
		c := WithUniverseDomainCredentials(auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: d.tokenProvider,
		}), d.clientUniverseDomain())
		d.clientOpts = append(d.clientOpts, option.WithAuthCredentials(c))
		d.iamAuthNTokenProvider = d.tokenProvider
	case d.credentials != nil:
		c := WithUniverseDomainCredentials(d.credentials, d.clientUniverseDomain())
		d.iamAuthNTokenProvider = c.TokenProvider
		d.clientOpts = append(d.clientOpts, option.WithAuthCredentials(c))
	default:
		// If a credentials file, credentials JSON, or a token source was not provided,
		// default to Application Default Credentials.
		c, err := credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{CloudPlatformScope},
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, err
		}
		d.clientOpts = append(d.clientOpts, option.WithAuthCredentials(WithUniverseDomainCredentials(c, d.clientUniverseDomain())))
		c, err = credentials.DetectDefault(&credentials.DetectOptions{
			Scopes:              []string{AlloyDBLoginScope},
			UniverseDomain:      d.universeDomain,
			DisableAsyncRefresh: d.lazyRefresh,
		})
		if err != nil {
			return nil, err
		}
		d.iamAuthNTokenProvider = WithUniverseDomainCredentials(c, d.clientUniverseDomain()).TokenProvider
	}

	if d.iamAuthNTokenProviderOverride != nil {
		d.iamAuthNTokenProvider = d.iamAuthNTokenProviderOverride
	}

	if d.httpClient != nil {
		d.clientOpts = append(d.clientOpts, option.WithHTTPClient(d.httpClient))
	}

	if d.adminAPIEndpoint != "" {
		d.alloydbClientOpts = append(d.alloydbClientOpts, option.WithEndpoint(d.adminAPIEndpoint))
	}

	userAgent := strings.Join(d.userAgents, " ")
	// Add user agent to the end to make sure it's not overridden.
	d.clientOpts = append(d.clientOpts, option.WithUserAgent(userAgent))

	return d, nil
}

// clientUniverseDomain returns the default service domain for a given Cloud
// universe, with the following precedence:
//
// 1. A non-empty option.WithUniverseDomain or similar client option.
// 2. A non-empty GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable.
// 3. The default value "googleapis.com".
func (d *dialerConfig) clientUniverseDomain() string {
	if d.universeDomain != "" {
		return d.universeDomain
	}
	return defaultUniverseDomain
}

type dialerConfig struct {
	rsaKey *rsa.PrivateKey
	// alloydbClientOpts are options to configure only the AlloyDB Rest API
	// client. Configuration that should apply to all Google Cloud API clients
	// should be included in clientOpts.
	alloydbClientOpts []option.ClientOption
	// clientOpts are options to configure any Google Cloud API client. They
	// should not include any AlloyDB-specific configuration.
	clientOpts       []option.ClientOption
	dialOpts         []DialOption
	dialFunc         func(ctx context.Context, network, addr string) (net.Conn, error)
	refreshTimeout   time.Duration
	userAgents       []string
	useIAMAuthN      bool
	logger           debug.ContextLogger
	lazyRefresh      bool
	adminAPIEndpoint string
	universeDomain   string

	credentials           *auth.Credentials
	tokenProvider         auth.TokenProvider
	iamAuthNTokenProvider auth.TokenProvider
	credentialsFile       string
	credentialsJSON       []byte
	httpClient            *http.Client

	// iamAuthNTokenProviderOverride if set replaces the iamAuthNTokenProvider
	// above.
	iamAuthNTokenProviderOverride auth.TokenProvider

	// disableMetadataExchange is a temporary addition and will be removed in
	// future versions.
	disableMetadataExchange bool
	// disableBuiltInTelemetry disables the internal metric exporter.
	disableBuiltInTelemetry bool

	staticConnInfo io.Reader

	// useDNSResolver enables resolving DNS names (e.g. AlloyDB write
	// endpoints) into instance URIs using TXT records.
	useDNSResolver bool
	// failoverPeriod is how often the Dialer checks whether a DNS name
	// passed to Dial points to a different instance.
	failoverPeriod time.Duration
	// allowedTargets are the projects, clusters, and instances that a DNS
	// name passed to Dial may resolve to.
	allowedTargets []string
	// allowlist is the parsed form of allowedTargets.
	allowlist alloydb.Allowlist
}

// WithUniverseDomain configures the underlying AlloyDB Admin API client and
// credentials to use the provided universe domain. Enables Trusted Partner Cloud (TPC).
// When this option is not set, the Dialer uses the
// GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable, if set.
//
// When the universe domain is not googleapis.com, built-in telemetry is
// disabled.
func WithUniverseDomain(ud string) Option {
	return func(d *dialerConfig) {
		if ud == "" {
			return
		}
		d.universeDomain = ud
	}
}

// WithUniverseDomainCredentials configures custom credential to be TPC aware.
func WithUniverseDomainCredentials(c *auth.Credentials, ud string) *auth.Credentials {
	if c == nil || ud == "" || ud == defaultUniverseDomain {
		return c
	}
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: c.TokenProvider,
		JSON:          c.JSON(),
		ProjectIDProvider: auth.CredentialsPropertyFunc(func(ctx context.Context) (string, error) {
			return c.ProjectID(ctx)
		}),
		QuotaProjectIDProvider: auth.CredentialsPropertyFunc(func(ctx context.Context) (string, error) {
			return c.QuotaProjectID(ctx)
		}),
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(_ context.Context) (string, error) {
			return ud, nil
		}),
	})
}

// WithOptions turns a list of Option's into a single Option.
func WithOptions(opts ...Option) Option {
	return func(d *dialerConfig) {
		for _, opt := range opts {
			opt(d)
		}
	}
}

// WithCredentials returns an option that specifies an auth.Credentials object
// to use for all AlloyDB API interactions.
//
// When used with WithLazyRefresh, the connector cannot override the
// credential's token-caching configuration. Configure DisableAsyncRefresh on
// credentials.DetectOptions or auth.CachedTokenProviderOptions to avoid
// background token refreshes.
func WithCredentials(c *auth.Credentials) Option {
	return func(d *dialerConfig) {
		d.credentials = c
	}
}

// WithIAMAuthNCredentials configures the credentials used for IAM
// authentication. When this option isn't set, the connector will use the
// credentials configured with other options or Application Default Credentials
// for IAM authentication.
//
// When used with WithLazyRefresh, the connector cannot override the
// credential's token-caching configuration. Configure DisableAsyncRefresh on
// credentials.DetectOptions or auth.CachedTokenProviderOptions to avoid
// background token refreshes.
func WithIAMAuthNCredentials(c *auth.Credentials) Option {
	return func(d *dialerConfig) {
		d.iamAuthNTokenProviderOverride = c.TokenProvider
	}
}

// WithCredentialsFile returns an Option that specifies a service account
// or refresh token JSON credentials file to be used as the basis for
// authentication.
func WithCredentialsFile(filename string) Option {
	return func(d *dialerConfig) {
		d.credentialsFile = filename
	}
}

// WithCredentialsJSON returns an Option that specifies a service account
// or refresh token JSON credentials to be used as the basis for authentication.
func WithCredentialsJSON(b []byte) Option {
	return func(d *dialerConfig) {
		d.credentialsJSON = b
	}
}

// WithUserAgent returns an Option that sets the User-Agent.
func WithUserAgent(ua string) Option {
	return func(d *dialerConfig) {
		d.userAgents = append(d.userAgents, ua)
	}
}

// WithDefaultDialOptions returns an Option that specifies the default
// DialOptions used.
func WithDefaultDialOptions(opts ...DialOption) Option {
	return func(d *dialerConfig) {
		d.dialOpts = append(d.dialOpts, opts...)
	}
}

// WithTokenSource returns an Option that specifies an OAuth2 token source to be
// used as the basis for authentication.
//
// Metadata exchange sends an OAuth2 token on all dials (not only IAM AuthN
// dials). Use WithIAMAuthNTokenSource or WithIAMAuthNCredentials to set the
// login token source separately from the API client token source.
//
// You may only use one of WithCredentials, WithCredentialsFile,
// WithCredentialsJSON, or WithTokenSource, and at most one of
// WithIAMAuthNCredentials or WithIAMAuthNTokenSource.
func WithTokenSource(s oauth2.TokenSource) Option {
	return func(d *dialerConfig) {
		tp := oauth2adapt.TokenProviderFromTokenSource(s)
		d.tokenProvider = tp
	}
}

// WithIAMAuthNTokenSource sets the token use used for IAM Authentication.
// Any AlloyDB API interactions will not use this token source.
//
// The IAM AuthN token source on the other hand should only have:
//
//   - https://www.googleapis.com/auth/alloydb.login
func WithIAMAuthNTokenSource(s oauth2.TokenSource) Option {
	return func(d *dialerConfig) {
		tp := oauth2adapt.TokenProviderFromTokenSource(s)
		d.iamAuthNTokenProviderOverride = tp
	}
}

// WithRSAKey returns an Option that specifies a rsa.PrivateKey used to
// represent the client.
func WithRSAKey(k *rsa.PrivateKey) Option {
	return func(d *dialerConfig) {
		d.rsaKey = k
	}
}

// WithRefreshTimeout returns an Option that sets a timeout on refresh
// operations. Defaults to 60s.
func WithRefreshTimeout(t time.Duration) Option {
	return func(d *dialerConfig) {
		d.refreshTimeout = t
	}
}

// WithHTTPClient configures the underlying AlloyDB Admin API client with the
// provided HTTP client. This option is generally unnecessary except for
// advanced use-cases.
func WithHTTPClient(client *http.Client) Option {
	return func(d *dialerConfig) {
		d.httpClient = client
	}
}

// WithAdminAPIEndpoint configures the underlying AlloyDB Admin API client to
// use the provided URL.
//
// When the endpoint is not googleapis.com or one of its subdomains, built-in
// telemetry is disabled.
func WithAdminAPIEndpoint(url string) Option {
	return func(d *dialerConfig) {
		d.adminAPIEndpoint = url
	}
}

// WithDialFunc configures the function used to connect to the address on the
// named network. This option is generally unnecessary except for advanced
// use-cases. The function is used for all invocations of Dial. To configure
// a dial function per individual calls to dial, use WithOneOffDialFunc.
func WithDialFunc(dial func(ctx context.Context, network, addr string) (net.Conn, error)) Option {
	return func(d *dialerConfig) {
		d.dialFunc = dial
	}
}

// WithIAMAuthN enables automatic IAM Authentication. If no token source has
// been configured (such as with WithTokenSource, WithCredentialsFile, etc),
// the dialer will use the default token source as defined by
// https://pkg.go.dev/golang.org/x/oauth2/google#FindDefaultCredentialsWithParams.
func WithIAMAuthN() Option {
	return func(d *dialerConfig) {
		d.useIAMAuthN = true
	}
}

type debugLoggerWithoutContext struct {
	logger debug.Logger
}

// Debugf implements debug.ContextLogger.
func (d *debugLoggerWithoutContext) Debugf(_ context.Context, format string, args ...any) {
	d.logger.Debugf(format, args...)
}

var _ debug.ContextLogger = new(debugLoggerWithoutContext)

// WithDebugLogger configures a debug logger for reporting on internal
// operations. By default the debug logger is disabled.
// Prefer WithContextLogger.
func WithDebugLogger(l debug.Logger) Option {
	return func(d *dialerConfig) {
		d.logger = &debugLoggerWithoutContext{l}
	}
}

// WithContextLogger configures a debug lgoger for reporting on internal
// operations. By default the debug logger is disabled.
func WithContextLogger(l debug.ContextLogger) Option {
	return func(d *dialerConfig) {
		d.logger = l
	}
}

// WithLazyRefresh configures the dialer to refresh certificates on an
// as-needed basis. If a certificate is expired when a connection request
// occurs, the Go Connector will block the attempt and refresh the certificate
// immediately. This option is useful when running the Go Connector in
// environments where the CPU may be throttled, thus preventing a background
// goroutine from running consistently (e.g., in Cloud Run the CPU is throttled
// outside of a request context causing the background refresh to fail).
//
// When WithLazyRefresh is set, connector-managed credentials (Application
// Default Credentials, WithCredentialsFile, and WithCredentialsJSON) also
// disable asynchronous background token refreshes so OAuth2 tokens refresh
// synchronously within the caller's context. When supplying custom credentials
// via WithCredentials or WithIAMAuthNCredentials, configure
// DisableAsyncRefresh: true on those credentials directly.
func WithLazyRefresh() Option {
	return func(d *dialerConfig) {
		d.lazyRefresh = true
	}
}

// WithStaticConnectionInfo specifies an io.Reader from which to read static
// connection info. This is a *dev-only* option and should not be used in
// production as it will result in failed connections after the client
// certificate expires. It is also subject to breaking changes in the format.
// NOTE: The static connection info is not refreshed by the dialer. The JSON
// format supports multiple instances, regardless of cluster.
//
// The reader should hold JSON with the following format:
//
//	{
//	    "publicKey": "<PEM Encoded public RSA key>",
//	    "privateKey": "<PEM Encoded private RSA key>",
//	    "projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE>": {
//	        "ipAddress": "<PSA-based private IP address>",
//	        "publicIpAddress": "<public IP address>",
//	        "pscInstanceConfig": {
//	            "pscDnsName": "<PSC DNS name>",
//	            "pscAutoDnsName": "<optional automatic PSC DNS name>"
//	        },
//	        "pemCertificateChain": [
//	            "<client cert>", "<intermediate cert>", "<CA cert>"
//	        ],
//	        "caCert": "<CA cert>"
//	    }
//	}
func WithStaticConnectionInfo(r io.Reader) Option {
	return func(d *dialerConfig) {
		d.staticConnInfo = r
	}
}

// WithOptOutOfAdvancedConnectionCheck disables the dataplane permission check.
// This option is incompatible with Auto IAM Authentication.
//
// WARNING: This option is for internal Google use only and is not supported
// for general use. It may change or become a no-op at any time without
// notice. Clients should not use this option. If you think you need it, open
// an issue on https://github.com/GoogleCloudPlatform/alloydb-go-connector for
// design advice.
func WithOptOutOfAdvancedConnectionCheck() Option {
	return func(d *dialerConfig) {
		d.disableMetadataExchange = true
	}
}

// WithOptOutOfBuiltInTelemetry disables the internal metric export. By
// default, the Dialer will report on its internal operations to the
// alloydb.googleapis.com system metric prefix. These metrics help AlloyDB
// improve performance and identify client connectivity problems. Presently,
// these metrics aren't public, but will be made public in the future. To
// disable this telemetry, provide this option when initializing a Dialer.
//
// Built-in telemetry is always disabled when the Dialer targets a universe
// domain other than googleapis.com (see WithUniverseDomain) or an Admin API
// endpoint outside googleapis.com (see WithAdminAPIEndpoint).
func WithOptOutOfBuiltInTelemetry() Option {
	return func(d *dialerConfig) {
		d.disableBuiltInTelemetry = true
	}
}

// WithDNSAllowedTargets configures Dial to also accept a DNS name, such as an
// AlloyDB write endpoint, in addition to an instance URI, and limits the
// instances that a DNS name may resolve to. When given a DNS name, Dial
// resolves its TXT record, which must hold an instance URI in the format
// projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE>,
// and connects to that instance. The TLS connection verifies the server
// certificate against the DNS name.
//
// Because the TXT record of a DNS name decides which instance the Dialer
// connects to, the allowed targets guard against a tampered or misconfigured
// record redirecting connections to an unintended instance. Each target is
// one of:
//
//   - an instance URI, allowing that instance:
//     projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE>
//   - a cluster URI, allowing any instance in the cluster:
//     projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>
//   - a project URI, allowing any instance in the project:
//     projects/<PROJECT>
//
// AlloyDB write endpoint TXT records name the project by its number (e.g.
// projects/123456789/...), not its ID. Targets are compared exactly, so they
// must also use the project number.
//
// When the TXT record of a DNS name points to an instance that no target
// allows, Dial returns an error, and the periodic check of the record (see
// WithFailoverPeriod) leaves existing connections open. NewDialer returns an
// error if no targets are given or a target is malformed.
//
// The allowed targets do not restrict instance URIs passed directly to Dial.
// Repeated uses of WithDNSAllowedTargets add to the allowed targets.
//
// AlloyDB write endpoint DNS names only resolve from within the VPC network of
// the cluster.
func WithDNSAllowedTargets(targets ...string) Option {
	return func(d *dialerConfig) {
		d.useDNSResolver = true
		d.allowedTargets = append(d.allowedTargets, targets...)
	}
}

// WithDNSResolver configures Dial to also accept a DNS name, such as an
// AlloyDB write endpoint. It requires WithDNSAllowedTargets, which also
// enables DNS names on its own. NewDialer returns an error when
// WithDNSResolver is used without it.
//
// Deprecated: Use WithDNSAllowedTargets.
func WithDNSResolver() Option {
	return func(d *dialerConfig) {
		d.useDNSResolver = true
	}
}

// WithFailoverPeriod configures how often the Dialer checks the TXT record of
// each DNS name passed to Dial (see WithDNSAllowedTargets). When the record points
// to a different instance, for example after a switchover or failover, the
// Dialer closes the connections dialed through that name so connection pools
// reconnect to the new instance. The default is 30 seconds.
//
// A period of 0 disables the check, so connections dialed through a DNS name
// stay open after the name points to a different instance. WithFailoverPeriod
// has no effect without WithDNSAllowedTargets.
func WithFailoverPeriod(p time.Duration) Option {
	return func(d *dialerConfig) {
		d.failoverPeriod = p
	}
}

// A DialOption is an option for configuring how a Dialer's Dial call is
// executed.
type DialOption func(d *dialCfg)

type dialCfg struct {
	dialFunc     func(ctx context.Context, network, addr string) (net.Conn, error)
	ipType       string
	tcpKeepAlive time.Duration
	iamAuthN     bool
}

// DialOptions turns a list of DialOption instances into an DialOption.
func DialOptions(opts ...DialOption) DialOption {
	return func(cfg *dialCfg) {
		for _, opt := range opts {
			opt(cfg)
		}
	}
}

// WithOneOffDialFunc configures the dial function on a one-off basis for an
// individual call to Dial. To configure a dial function across all invocations
// of Dial, use WithDialFunc.
func WithOneOffDialFunc(dial func(ctx context.Context, network, addr string) (net.Conn, error)) DialOption {
	return func(c *dialCfg) {
		c.dialFunc = dial
	}
}

// WithTCPKeepAlive returns a DialOption that specifies the tcp keep alive
// period for the connection returned by Dial.
func WithTCPKeepAlive(d time.Duration) DialOption {
	return func(cfg *dialCfg) {
		cfg.tcpKeepAlive = d
	}
}

// WithPublicIP returns a DialOption that specifies a public IP will be used to
// connect.
func WithPublicIP() DialOption {
	return func(cfg *dialCfg) {
		cfg.ipType = alloydb.PublicIP
	}
}

// WithPrivateIP returns a DialOption that specifies a private IP (VPC) will be
// used to connect.
func WithPrivateIP() DialOption {
	return func(cfg *dialCfg) {
		cfg.ipType = alloydb.PrivateIP
	}
}

// WithPSC returns a DialOption that specifies a PSC endpoint will be used to
// connect.
//
// If an instance is configured with both a manual PSC DNS name and an
// automatic PSC DNS name, the Dialer attempts to connect using the manual PSC
// DNS name first, and falls back to the automatic PSC DNS name if the manual
// one is unreachable.
func WithPSC() DialOption {
	return func(cfg *dialCfg) {
		cfg.ipType = alloydb.PSC
	}
}

// WithDialIAMAuthN allows calls to Dial to enable or disable IAM AuthN on a
// one-off basis, regardless whether the dialer itself is configured with IAM
// AuthN. There is no performance penalty to using this option.
func WithDialIAMAuthN(enabled bool) DialOption {
	return func(cfg *dialCfg) {
		cfg.iamAuthN = enabled
	}
}
