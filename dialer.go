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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/alloydb/connectors/apiv1alpha/connectorspb"
	"cloud.google.com/go/alloydbconn/debug"
	"cloud.google.com/go/alloydbconn/errtype"
	"cloud.google.com/go/alloydbconn/internal/alloydb"
	"cloud.google.com/go/alloydbconn/internal/tel"
	"cloud.google.com/go/auth"
	"github.com/google/uuid"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	alloydbadmin "cloud.google.com/go/alloydb/apiv1alpha"
	telv2 "cloud.google.com/go/alloydbconn/internal/tel/v2"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
)

const (
	// defaultTCPKeepAlive is the default keep alive value used on connections
	// to a AlloyDB instance
	defaultTCPKeepAlive = 30 * time.Second
	// serverProxyPort is the port the server-side proxy receives connections on.
	serverProxyPort = "5433"
	// ioTimeout is the maximum amount of time to wait before aborting a
	// metadata exhange
	ioTimeout = 30 * time.Second
	// metricShutdownTimeout is the maximum amount of time to wait to flush any
	// remaining metrics when the dialer closes.
	metricShutdownTimeout = 3 * time.Second
	// byteReportInterval is how often the dialer reports the bytes sent and
	// received on each open connection.
	byteReportInterval = 5 * time.Second
)

var (
	// ErrDialerClosed is used when a caller invokes Dial after closing the
	// Dialer.
	ErrDialerClosed = errors.New("alloydbconn: dialer is closed")
	// versionString indicates the version of this library.
	//go:embed version.txt
	versionString string
	userAgent     = "alloydb-go-connector/" + strings.TrimSpace(versionString)
)

// keyGenerator encapsulates the details of RSA key generation to provide lazy
// generation, custom keys, or a default RSA generator.
type keyGenerator struct {
	once    sync.Once
	key     *rsa.PrivateKey
	err     error
	genFunc func() (*rsa.PrivateKey, error)
}

// newKeyGenerator initializes a keyGenerator that will (in order):
// - always return the RSA key if one is provided, or
// - generate an RSA key lazily when it's requested, or
// - (default) immediately generate an RSA key as part of the initializer.
func newKeyGenerator(
	k *rsa.PrivateKey, lazy bool, genFunc func() (*rsa.PrivateKey, error),
) (*keyGenerator, error) {
	g := &keyGenerator{genFunc: genFunc}
	switch {
	case k != nil:
		// If the caller has provided a key, initialize the key and consume the
		// sync.Once now.
		g.once.Do(func() { g.key, g.err = k, nil })
	case lazy:
		// If lazy refresh is enabled, do nothing and wait for the call to
		// rsaKey.
	default:
		// If no key has been provided and lazy refresh isn't enabled, generate
		// the key and consume the sync.Once now.
		g.once.Do(func() { g.key, g.err = g.genFunc() })
	}
	return g, g.err
}

// rsaKey will generate an RSA key if one is not already cached. Otherwise, it
// will return the cached key.
func (g *keyGenerator) rsaKey() (*rsa.PrivateKey, error) {
	g.once.Do(func() { g.key, g.err = g.genFunc() })

	return g.key, g.err
}

type connectionInfoCache interface {
	ConnectionInfo(context.Context) (alloydb.ConnectionInfo, error)
	ForceRefresh()
	io.Closer
}

// monitoredCache is a wrapper around a connectionInfoCache that tracks the
// number of connections to the associated instance.
type monitoredCache struct {
	openConns *uint64
	connectionInfoCache
}

// A Dialer is used to create connections to AlloyDB instance.
//
// Use NewDialer to initialize a Dialer.
type Dialer struct {
	lock           sync.RWMutex
	cache          map[alloydb.InstanceURI]monitoredCache
	keyGenerator   *keyGenerator
	refreshTimeout time.Duration
	// closed reports if the dialer has been closed.
	closed chan struct{}

	// lazyRefresh determines what kind of caching is used for ephemeral
	// certificates. When lazyRefresh is true, the dialer will use a lazy
	// cache, refresh certificates only when a connection attempt needs a fresh
	// certificate. Otherwise, a refresh ahead cache will be used. The refresh
	// ahead cache assumes a background goroutine may run consistently.
	lazyRefresh bool

	// disableMetadataExchange is a temporary addition to help clients who
	// cannot use the metadata exchange yet. In future versions, this field
	// should be removed.
	disableMetadataExchange bool

	// disableBuiltInMetrics turns the internal metric export into a no-op.
	disableBuiltInMetrics bool

	staticConnInfo io.Reader

	client *alloydbadmin.AlloyDBAdminClient
	// mClient is used for built-in system metrics.
	mClient *monitoring.MetricClient
	logger  debug.ContextLogger

	// defaultDialCfg holds the constructor level DialOptions, so that it can
	// be copied and mutated by the Dial function.
	defaultDialCfg dialCfg

	// dialerID uniquely identifies a Dialer. Used for monitoring purposes,
	// *only* when a client has configured OpenCensus exporters.
	dialerID        string
	metricsMu       sync.Mutex
	metricRecorders map[alloydb.InstanceURI]telv2.MetricRecorder

	// connsMu guards conns, the set of open connections whose byte counters
	// the reporter goroutine sweeps.
	connsMu sync.Mutex
	conns   map[*instrumentedConn]struct{}
	// byteReportInterval is how often the reporter goroutine sweeps conns. It
	// is a field rather than a constant so tests can shorten it.
	byteReportInterval time.Duration

	// dialFunc is the function used to connect to the address on the named
	// network. By default it is golang.org/x/net/proxy#Dial.
	dialFunc func(cxt context.Context, network, addr string) (net.Conn, error)

	iamAuthNTokenProvider auth.TokenProvider
	userAgent             string

	buffer *buffer

	// resolver converts the instance string passed to Dial into a
	// DialTarget. By default it parses instance URIs; with
	// WithDNSAllowedTargets it resolves DNS names via TXT records.
	resolver alloydb.InstanceResolver

	// failoverPeriod is how often each DNSWatcher re-resolves its DNS
	// name. Zero disables watching DNS names.
	failoverPeriod time.Duration
	domainsMu      sync.Mutex
	// domains holds a watcher for each DNS name that Dial has resolved. A
	// watcher keeps checking its name until the Dialer closes, even when it
	// has no open connections, so the number of watchers is bounded by the
	// number of distinct names.
	domains map[string]*alloydb.DNSWatcher
}

// isDefaultUniverseEndpoint reports whether endpoint, given as a URL or as
// host[:port], is googleapis.com or one of its subdomains.
func isDefaultUniverseEndpoint(endpoint string) bool {
	e := strings.TrimSpace(endpoint)
	if !strings.Contains(e, "://") {
		e = "//" + e
	}
	u, err := url.Parse(e)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return host == defaultUniverseDomain || strings.HasSuffix(host, "."+defaultUniverseDomain)
}

type nullLogger struct{}

func (nullLogger) Debugf(context.Context, string, ...any) {}

// NewDialer creates a new Dialer.
//
// Initial calls to NewDialer make take longer than normal because generation of an
// RSA keypair is performed. Calls with a WithRSAKeyPair DialOption or after a default
// RSA keypair is generated will be faster.
func NewDialer(ctx context.Context, opts ...Option) (*Dialer, error) {
	cfg, err := newDialerConfig(opts...)
	if err != nil {
		return nil, err
	}

	cOpts := append(cfg.alloydbClientOpts, cfg.clientOpts...)
	// Set the universe domain explicitly so that the AlloyDB Admin API client
	// uses the same universe domain as the rest of the Dialer.
	cOpts = append(cOpts, option.WithUniverseDomain(cfg.clientUniverseDomain()))

	client, err := alloydbadmin.NewAlloyDBAdminRESTClient(ctx, cOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create AlloyDB Admin API client: %v", err)
	}

	dialCfg := dialCfg{
		ipType:       alloydb.PrivateIP,
		tcpKeepAlive: defaultTCPKeepAlive,
		iamAuthN:     cfg.useIAMAuthN, // Use dialer configuration as default
	}
	for _, opt := range cfg.dialOpts {
		opt(&dialCfg)
	}

	// This is OpenCensus-based metrics, which will eventually be removed in
	// favor of telv2 (OpenTelemetry-based).
	if err := tel.InitMetrics(); err != nil {
		return nil, err
	}
	// Built-in metrics are only supported in the default universe (GDU). Only
	// create the metric client when the caller has not opted out and the
	// dialer targets the default universe. A custom Admin API endpoint outside
	// googleapis.com also means the dialer does not target the default
	// universe, so metrics stay off there too.
	disableBuiltInMetrics := cfg.disableBuiltInTelemetry ||
		cfg.clientUniverseDomain() != defaultUniverseDomain ||
		(cfg.adminAPIEndpoint != "" && !isDefaultUniverseEndpoint(cfg.adminAPIEndpoint))
	var mClient *monitoring.MetricClient
	if !disableBuiltInMetrics {
		// Set the universe domain explicitly so that WithUniverseDomain takes
		// precedence over the GOOGLE_CLOUD_UNIVERSE_DOMAIN environment
		// variable.
		mOpts := append(cfg.clientOpts, option.WithUniverseDomain(defaultUniverseDomain))
		mClient, err = monitoring.NewMetricClient(ctx, mOpts...)
		if err != nil {
			// Don't fail dialer initialization on metric client errors.
			// Just disable metric collection below.
			cfg.logger.Debugf(ctx, "built-in metrics exporter failed to initialize: %v", err)
		}
	}
	dialerID := uuid.New().String()
	g, err := newKeyGenerator(cfg.rsaKey, cfg.lazyRefresh,
		func() (*rsa.PrivateKey, error) {
			return rsa.GenerateKey(rand.Reader, 2048)
		})
	if err != nil {
		if mClient != nil {
			_ = mClient.Close()
		}
		return nil, err
	}
	resolver := alloydb.NewURIResolver()
	if cfg.useDNSResolver {
		resolver = alloydb.NewDNSResolver(net.DefaultResolver, cfg.allowlist)
	}
	d := &Dialer{
		closed:                  make(chan struct{}),
		cache:                   make(map[alloydb.InstanceURI]monitoredCache),
		lazyRefresh:             cfg.lazyRefresh,
		disableMetadataExchange: cfg.disableMetadataExchange,
		disableBuiltInMetrics:   disableBuiltInMetrics,
		staticConnInfo:          cfg.staticConnInfo,
		keyGenerator:            g,
		refreshTimeout:          cfg.refreshTimeout,
		client:                  client,
		mClient:                 mClient,
		logger:                  cfg.logger,
		defaultDialCfg:          dialCfg,
		dialerID:                dialerID,
		metricRecorders:         map[alloydb.InstanceURI]telv2.MetricRecorder{},
		dialFunc:                cfg.dialFunc,
		iamAuthNTokenProvider:   cfg.iamAuthNTokenProvider,
		userAgent:               userAgent,
		buffer:                  newBuffer(),
		resolver:                resolver,
		failoverPeriod:          cfg.failoverPeriod,
		domains:                 make(map[string]*alloydb.DNSWatcher),
		conns:                   map[*instrumentedConn]struct{}{},
		byteReportInterval:      byteReportInterval,
	}
	go d.reportConnBytes()
	return d, nil
}

// trackConn registers a connection with the byte counter reporter.
func (d *Dialer) trackConn(c *instrumentedConn) {
	d.connsMu.Lock()
	d.conns[c] = struct{}{}
	d.connsMu.Unlock()
}

// untrackConn removes a closed connection from the byte counter reporter.
func (d *Dialer) untrackConn(c *instrumentedConn) {
	d.connsMu.Lock()
	delete(d.conns, c)
	d.connsMu.Unlock()
}

// reportConnBytes periodically reports the bytes sent and received on every
// open connection. A single reporter per Dialer keeps the cost of byte
// reporting independent of the size of the connection pool; a goroutine and
// timer per connection costs several KiB of stack each and wakes the scheduler
// once per connection per interval.
func (d *Dialer) reportConnBytes() {
	t := time.NewTicker(d.byteReportInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			d.reportOpenConns()
		case <-d.closed:
			return
		}
	}
}

// reportOpenConns reports the byte counters of every open connection.
func (d *Dialer) reportOpenConns() {
	// Snapshot the connections so reporting happens without holding connsMu
	// against Dial and Close.
	d.connsMu.Lock()
	conns := make([]*instrumentedConn, 0, len(d.conns))
	for c := range d.conns {
		conns = append(conns, c)
	}
	d.connsMu.Unlock()
	for _, c := range conns {
		c.reportCounters()
	}
}

// metricRecorder does a lazy initialization of the metric exporter.
func (d *Dialer) metricRecorder(ctx context.Context, inst alloydb.InstanceURI) telv2.MetricRecorder {
	d.metricsMu.Lock()
	defer d.metricsMu.Unlock()
	if mr, ok := d.metricRecorders[inst]; ok {
		return mr
	}
	cfg := telv2.Config{
		Enabled:   !d.disableBuiltInMetrics,
		Version:   versionString,
		ClientID:  d.dialerID,
		ProjectID: inst.Project(),
		Location:  inst.Region(),
		Cluster:   inst.Cluster(),
		Instance:  inst.Name(),
	}
	mr := telv2.NewMetricRecorder(ctx, d.logger, d.mClient, cfg)
	d.metricRecorders[inst] = mr
	return mr
}

// Dial returns a net.Conn connected to the specified AlloyDB instance. The
// instance argument must be the instance's URI, which is in the format
// projects/<PROJECT>/locations/<REGION>/clusters/<CLUSTER>/instances/<INSTANCE>
//
// If the Dialer was created with WithDNSAllowedTargets, instance may also be a
// DNS name (such as an AlloyDB write endpoint) whose TXT record holds the URI
// of an allowed instance.
func (d *Dialer) Dial(ctx context.Context, instance string, opts ...DialOption) (conn net.Conn, err error) {
	select {
	case <-d.closed:
		return nil, ErrDialerClosed
	default:
	}
	cfg := d.defaultDialCfg
	for _, opt := range opts {
		opt(&cfg)
	}

	startTime := time.Now()
	target, err := d.resolver.Resolve(ctx, instance)
	if err != nil {
		d.logger.Debugf(ctx, "[%v] Failed to resolve instance: %v", instance, err)
		return nil, err
	}
	inst := target.URI
	var w *alloydb.DNSWatcher
	if target.HasDomainName() {
		d.logger.Debugf(ctx, "[%v] Resolved domain name %v", inst.String(), target.DomainName)
		if d.failoverPeriod > 0 {
			if w, err = d.watchDomain(target.DomainName); err != nil {
				return nil, err
			}
		}
	}
	mr := d.metricRecorder(ctx, inst)

	var (
		endDial tel.EndSpanFunc
		attrs   = telv2.Attributes{
			IAMAuthN:    cfg.iamAuthN,
			UserAgent:   d.userAgent,
			RefreshType: telv2.RefreshAheadType,
		}
	)
	if d.lazyRefresh {
		attrs.RefreshType = telv2.RefreshLazyType
	}
	ctx, endDial = tel.StartSpan(ctx, "cloud.google.com/go/alloydbconn.Dial",
		tel.AddInstanceName(instance),
		tel.AddDialerID(d.dialerID),
	)
	defer func() {
		// The OpenCensus record may block on a full worker channel, so keep
		// it off the dial path. The OpenTelemetry record is a sync.Map
		// lookup plus an atomic add, so record it inline to guarantee it
		// lands before Dial returns.
		if err != nil {
			go tel.RecordDialError(context.Background(), instance, d.dialerID, err)
		}
		mr.RecordDialCount(ctx, attrs)
		endDial(err)
	}()

	var endInfo tel.EndSpanFunc
	ctx, endInfo = tel.StartSpan(ctx, "cloud.google.com/go/alloydbconn/internal.InstanceInfo")
	cache, cacheHit, err := d.connectionInfoCache(ctx, inst, mr)
	attrs.CacheHit = cacheHit
	if err != nil {
		attrs.DialStatus = telv2.DialCacheError
		endInfo(err)
		return nil, err
	}
	ci, err := cache.ConnectionInfo(ctx)
	if err != nil {
		attrs.DialStatus = telv2.DialCacheError
		d.removeCached(ctx, inst, cache, err)
		endInfo(err)
		return nil, err
	}
	endInfo(err)

	// If the client certificate has expired (as when the computer goes to
	// sleep, and the refresh cycle cannot run), force a refresh immediately.
	// The TLS handshake will not fail on an expired client certificate. It's
	// not until the first read where the client cert error will be surfaced.
	// So check that the certificate is valid before proceeding.
	if invalidClientCert(ctx, inst, d.logger, ci.Expiration) {
		d.logger.Debugf(ctx, "[%v] Refreshing certificate now", inst.String())
		cache.ForceRefresh()
		// Block on refreshed connection info
		ci, err = cache.ConnectionInfo(ctx)
		if err != nil {
			d.removeCached(ctx, inst, cache, err)
			attrs.DialStatus = telv2.DialCacheError
			return nil, err
		}
	}
	addr, ok := ci.IPAddrs[cfg.ipType]
	if !ok {
		d.removeCached(ctx, inst, cache, err)
		err := errtype.NewConfigError(
			fmt.Sprintf("instance does not have IP of type %q", cfg.ipType),
			inst.String(),
		)
		attrs.DialStatus = telv2.DialUserError
		return nil, err
	}

	var connectEnd tel.EndSpanFunc
	ctx, connectEnd = tel.StartSpan(ctx, "cloud.google.com/go/alloydbconn/internal.Connect")
	defer func() { connectEnd(err) }()
	f := d.dialFunc
	if cfg.dialFunc != nil {
		f = cfg.dialFunc
	}

	// Candidate addresses in priority order. For PSC-enabled instances, the API
	// always populates psc_dns_name, and may also populate psc_auto_dns_name.
	// Fall back to the automatic PSC DNS name if the manual one can't be reached.
	addrs := []string{addr}
	if cfg.ipType == alloydb.PSC {
		if autoAddr, ok := ci.IPAddrs[alloydb.PSCAuto]; ok {
			addrs = append(addrs, autoAddr)
		}
	}

	var (
		hostPort string
		dialErr  error
	)
	for _, a := range addrs {
		hostPort = net.JoinHostPort(a, serverProxyPort)
		d.logger.Debugf(ctx, "[%v] Dialing %v", inst.String(), hostPort)
		conn, err = f(ctx, "tcp", hostPort)
		if err == nil {
			addr = a // ensure the TLS ServerName matches the endpoint we reached
			break
		}
		d.logger.Debugf(ctx, "[%v] Dialing %v failed: %v", inst.String(), hostPort, err)
		dialErr = errors.Join(dialErr, err)
		if ctx.Err() != nil {
			break // don't burn a fallback attempt on a dead context
		}
	}
	if err != nil {
		// refresh the instance info in case it caused the connection failure
		cache.ForceRefresh()
		attrs.DialStatus = telv2.DialTCPError
		return nil, errtype.NewDialError("failed to dial", inst.String(), dialErr)
	}
	if c, ok := conn.(*net.TCPConn); ok {
		if err := c.SetKeepAlive(true); err != nil {
			attrs.DialStatus = telv2.DialTCPError
			return nil, errtype.NewDialError("failed to set keep-alive", inst.String(), err)
		}
		if err := c.SetKeepAlivePeriod(cfg.tcpKeepAlive); err != nil {
			attrs.DialStatus = telv2.DialTCPError
			return nil, errtype.NewDialError("failed to set keep-alive period", inst.String(), err)
		}
	}

	// The PSC, private, and public IP all appear in the certificate as
	// SAN. Use the server name that corresponds to the requested
	// connection path. When dialing by DNS name (e.g. a write endpoint),
	// the certificate also carries that DNS name as a SAN, so verify
	// against it instead.
	serverName := addr
	if target.HasDomainName() {
		serverName = target.DomainName
	}
	c := &tls.Config{
		Certificates: []tls.Certificate{ci.ClientCert},
		RootCAs:      ci.RootCAs,
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS13,
	}
	tlsConn := tls.Client(conn, c)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		d.logger.Debugf(ctx, "[%v] TLS handshake failed: %v", inst.String(), err)
		// refresh the instance info in case it caused the handshake failure
		cache.ForceRefresh()
		_ = tlsConn.Close() // best effort close attempt
		attrs.DialStatus = telv2.DialTLSError
		return nil, errtype.NewDialError("handshake failed", inst.String(), err)
	}
	d.logger.Debugf(ctx, "[%v] Connected securely to %v", inst.String(), hostPort)

	if !d.disableMetadataExchange {
		// The metadata exchange must occur after the TLS connection is established
		// to avoid leaking sensitive information.
		err = d.metadataExchange(ctx, tlsConn, cfg.iamAuthN, inst.String())
		if err != nil {
			_ = tlsConn.Close() // best effort close attempt
			attrs.DialStatus = telv2.DialMDXError
			return nil, err
		}
	}
	attrs.DialStatus = telv2.DialSuccess

	latency := time.Since(startTime).Milliseconds()
	// Increment open connections synchronously before returning the
	// connection to the caller. This prevents a race where the caller
	// could close the connection before a background goroutine increments
	// the counters, which would underflow the uint64 and make the
	// open_connections up/down counter go negative.
	n := atomic.AddUint64(cache.openConns, 1)
	mr.RecordOpenConnection(ctx, attrs)

	var ic *instrumentedConn
	ic = newInstrumentedConn(tlsConn, mr, attrs, func() {
		if w != nil {
			w.Remove(ic)
		}
		d.untrackConn(ic)
		n := atomic.AddUint64(cache.openConns, ^uint64(0))
		tel.RecordOpenConnections(context.Background(), int64(n), d.dialerID, inst.String())
		mr.RecordClosedConnection(context.Background(), attrs)
	}, d.dialerID, inst.String())
	// Register the connection in d.conns before adding it to the watcher so a
	// concurrent failover close cannot untrack it before it is tracked.
	d.trackConn(ic)
	// Track the connection returned to the caller, so that a watcher closing
	// it also runs the close bookkeeping above.
	if w != nil {
		w.Add(ic, inst)
	}

	mr.RecordDialLatency(ctx, latency, attrs)
	go func() {
		tel.RecordOpenConnections(ctx, int64(n), d.dialerID, inst.String())
		tel.RecordDialLatency(ctx, instance, d.dialerID, latency)
	}()

	return ic, nil
}

// watchDomain returns the watcher for the DNS name, creating one if needed.
func (d *Dialer) watchDomain(name string) (*alloydb.DNSWatcher, error) {
	d.domainsMu.Lock()
	defer d.domainsMu.Unlock()
	// Close stops the watchers in d.domains after closing d.closed, so a
	// watcher added after that point would never be stopped.
	select {
	case <-d.closed:
		return nil, ErrDialerClosed
	default:
	}
	w, ok := d.domains[name]
	if !ok {
		w = alloydb.NewDNSWatcher(name, d.resolver, d.logger, d.failoverPeriod)
		d.domains[name] = w
	}
	return w, nil

}

// removeCached stops all background refreshes and deletes the connection
// info cache from the map of caches.
func (d *Dialer) removeCached(
	ctx context.Context,
	i alloydb.InstanceURI, c connectionInfoCache, err error,
) {
	d.logger.Debugf(
		ctx,
		"[%v] Removing connection info from cache: %v",
		i.String(),
		err,
	)
	d.lock.Lock()
	defer d.lock.Unlock()
	c.Close()
	delete(d.cache, i)
}

func invalidClientCert(
	ctx context.Context,
	inst alloydb.InstanceURI, l debug.ContextLogger, expiration time.Time,
) bool {
	now := time.Now().UTC()
	notAfter := expiration.UTC()
	invalid := now.After(notAfter)
	l.Debugf(
		ctx,
		"[%v] Now = %v, Current cert expiration = %v",
		inst.String(),
		now.Format(time.RFC3339),
		notAfter.Format(time.RFC3339),
	)
	l.Debugf(ctx, "[%v] Cert is valid = %v", inst.String(), !invalid)
	return invalid
}

// metadataExchange sends metadata about the connection prior to the database
// protocol taking over. The exchange consists of four steps:
//
//  1. Prepare a MetadataExchangeRequest including the IAM Principal's OAuth2
//     token, the user agent, and the requested authentication type.
//
//  2. Write the size of the message as a big endian uint32 (4 bytes) to the
//     server followed by the marshaled message. The length does not include the
//     initial four bytes.
//
//  3. Read a big endian uint32 (4 bytes) from the server. This is the
//     MetadataExchangeResponse message length and does not include the initial
//     four bytes.
//
//  4. Unmarshal the response using the message length in step 3. If the
//     response is not OK, return the response's error. If there is no error, the
//     metadata exchange has succeeded and the connection is complete.
//
// Subsequent interactions with the server use the database protocol.
func (d *Dialer) metadataExchange(ctx context.Context, conn net.Conn, useIAMAuthN bool, inst string) error {
	tok, err := d.iamAuthNTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	authType := connectorspb.MetadataExchangeRequest_DB_NATIVE
	if useIAMAuthN {
		authType = connectorspb.MetadataExchangeRequest_AUTO_IAM
	}
	d.logger.Debugf(ctx, "[%v] Metadata exchange start (token expiry = %v, token size = %v, auth type = %v)",
		inst, tok.Expiry.UTC().Format(time.RFC3339), len(tok.Value), authType)
	req := &connectorspb.MetadataExchangeRequest{
		UserAgent:   d.userAgent,
		AuthType:    authType,
		Oauth2Token: tok.Value,
	}
	m, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	b := d.buffer.get()
	defer d.buffer.put(b)

	buf := *b
	reqSize := proto.Size(req)
	binary.BigEndian.PutUint32(buf, uint32(reqSize))
	buf = append(buf[:4], m...)

	// Set IO deadline before write
	err = conn.SetDeadline(time.Now().Add(ioTimeout))
	if err != nil {
		return err
	}
	defer conn.SetDeadline(time.Time{})

	_, err = conn.Write(buf)
	if err != nil {
		return err
	}

	// Reset IO deadline before read
	err = conn.SetDeadline(time.Now().Add(ioTimeout))
	if err != nil {
		return err
	}
	defer conn.SetDeadline(time.Time{})

	buf = buf[:4]
	if _, err = io.ReadFull(conn, buf); err != nil {
		return err
	}

	respSize := binary.BigEndian.Uint32(buf)
	if respSize == 0 {
		return errEmptyMetadataExchangeResponse
	}
	if respSize > maxMessageSize {
		return fmt.Errorf("%w: %d > %d", errOversizedMetadataExchangeResponse, respSize, maxMessageSize)
	}
	resp := buf[:respSize]
	if _, err = io.ReadFull(conn, resp); err != nil {
		return err
	}

	var mdxResp connectorspb.MetadataExchangeResponse
	err = proto.Unmarshal(resp, &mdxResp)
	if err != nil {
		return err
	}
	d.logger.Debugf(ctx, "[%v] Metadata exchange finish (result = %v)",
		inst, mdxResp.GetResponseCode())

	if mdxResp.GetResponseCode() != connectorspb.MetadataExchangeResponse_OK {
		return errors.New(mdxResp.GetError())
	}

	return nil
}

const maxMessageSize = 16 * 1024 // 16 kb

var (
	errEmptyMetadataExchangeResponse     = errors.New("metadata exchange response size is 0")
	errOversizedMetadataExchangeResponse = errors.New("metadata exchange response size exceeds max allowed size")
)

type buffer struct {
	pool sync.Pool
}

func newBuffer() *buffer {
	return &buffer{
		pool: sync.Pool{
			New: func() any {
				buf := make([]byte, maxMessageSize)
				return &buf
			},
		},
	}
}

func (b *buffer) get() *[]byte {
	return b.pool.Get().(*[]byte)
}

func (b *buffer) put(buf *[]byte) {
	b.pool.Put(buf)
}

// newInstrumentedConn initializes an instrumentedConn that on closing will
// decrement the number of open connects and record the result. Byte counters
// are reported periodically by the Dialer's reporter goroutine, which the
// caller is responsible for registering the connection with.
func newInstrumentedConn(conn net.Conn, mr telv2.MetricRecorder, a telv2.Attributes, closeFunc func(), dialerID, instance string) *instrumentedConn {
	return &instrumentedConn{
		Conn:           conn,
		closeFunc:      closeFunc,
		dialerID:       dialerID,
		instance:       instance,
		metricRecorder: mr,
		attrs:          a,
	}
}

// instrumentedConn wraps a net.Conn and invokes closeFunc when the connection
// is closed.
type instrumentedConn struct {
	net.Conn
	closeOnce      sync.Once
	closeFunc      func()
	dialerID       string
	instance       string
	metricRecorder telv2.MetricRecorder
	attrs          telv2.Attributes
	bytesRead      atomic.Int64
	bytesWritten   atomic.Int64
}

// Read delegates to the underlying net.Conn interface and records number of
// bytes read.
func (i *instrumentedConn) Read(b []byte) (int, error) {
	bytesRead, err := i.Conn.Read(b)
	// A read may return bytes and an error together, so count whatever was
	// transferred regardless of the error.
	if bytesRead > 0 {
		i.bytesRead.Add(int64(bytesRead))
	}
	return bytesRead, err
}

// Write delegates to the underlying net.Conn interface and records number of
// bytes written.
func (i *instrumentedConn) Write(b []byte) (int, error) {
	bytesWritten, err := i.Conn.Write(b)
	// A write may report a partial write and an error together, so count
	// whatever was transferred regardless of the error.
	if bytesWritten > 0 {
		i.bytesWritten.Add(int64(bytesWritten))
	}
	return bytesWritten, err
}

// Close delegates to the underlying net.Conn interface and reports the close.
// It is safe to call Close multiple times; the closeFunc and final metric
// report will only execute once.
func (i *instrumentedConn) Close() error {
	i.closeOnce.Do(func() {
		i.reportCounters()
		i.closeFunc()
	})
	return i.Conn.Close()
}

func (i *instrumentedConn) reportCounters() {
	bytesRead := i.bytesRead.Swap(0)
	bytesWritten := i.bytesWritten.Swap(0)
	// Recording a counter is not free: it allocates and, for OpenCensus,
	// serializes through a single worker goroutine. An idle connection has
	// nothing to add to either counter, so skip the work entirely.
	if bytesRead == 0 && bytesWritten == 0 {
		return
	}
	ctx := context.Background()
	tel.RecordBytesReceived(ctx, bytesRead, i.instance, i.dialerID)
	tel.RecordBytesSent(ctx, bytesWritten, i.instance, i.dialerID)
	i.metricRecorder.RecordBytesRxCount(ctx, bytesRead, i.attrs)
	i.metricRecorder.RecordBytesTxCount(ctx, bytesWritten, i.attrs)
}

// Close closes the Dialer; it prevents the Dialer from refreshing the information
// needed to connect.
func (d *Dialer) Close() error {
	// Check if Close has already been called.
	select {
	case <-d.closed:
		return nil
	default:
	}
	close(d.closed)

	d.lock.Lock()
	for _, i := range d.cache {
		_ = i.Close()
	}
	d.lock.Unlock()

	d.domainsMu.Lock()
	for _, w := range d.domains {
		w.Stop()
	}
	d.domainsMu.Unlock()
	// Flush the byte counters of any still-open connections before the
	// exporters shut down, otherwise their last interval of traffic is lost.
	d.reportOpenConns()

	d.metricsMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), metricShutdownTimeout)
	defer cancel()
	for _, mr := range d.metricRecorders {
		// Best effort shutdown for internal metric exporter. An error here
		// isn't actionable and is just noise.
		_ = mr.Shutdown(ctx)
	}
	d.metricsMu.Unlock()
	// Close the metric client only after every recorder has flushed.
	if d.mClient != nil {
		_ = d.mClient.Close()
	}
	return nil

}

func (d *Dialer) connectionInfoCache(ctx context.Context, uri alloydb.InstanceURI, mr telv2.MetricRecorder) (monitoredCache, bool, error) {
	d.lock.RLock()
	c, ok := d.cache[uri]
	d.lock.RUnlock()
	if !ok {
		d.lock.Lock()
		defer d.lock.Unlock()
		// Recheck to ensure instance wasn't created between locks
		c, ok = d.cache[uri]
		if !ok {
			k, err := d.keyGenerator.rsaKey()
			if err != nil {
				return monitoredCache{}, ok, err
			}
			var cache connectionInfoCache
			switch {
			case d.lazyRefresh:
				cache = alloydb.NewLazyRefreshCache(
					uri,
					d.logger,
					d.client, k,
					d.refreshTimeout, d.dialerID,
					d.disableMetadataExchange,
					d.userAgent,
					mr,
				)
				d.logger.Debugf(ctx, "[%v] Connection info cache = lazy", uri.String())
			case d.staticConnInfo != nil:
				var err error
				cache, err = alloydb.NewStaticConnectionInfoCache(
					uri,
					d.logger,
					d.staticConnInfo,
				)
				if err != nil {
					return monitoredCache{}, ok, err
				}
				d.logger.Debugf(ctx, "[%v] Connection info cache = static", uri.String())
			default:
				cache = alloydb.NewRefreshAheadCache(
					uri,
					d.logger,
					d.client, k,
					d.refreshTimeout, d.dialerID,
					d.disableMetadataExchange,
					d.userAgent,
					mr,
				)
				d.logger.Debugf(ctx, "[%v] Connection info cache = refresh ahead", uri.String())
			}
			var open uint64
			c = monitoredCache{openConns: &open, connectionInfoCache: cache}
			d.cache[uri] = c
		}
	}
	return c, ok, nil
}
