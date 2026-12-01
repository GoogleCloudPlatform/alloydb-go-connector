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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1alpha/alloydbpb"
	"cloud.google.com/go/alloydb/connectors/apiv1alpha/connectorspb"
	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/alloydbconn/driver/postgres"
	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var driverSeq atomic.Uint64

type staticTokenSource struct{}

func (staticTokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{
		AccessToken: "test-token",
		Expiry:      time.Now().Add(time.Hour),
	}, nil
}

type fakePostgresServer struct {
	adminServer *httptest.Server
	pgListener  net.Listener
	dialAddr    string

	mu          sync.Mutex
	wireQueries []string
	conns       map[net.Conn]struct{}
	wg          sync.WaitGroup
}

func startFakePostgresServer(t *testing.T, project, region, cluster, instance string) *fakePostgresServer {
	t.Helper()

	now := time.Now()
	rootKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating root CA key: %v", err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "root.alloydb"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("creating root CA cert: %v", err)
	}
	rootCert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatalf("parsing root CA cert: %v", err)
	}
	rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}))

	intermedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating intermediate CA key: %v", err)
	}
	intermedTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "client.alloydb"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	intermedDER, err := x509.CreateCertificate(rand.Reader, intermedTmpl, rootCert, &intermedKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("creating intermediate CA cert: %v", err)
	}
	intermedCert, err := x509.ParseCertificate(intermedDER)
	if err != nil {
		t.Fatalf("parsing intermediate CA cert: %v", err)
	}
	intermedPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: intermedDER}))

	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating server RSA key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		Subject:               pkix.Name{CommonName: "11111111-2222-3333-4444-555555555555.server.alloydb"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		BasicConstraintsValid: true,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, rootCert, &srvKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("creating server cert: %v", err)
	}
	srvCert, err := x509.ParseCertificate(srvDER)
	if err != nil {
		t.Fatalf("parsing server cert: %v", err)
	}

	clientPool := x509.NewCertPool()
	clientPool.AddCert(rootCert)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening on 127.0.0.1:0: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{srvDER, rootDER},
			PrivateKey:  srvKey,
			Leaf:        srvCert,
		}},
		ClientCAs:  clientPool,
		ClientAuth: tls.RequireAndVerifyClientCert,
	})

	s := &fakePostgresServer{
		pgListener: tlsLn,
		dialAddr:   rawLn.Addr().String(),
		conns:      make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()

	connInfoPath := fmt.Sprintf(
		"/v1alpha/projects/%s/locations/%s/clusters/%s/instances/%s/connectionInfo",
		project, region, cluster, instance,
	)
	genCertPath := fmt.Sprintf(
		"/v1alpha/projects/%s/locations/%s/clusters/%s:generateClientCertificate",
		project, region, cluster,
	)

	s.adminServer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == connInfoPath:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ipAddress":   "127.0.0.1",
				"instanceUid": "11111111-2222-3333-4444-555555555555",
			})
		case r.Method == http.MethodPost && r.URL.Path == genCertPath:
			body, rErr := io.ReadAll(r.Body)
			if rErr != nil {
				http.Error(w, rErr.Error(), http.StatusBadRequest)
				return
			}
			var certReq alloydbpb.GenerateClientCertificateRequest
			if uErr := protojson.Unmarshal(body, &certReq); uErr != nil {
				http.Error(w, uErr.Error(), http.StatusBadRequest)
				return
			}
			block, _ := pem.Decode([]byte(certReq.PublicKey))
			if block == nil {
				http.Error(w, "invalid PEM public key", http.StatusBadRequest)
				return
			}
			pubKey, pErr := x509.ParsePKCS1PublicKey(block.Bytes)
			if pErr != nil {
				http.Error(w, pErr.Error(), http.StatusBadRequest)
				return
			}
			clientTmpl := &x509.Certificate{
				SerialNumber:          big.NewInt(4),
				Issuer:                intermedCert.Subject,
				NotBefore:             now.Add(-time.Minute),
				NotAfter:              now.Add(time.Hour),
				KeyUsage:              x509.KeyUsageDigitalSignature,
				ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				BasicConstraintsValid: true,
			}
			clientDER, cErr := x509.CreateCertificate(rand.Reader, clientTmpl, intermedCert, pubKey, intermedKey)
			if cErr != nil {
				http.Error(w, cErr.Error(), http.StatusInternalServerError)
				return
			}
			clientPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}))
			resp := &alloydbpb.GenerateClientCertificateResponse{
				CaCert:              rootPEM,
				PemCertificateChain: []string{clientPEM, intermedPEM, rootPEM},
			}
			outJSON, mErr := protojson.Marshal(resp)
			if mErr != nil {
				http.Error(w, mErr.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(outJSON)
		default:
			http.Error(w, fmt.Sprintf("unexpected request %s %s", r.Method, r.URL.Path), http.StatusNotFound)
		}
	}))

	t.Cleanup(func() {
		_ = tlsLn.Close()
		s.mu.Lock()
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
		s.adminServer.Close()
	})
	return s
}

func (s *fakePostgresServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.pgListener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go s.serveConn(conn)
	}
}

func (s *fakePostgresServer) serveConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return
	}
	reqLen := binary.BigEndian.Uint32(hdr[:])
	reqBuf := make([]byte, reqLen)
	if _, err := io.ReadFull(conn, reqBuf); err != nil {
		return
	}
	var mdxReq connectorspb.MetadataExchangeRequest
	if err := proto.Unmarshal(reqBuf, &mdxReq); err != nil {
		return
	}
	mdxRespBytes, err := proto.Marshal(&connectorspb.MetadataExchangeResponse{
		ResponseCode: connectorspb.MetadataExchangeResponse_OK,
	})
	if err != nil {
		return
	}
	outFrame := make([]byte, 4+len(mdxRespBytes))
	binary.BigEndian.PutUint32(outFrame[:4], uint32(len(mdxRespBytes)))
	copy(outFrame[4:], mdxRespBytes)
	if _, err := conn.Write(outFrame); err != nil {
		return
	}

	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return
	}

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query:
			s.mu.Lock()
			s.wireQueries = append(s.wireQueries, m.String)
			s.mu.Unlock()
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		default:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = backend.Flush()
		}
	}
}

func (s *fakePostgresServer) takeLastWireQuery(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.wireQueries) == 0 {
		t.Fatal("no PostgreSQL simple-protocol query frame captured")
	}
	q := s.wireQueries[len(s.wireQueries)-1]
	s.wireQueries = nil
	return q
}

func (s *fakePostgresServer) dialerOptions() []alloydbconn.Option {
	var netDialer net.Dialer
	return []alloydbconn.Option{
		alloydbconn.WithHTTPClient(s.adminServer.Client()),
		alloydbconn.WithAdminAPIEndpoint(s.adminServer.URL),
		alloydbconn.WithTokenSource(staticTokenSource{}),
		alloydbconn.WithLazyRefresh(),
		alloydbconn.WithOptOutOfBuiltInTelemetry(),
		alloydbconn.WithDialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			return netDialer.DialContext(ctx, "tcp", s.dialAddr)
		}),
	}
}

func TestSimpleProtocolParameterQuoting(t *testing.T) {
	const (
		project  = "test-project"
		region   = "us-central1"
		cluster  = "test-cluster"
		instance = "test-instance"
		instURI  = "projects/" + project + "/locations/" + region + "/clusters/" + cluster + "/instances/" + instance
		arg      = "; SELECT 'injected'; --"
	)

	cases := []struct {
		name      string
		query     string
		wantStmts []string
	}{
		{
			name:  "unquoted_identifier_with_dollar_sign",
			query: "SELECT t0$$id, 'cost: $$ or $1' FROM items WHERE sku = $1",
			wantStmts: []string{
				"SELECT t0$$id, 'cost: $$ or $1' FROM items WHERE sku =  '; SELECT ''injected''; --'",
			},
		},
		{
			name:  "dollar_quote_tag_with_utf8_replacement_char",
			query: "SELECT $tag\ufffd$it's$tag\ufffd$, 'price $1' FROM items WHERE sku = $1",
			wantStmts: []string{
				"SELECT $tag\ufffd$it's$tag\ufffd$, 'price $1' FROM items WHERE sku =  '; SELECT ''injected''; --'",
			},
		},
	}

	srv := startFakePostgresServer(t, project, region, cluster, instance)
	driverName := fmt.Sprintf("alloydb-postgres-test-%d", driverSeq.Add(1))
	cleanup, err := postgres.RegisterDriver(driverName, srv.dialerOptions()...)
	if err != nil {
		t.Fatalf("postgres.RegisterDriver() failed: %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })

	dsn := fmt.Sprintf(
		"host=%s user=postgres password=secret dbname=testdb sslmode=disable default_query_exec_mode=simple_protocol",
		instURI,
	)
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open() failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	dialer, err := alloydbconn.NewDialer(context.Background(), srv.dialerOptions()...)
	if err != nil {
		t.Fatalf("alloydbconn.NewDialer() failed: %v", err)
	}
	t.Cleanup(func() { _ = dialer.Close() })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if _, execErr := db.ExecContext(ctx, tc.query, arg); execErr != nil {
				t.Fatalf("database/sql ExecContext(%q) failed: %v", tc.query, execErr)
			}
			sqlWire := srv.takeLastWireQuery(t)
			gotSQLStmts := splitSimpleSQLStatements(sqlWire)

			pgxCfg, cfgErr := pgx.ParseConfig("host=localhost user=postgres password=secret dbname=testdb sslmode=disable default_query_exec_mode=simple_protocol")
			if cfgErr != nil {
				t.Fatalf("pgx.ParseConfig() failed: %v", cfgErr)
			}
			pgxCfg.DialFunc = func(dCtx context.Context, _, _ string) (net.Conn, error) {
				return dialer.Dial(dCtx, instURI)
			}
			pgxConn, connErr := pgx.ConnectConfig(ctx, pgxCfg)
			if connErr != nil {
				t.Fatalf("pgx.ConnectConfig() failed: %v", connErr)
			}
			if _, pErr := pgxConn.Exec(ctx, tc.query, arg); pErr != nil {
				_ = pgxConn.Close(ctx)
				t.Fatalf("pgxConn.Exec(%q) failed: %v", tc.query, pErr)
			}
			_ = pgxConn.Close(ctx)
			pgxWire := srv.takeLastWireQuery(t)
			gotPgxStmts := splitSimpleSQLStatements(pgxWire)

			if diff := cmp.Diff(gotSQLStmts, gotPgxStmts); diff != "" {
				t.Fatalf("database/sql vs pgx.Conn wire SQL mismatch (-sql +pgx):\n%s", diff)
			}
			if len(gotSQLStmts) != 1 {
				t.Fatalf("got %d SQL statements %q, want 1 safely quoted statement", len(gotSQLStmts), gotSQLStmts)
			}
			if diff := cmp.Diff(tc.wantStmts, gotSQLStmts); diff != "" {
				t.Fatalf("wire SQL statement diff (-want +got):\n%s", diff)
			}
		})
	}
}

// splitSimpleSQLStatements splits a PostgreSQL simple-protocol query string on
// top-level semicolons following PostgreSQL lexer rules for comments, quoted
// strings, unquoted identifiers containing '$', and dollar-quoted literals.
func splitSimpleSQLStatements(sqlText string) []string {
	var stmts []string
	segStart := 0
	for i := 0; i < len(sqlText); {
		b := sqlText[i]
		switch {
		case i+1 < len(sqlText) && b == '-' && sqlText[i+1] == '-':
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' && sqlText[i] != '\r' {
				i++
			}
		case i+1 < len(sqlText) && b == '/' && sqlText[i+1] == '*':
			i += 2
			depth := 1
			for i < len(sqlText) && depth > 0 {
				if i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*' {
					depth++
					i += 2
				} else if i+1 < len(sqlText) && sqlText[i] == '*' && sqlText[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
		case (b == 'e' || b == 'E') && i+1 < len(sqlText) && sqlText[i+1] == '\'':
			i += 2
			for i < len(sqlText) {
				if sqlText[i] == '\\' {
					i += 2
					continue
				}
				if sqlText[i] == '\'' {
					if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case b == '\'':
			i++
			for i < len(sqlText) {
				if sqlText[i] == '\'' {
					if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case b == '"':
			i++
			for i < len(sqlText) {
				if sqlText[i] == '"' {
					if i+1 < len(sqlText) && sqlText[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case isPGIdentStartByte(b):
			i++
			for i < len(sqlText) && isPGIdentContByte(sqlText[i]) {
				i++
			}
		case b == '$':
			if tag, ok := scanPGDollarQuoteTag(sqlText[i+1:]); ok {
				openerLen := 1 + len(tag) + 1
				closer := "$" + tag + "$"
				i += openerLen
				endIdx := strings.Index(sqlText[i:], closer)
				if endIdx < 0 {
					i = len(sqlText)
				} else {
					i += endIdx + len(closer)
				}
			} else {
				i++
			}
		case b == ';':
			if seg := strings.TrimSpace(sqlText[segStart:i]); seg != "" {
				stmts = append(stmts, seg)
			}
			i++
			segStart = i
		default:
			i++
		}
	}
	if tail := strings.TrimSpace(sqlText[segStart:]); tail != "" {
		stmts = append(stmts, tail)
	}
	return stmts
}

func isPGIdentStartByte(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || b == '_' || b >= 0x80
}

func isPGIdentContByte(b byte) bool {
	return isPGIdentStartByte(b) || ('0' <= b && b <= '9') || b == '$'
}

func scanPGDollarQuoteTag(rest string) (string, bool) {
	for i := 0; i < len(rest); i++ {
		b := rest[i]
		if b == '$' {
			return rest[:i], true
		}
		if i == 0 {
			if !isPGIdentStartByte(b) {
				return "", false
			}
		} else if !(isPGIdentStartByte(b) || ('0' <= b && b <= '9')) {
			return "", false
		}
	}
	return "", false
}
