package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/sferarc/pgserverless"
	"github.com/sferarc/pgserverless/pgfake"
)

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:4000": true,
		"localhost:4000": true,
		"[::1]:4000":     true,
		":4000":          false,
		"0.0.0.0:4000":   false,
		"10.0.0.1:4000":  false,
		"not-an-addr":    false,
	}
	for addr, want := range cases {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestTLSMode(t *testing.T) {
	if got := tlsFor("postgres://u:p@db:5432/app?sslmode=disable").mode; got != pgserverless.TLSDisable {
		t.Errorf("sslmode=disable: got %q", got)
	}
	if got := tlsFor("postgres://u:p@db:5432/app").mode; got != pgserverless.TLSRequire {
		t.Errorf("no sslmode: got %q", got)
	}
}

func TestTLSModeFallsBackToTheClearOnlyWhenSSLModeAllowsIt(t *testing.T) {
	for mode, want := range map[string]string{
		"allow":       pgserverless.TLSPrefer,
		"prefer":      pgserverless.TLSPrefer,
		"require":     pgserverless.TLSRequire,
		"verify-ca":   pgserverless.TLSRequire,
		"verify-full": pgserverless.TLSRequire,
	} {
		if got := tlsFor("postgres://u:p@db:5432/app?sslmode=" + mode).mode; got != want {
			t.Errorf("sslmode=%s: got %q, want %q", mode, got, want)
		}
	}
}

func TestTLSForChecksTheCertificateFromVerifyCAOrWithARootCert(t *testing.T) {
	for query, want := range map[string]bool{
		"":                                    false,
		"?sslmode=disable":                    false,
		"?sslmode=allow":                      true,
		"?sslmode=prefer":                     true,
		"?sslmode=require":                    true,
		"?sslmode=verify-ca":                  false,
		"?sslmode=verify-full":                false,
		"?sslmode=require&sslrootcert=ca.pem": false,
		"?sslmode=prefer&sslrootcert=system":  false,
	} {
		if got := tlsFor("postgres://u:p@db:5432/app" + query).skipVerify; got != want {
			t.Errorf("%q: skipVerify = %v, want %v", query, got, want)
		}
	}
}

func TestTLSForChecksTheHostNameOnlyFromVerifyFull(t *testing.T) {
	for query, want := range map[string]bool{
		"":                                        false,
		"?sslmode=require":                        false,
		"?sslmode=verify-ca":                      false,
		"?sslmode=verify-full":                    false,
		"?sslmode=require&sslrootcert=ca.pem":     true,
		"?sslmode=prefer&sslrootcert=ca.pem":      true,
		"?sslmode=verify-ca&sslrootcert=ca.pem":   true,
		"?sslmode=verify-full&sslrootcert=ca.pem": false,
		"?sslmode=verify-ca&sslrootcert=system":   false,
		"?sslmode=require&sslrootcert=system":     false,
	} {
		if got := tlsFor("postgres://u:p@db:5432/app" + query).caOnly; got != want {
			t.Errorf("%q: caOnly = %v, want %v", query, got, want)
		}
	}
}

func TestAdmissionsCarryTheCertificateCheck(t *testing.T) {
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	tls := tlsFor("postgres://owner:secret@db.example.test:5433/app?sslmode=require")
	req := httptest.NewRequest(http.MethodPost, "/sql", nil)
	req.Header.Set("Connection-String", "postgres://reader:pw@db.example.test/app")
	for name, admit := range map[string]pgserverless.HTTPAdmission{"http": httpAdmission(db, tls), "websocket": wsAdmission(db, tls)} {
		up, err := admit(req)
		if err != nil {
			t.Fatal(err)
		}
		if up.TLSMode != pgserverless.TLSRequire || !up.InsecureSkipVerify {
			t.Errorf("%s: got TLSMode %q InsecureSkipVerify %v, want require without the check", name, up.TLSMode, up.InsecureSkipVerify)
		}
	}
}

func TestLoadRootCAsReadsTheSSLRootCertFile(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pgfake.New(t).CertificatePEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	notPEM := filepath.Join(dir, "not.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots, err := loadRootCAs(tlsFor("postgres://u:p@db/app?sslmode=verify-full&sslrootcert=" + ca).rootCert)
	if err != nil || roots == nil {
		t.Fatalf("a PEM file: got %v, %v, want its roots", roots, err)
	}
	for _, rootCert := range []string{"", "system"} {
		if roots, err := loadRootCAs(rootCert); roots != nil || err != nil {
			t.Errorf("%q: got %v, %v, want the system roots", rootCert, roots, err)
		}
	}
	for _, rootCert := range []string{filepath.Join(dir, "missing.pem"), notPEM} {
		if _, err := loadRootCAs(rootCert); err == nil {
			t.Errorf("%q: want an error", rootCert)
		}
	}
	if got := tlsFor("postgres://u:p@db/app?sslmode=disable&sslrootcert=" + ca).rootCert; got != "" {
		t.Errorf("sslmode=disable: rootCert = %q, want none read", got)
	}
}

func TestAdmissionsCarryTheRootCAs(t *testing.T) {
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	tls := upstreamTLS{mode: pgserverless.TLSRequire, roots: roots, caOnly: true}
	req := httptest.NewRequest(http.MethodPost, "/sql", nil)
	req.Header.Set("Connection-String", "postgres://reader:pw@db.example.test/app")
	for name, admit := range map[string]pgserverless.HTTPAdmission{"http": httpAdmission(db, tls), "websocket": wsAdmission(db, tls)} {
		up, err := admit(req)
		if err != nil {
			t.Fatal(err)
		}
		if up.RootCAs != roots || !up.VerifyCAOnly {
			t.Errorf("%s: RootCAs or VerifyCAOnly not passed to the upstream", name)
		}
	}
}

func TestRunRefusesAnUnreadableSSLRootCert(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "127.0.0.1:0")
	t.Setenv("DATABASE_URL", "postgres://u:p@db/app?sslmode=verify-full&sslrootcert="+filepath.Join(t.TempDir(), "missing.pem"))
	if err := run(); err == nil || !strings.Contains(err.Error(), "sslrootcert") {
		t.Errorf("run() = %v, want an sslrootcert error", err)
	}
}

func TestTLSModeReadsSSLModeAfterAPasswordURLParseRefuses(t *testing.T) {
	dbURL := "postgres://u:50%off@db:5432/app?sslmode=disable"
	if _, err := pgserverless.ParseConnectionString(dbURL); err != nil {
		t.Fatalf("run() accepts this DATABASE_URL, so tlsFor must read it: %v", err)
	}
	if got := tlsFor(dbURL).mode; got != pgserverless.TLSDisable {
		t.Errorf("got %q, want %q", got, pgserverless.TLSDisable)
	}
	if got := tlsFor("postgres://u:50%off@db:5432/app?sslmode=require#x").mode; got != pgserverless.TLSRequire {
		t.Errorf("sslmode=require: got %q", got)
	}
	if got := tlsFor("postgres://u:50%off@db:5432/app#?sslmode=disable").mode; got != pgserverless.TLSRequire {
		t.Errorf("sslmode=disable in the fragment: got %q", got)
	}
}

func TestTLSModeIgnoresPassword(t *testing.T) {
	if got := tlsFor("postgres://u:sslmode=disable@db:5432/app").mode; got != pgserverless.TLSRequire {
		t.Errorf("sslmode in password: got %q", got)
	}
}

func TestHTTPAdmission(t *testing.T) {
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	admit := httpAdmission(db, upstreamTLS{mode: pgserverless.TLSDisable})

	t.Run("request credentials, DATABASE_URL host", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sql", nil)
		req.Header.Set("Connection-String", "postgres://reader:pw@elsewhere.example.test/other")
		up, err := admit(req)
		if err != nil {
			t.Fatal(err)
		}
		want := pgserverless.Upstream{
			Addr: "db.example.test:5433", ServerName: "db.example.test",
			User: "reader", Password: "pw", Database: "other", TLSMode: pgserverless.TLSDisable,
		}
		if up != want {
			t.Errorf("got %+v, want %+v", up, want)
		}
	})

	t.Run("no header is refused, never DATABASE_URL credentials", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sql", nil)
		up, err := admit(req)
		if err == nil {
			t.Fatalf("want an error, got %+v", up)
		}
	})

	t.Run("header without a password is refused like Neon", func(t *testing.T) {
		for _, conn := range []string{"postgres://postgres@elsewhere.example.test/app", "postgres://postgres:@elsewhere.example.test/app"} {
			req := httptest.NewRequest(http.MethodPost, "/sql", nil)
			req.Header.Set("Connection-String", conn)
			if _, err := admit(req); !errors.Is(err, pgserverless.ErrMissingPassword) {
				t.Errorf("%s: got %v, want ErrMissingPassword", conn, err)
			}
		}
	})

	t.Run("header without a database path is refused like Neon", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sql", nil)
		req.Header.Set("Connection-String", "postgres://reader:pw@elsewhere.example.test")
		if _, err := admit(req); !errors.Is(err, pgserverless.ErrMissingDatabase) {
			t.Errorf("got %v, want ErrMissingDatabase", err)
		}
	})

	t.Run("malformed header is refused", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sql", nil)
		req.Header.Set("Connection-String", "not a url")
		if _, err := admit(req); err == nil {
			t.Error("want an error")
		}
	})
}

func TestWSAdmissionCarriesNoCredentials(t *testing.T) {
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v2", nil)
	up, err := wsAdmission(db, upstreamTLS{mode: pgserverless.TLSRequire})(req)
	if err != nil {
		t.Fatal(err)
	}
	want := pgserverless.Upstream{Addr: "db.example.test:5433", ServerName: "db.example.test", TLSMode: pgserverless.TLSRequire}
	if up != want {
		t.Errorf("got %+v, want %+v", up, want)
	}
}

func TestRunRedactsDatabaseURL(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "127.0.0.1:0")
	t.Setenv("DATABASE_URL", "postgres://u:s3cret@db:bad/app")
	err := run()
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("run() = %v, want an error without the password", err)
	}
}

// A typo for 5432 used to start and dial port 18912 on POST /sql.
func TestRunRefusesADatabaseURLPortPastSixteenBits(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "127.0.0.1:0")
	t.Setenv("DATABASE_URL", "postgres://u:p@db:543200/app")
	if err := run(); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Errorf("run() = %v, want the DATABASE_URL error", err)
	}
}

func TestRunRefusesRemoteListener(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "0.0.0.0:0")
	t.Setenv("PGSERVERLESS_ALLOW_REMOTE", "")
	t.Setenv("PGSERVERLESS_ALLOW_UNAUTHENTICATED", "")
	t.Setenv("PGSERVERLESS_AUTH_TOKEN", "")
	t.Setenv("DATABASE_URL", "postgres://u:p@db/app")
	if err := run(); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("run() = %v, want a refusal", err)
	}
}

func TestSplitOrigins(t *testing.T) {
	got := splitOrigins(" https://a.example.test, ,https://b.example.test ")
	if strings.Join(got, "|") != "https://a.example.test|https://b.example.test" {
		t.Errorf("got %q", got)
	}
	if got := splitOrigins(""); got != nil {
		t.Errorf("empty: got %q, want nil so CORS stays off", got)
	}
}

func TestBearerMatches(t *testing.T) {
	for header, want := range map[string]bool{
		"Bearer s3cret":    true,
		"bearer s3cret":    true,
		"BEARER\ts3cret ":  true,
		"Bearer   s3cret":  true,
		"Bearer s3cre":     false,
		"Bearer s3cretx":   false,
		"Bearer":           false,
		"Bearer ":          false,
		"Bearers3cret":     false,
		"Basic s3cret":     false,
		"":                 false,
		"Bearer s3 cret":   false,
		" Bearer s3cret":   false,
		"Bearer s3cret\tx": false,
	} {
		if got := bearerMatches(header, "s3cret"); got != want {
			t.Errorf("bearerMatches(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestAuthTokenGuardsBothTransports(t *testing.T) {
	var reached []string
	inner := func(r *http.Request) (pgserverless.Upstream, error) {
		reached = append(reached, r.URL.Path)
		// A status no other path answers, so the test sees the token check passed without dialing a database.
		return pgserverless.Upstream{}, &pgserverless.AdmissionError{Status: http.StatusTeapot, Message: "admitted"}
	}
	srv := httptest.NewServer(newMux(requireToken("s3cret", inner), requireToken("s3cret", inner), []string{"*"}, nil))
	defer srv.Close()

	do := func(method, path, auth string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(`{"query":"SELECT 1","params":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Connection-String", "postgres://u:p@db/app")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for _, path := range []string{"/sql", "/v2"} {
		method := http.MethodPost
		if path == "/v2" {
			method = http.MethodGet
		}
		for auth, want := range map[string]int{
			"":              http.StatusUnauthorized,
			"Bearer wrong":  http.StatusUnauthorized,
			"Basic s3cret":  http.StatusUnauthorized,
			"Bearer s3cret": http.StatusTeapot,
		} {
			if got := do(method, path, auth); got != want {
				t.Errorf("%s %s with %q: status %d, want %d", method, path, auth, got, want)
			}
		}
	}
	if strings.Join(reached, ",") != "/sql,/v2" {
		t.Errorf("admission reached for %q, want only the two requests with the token", reached)
	}

	// A browser preflight carries no Authorization, so it must not need the token.
	if got := do(http.MethodOptions, "/sql", ""); got != http.StatusOK {
		t.Errorf("OPTIONS /sql: status %d, want 200", got)
	}
	if got := do(http.MethodGet, "/health", ""); got != http.StatusOK {
		t.Errorf("GET /health: status %d, want 200", got)
	}
}

func TestNoAuthTokenAdmitsWithoutAuthorization(t *testing.T) {
	called := false
	admit := requireToken("", func(*http.Request) (pgserverless.Upstream, error) {
		called = true
		return pgserverless.Upstream{}, nil
	})
	if _, err := admit(httptest.NewRequest(http.MethodPost, "/sql", nil)); err != nil || !called {
		t.Errorf("got %v, called %v, want the inner admission to run", err, called)
	}
}

func TestRunAcceptsRemoteListenerWithAuthToken(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "0.0.0.0:0")
	t.Setenv("PGSERVERLESS_ALLOW_REMOTE", "")
	t.Setenv("PGSERVERLESS_AUTH_TOKEN", "s3cret")
	// An invalid DATABASE_URL stops run right after the listener check, so nothing binds.
	t.Setenv("DATABASE_URL", "postgres://u:p@db:bad/app")
	if err := run(); err == nil || strings.Contains(err.Error(), "refusing") {
		t.Errorf("run() = %v, want the DATABASE_URL error, not a refusal", err)
	}
}

func TestRunAcceptsRemoteListenerWithEitherAllowSetting(t *testing.T) {
	for _, name := range []string{"PGSERVERLESS_ALLOW_REMOTE", "PGSERVERLESS_ALLOW_UNAUTHENTICATED"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PGSERVERLESS_ADDR", "0.0.0.0:0")
			t.Setenv("PGSERVERLESS_AUTH_TOKEN", "")
			t.Setenv("PGSERVERLESS_ALLOW_REMOTE", "")
			t.Setenv("PGSERVERLESS_ALLOW_UNAUTHENTICATED", "")
			t.Setenv(name, "true")
			t.Setenv("DATABASE_URL", "postgres://u:p@db:bad/app")
			if err := run(); err == nil || strings.Contains(err.Error(), "refusing") {
				t.Errorf("run() = %v, want the DATABASE_URL error, not a refusal", err)
			}
		})
	}
}

func TestLogLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{"": slog.LevelInfo, "info": slog.LevelInfo, "DEBUG": slog.LevelDebug, " warn ": slog.LevelWarn, "error": slog.LevelError} {
		if got, err := logLevel(in); err != nil || got != want {
			t.Errorf("logLevel(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	if _, err := logLevel("verbose"); err == nil {
		t.Error(`logLevel("verbose") = nil error, want a refusal`)
	}
}

func TestRunRefusesAnUnknownLogLevel(t *testing.T) {
	t.Setenv("PGSERVERLESS_LOG_LEVEL", "verbose")
	if err := run(); err == nil || !strings.Contains(err.Error(), "PGSERVERLESS_LOG_LEVEL") {
		t.Errorf("run() = %v, want the log level refused", err)
	}
}

func TestLogHandler(t *testing.T) {
	for _, tc := range []struct{ format, want string }{
		{"", "level=INFO msg=hello n=1\n"},
		{"text", "level=INFO msg=hello n=1\n"},
		{" JSON ", `{"level":"INFO","msg":"hello","n":1}` + "\n"},
	} {
		var buf bytes.Buffer
		h, err := logHandler(tc.format, &buf, slog.LevelInfo)
		if err != nil {
			t.Fatalf("logHandler(%q) error: %v", tc.format, err)
		}
		slog.New(dropTime{h}).Info("hello", "n", 1)
		if got := buf.String(); got != tc.want {
			t.Errorf("logHandler(%q) wrote %q, want %q", tc.format, got, tc.want)
		}
	}
	if _, err := logHandler("logfmt", io.Discard, slog.LevelInfo); err == nil || !strings.Contains(err.Error(), "text or json") {
		t.Errorf(`logHandler("logfmt") = %v, want a refusal naming text and json`, err)
	}
}

func TestLogHandlerKeepsTheLevel(t *testing.T) {
	var buf bytes.Buffer
	h, err := logHandler("json", &buf, slog.LevelWarn)
	if err != nil {
		t.Fatal(err)
	}
	slog.New(h).Info("dropped")
	if buf.Len() != 0 {
		t.Errorf("json handler at warn wrote an info record: %q", buf.String())
	}
}

func TestRunRefusesAnUnknownLogFormat(t *testing.T) {
	t.Setenv("PGSERVERLESS_LOG_FORMAT", "logfmt")
	if err := run(); err == nil || !strings.Contains(err.Error(), "PGSERVERLESS_LOG_FORMAT") {
		t.Errorf("run() = %v, want the log format refused", err)
	}
}

// dropTime zeroes each record's time so the handlers leave the time attribute out.
type dropTime struct{ slog.Handler }

func (d dropTime) Handle(ctx context.Context, r slog.Record) error {
	r.Time = time.Time{}
	return d.Handler.Handle(ctx, r)
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"":                      true,
		"localhost":             true,
		"LOCALHOST:4000":        true,
		"app.localhost:4000":    true,
		"localhost.:4000":       true,
		"127.0.0.1:4000":        true,
		"127.1.2.3":             true,
		"[::1]:4000":            true,
		"[::1]":                 true,
		"attacker.example:4000": false,
		"localhost.example":     false,
		"10.0.0.5:4000":         false,
		"0.0.0.0:4000":          false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// guardedStatus runs one request through guardBrowsers and returns the status admission answered.
func guardedStatus(t *testing.T, loopback bool, origins []string, ws bool, host, origin string) int {
	t.Helper()
	admitted := func(*http.Request) (pgserverless.Upstream, error) {
		return pgserverless.Upstream{}, &pgserverless.AdmissionError{Status: http.StatusTeapot, Message: "admitted"}
	}
	admitHTTP, admitWS := guardBrowsers(loopback, origins, admitted, admitted)
	admit, method, path := admitHTTP, http.MethodPost, "/sql"
	if ws {
		admit, method, path = admitWS, http.MethodGet, "/v2"
	}
	req := httptest.NewRequest(method, "http://"+host+path, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	_, err := admit(req)
	var aerr *pgserverless.AdmissionError
	if !errors.As(err, &aerr) {
		t.Fatalf("admission returned %v, want an AdmissionError", err)
	}
	return aerr.Status
}

func TestTokenlessWebSocketRefusesForeignOrigins(t *testing.T) {
	for _, tc := range []struct {
		name    string
		origins []string
		origin  string
		want    int
	}{
		{"no Origin, as from Node", nil, "", http.StatusTeapot},
		{"another site", nil, "https://attacker.example", http.StatusForbidden},
		{"opaque origin", nil, "null", http.StatusForbidden},
		{"a dev page on another port", nil, "http://localhost:3000", http.StatusForbidden},
		{"its own origin", nil, "http://localhost:4000", http.StatusTeapot},
		{"a listed origin", []string{"http://localhost:3000"}, "http://localhost:3000", http.StatusTeapot},
		{"any origin under *", []string{"*"}, "https://attacker.example", http.StatusTeapot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := guardedStatus(t, true, tc.origins, true, "localhost:4000", tc.origin); got != tc.want {
				t.Errorf("status %d, want %d", got, tc.want)
			}
		})
	}
	// POST /sql is left to CORS, which already keeps a foreign page from sending Connection-String.
	if got := guardedStatus(t, true, nil, false, "localhost:4000", "https://attacker.example"); got != http.StatusTeapot {
		t.Errorf("POST /sql with a foreign Origin: status %d, want it left to CORS", got)
	}
}

func TestTokenlessLoopbackListenerRefusesARebindingHost(t *testing.T) {
	for _, ws := range []bool{false, true} {
		if got := guardedStatus(t, true, nil, ws, "attacker.example:4000", ""); got != http.StatusForbidden {
			t.Errorf("ws=%v: rebinding Host answered %d, want 403", ws, got)
		}
		if got := guardedStatus(t, true, nil, ws, "127.0.0.1:4000", ""); got != http.StatusTeapot {
			t.Errorf("ws=%v: loopback Host answered %d, want it admitted", ws, got)
		}
		// Beyond loopback the server's own name is unknown, so PGSERVERLESS_ALLOW_REMOTE leaves Host to the network.
		if got := guardedStatus(t, false, nil, ws, "pgserverless.internal:4000", ""); got != http.StatusTeapot {
			t.Errorf("ws=%v: remote listener Host answered %d, want it admitted", ws, got)
		}
	}
}

func TestTokenlessGuardRefusesBeforeTheUpgrade(t *testing.T) {
	inner := func(*http.Request) (pgserverless.Upstream, error) {
		return pgserverless.Upstream{}, &pgserverless.AdmissionError{Status: http.StatusTeapot, Message: "admitted"}
	}
	admitHTTP, admitWS := guardBrowsers(true, nil, inner, inner)
	srv := httptest.NewServer(newMux(admitHTTP, admitWS, nil, nil))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v2", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Origin", "https://attacker.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin upgrade: status %d, want 403 and no 101", resp.StatusCode)
	}

	// GET /health runs no admission and touches no database, so it answers any Host.
	req, err = http.NewRequest(http.MethodGet, srv.URL+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "attacker.example"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /health: status %d, want 200", resp.StatusCode)
	}
}

func TestShutdownCancelsAStatementStillRunningAfterTheDrain(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT pg_sleep(60)", pgfake.Result{WaitForCancel: true})
	static := pgserverless.StaticHTTPUpstream(pg.Addr())
	admit := func(r *http.Request) (pgserverless.Upstream, error) {
		up, err := static(r)
		up.InsecureSkipVerify = true
		return up, err
	}

	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	ts := httptest.NewUnstartedServer(newMux(admit, admit, nil, nil))
	ts.Config.BaseContext = func(net.Listener) context.Context { return requestCtx }
	ts.Start()
	defer ts.Close()

	type answer struct {
		status int
		body   string
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/sql", strings.NewReader(`{"query":"SELECT pg_sleep(60)"}`))
		if err != nil {
			answered <- answer{err: err}
			return
		}
		req.Header.Set("Connection-String", "postgres://u:p@db.example.test/app")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		answered <- answer{status: resp.StatusCode, body: string(b), err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for pg.Sessions() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the request never reached the database")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	if err := shutdown(ts.Config, cancelRequests, nil, 200*time.Millisecond, 5*time.Second); err != nil {
		t.Fatalf("shutdown: %v, want nil once the cancelled request answered", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("shutdown took %v, want it to end soon after the cancel", elapsed)
	}
	if got := pg.CancelRequests(); got != 1 {
		t.Errorf("database received %d CancelRequests, want 1: the statement was left running", got)
	}
	a := <-answered
	if a.err != nil {
		t.Fatalf("request: %v, want an answer before the server stopped", a.err)
	}
	if a.status != http.StatusBadRequest || !strings.Contains(a.body, "08P01") {
		t.Errorf("request answered %d %s, want 400 with 08P01", a.status, a.body)
	}
}

func TestShutdownReturnsAtOnceWithNothingRunning(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	defer ts.Close()
	cancelled := false
	if err := shutdown(ts.Config, func() { cancelled = true }, nil, time.Second, time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if cancelled {
		t.Error("shutdown cancelled request contexts with no request running")
	}
}

func TestShutdownCancelsATunnelStatementStillRunningAfterTheDrain(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT pg_sleep(60)", pgfake.Result{WaitForCancel: true})
	admit := func(*http.Request) (pgserverless.Upstream, error) {
		return pgserverless.Upstream{Addr: pg.Addr(), InsecureSkipVerify: true}, nil
	}

	tunnels := &pgserverless.Tunnels{}
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	ts := httptest.NewUnstartedServer(newMux(admit, admit, nil, tunnels))
	ts.Config.BaseContext = func(net.Listener) context.Context { return requestCtx }
	ts.Start()
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/v2", &websocket.DialOptions{Subprotocols: []string{"pg"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.CloseNow()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	startup, _ := (&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u"}}).Encode(nil)
	if _, err := conn.Write(startup); err != nil {
		t.Fatalf("startup: %v", err)
	}
	fe := pgproto3.NewFrontend(conn, conn)
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("startup: %v", err)
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	fe.Send(&pgproto3.Query{String: "SELECT pg_sleep(60)"})
	if err := fe.Flush(); err != nil {
		t.Fatalf("query: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for tunnels.Running() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the statement never started in the tunnel")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// http.Server.Shutdown alone returns at once here, since it does not track the hijacked tunnel.
	start := time.Now()
	if err := shutdown(ts.Config, cancelRequests, tunnels, 200*time.Millisecond, 5*time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("shutdown took %v, want the tunnel's statement given the drain first", elapsed)
	}
	if got := pg.CancelRequests(); got != 1 {
		t.Errorf("database received %d CancelRequests, want 1: the tunnel's statement was left running", got)
	}
}

// serveWithIdleTimeout serves h through newServer on a loopback port and returns its address.
func serveWithIdleTimeout(t *testing.T, h http.Handler, idle time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := newServer(context.Background(), "", h, idle)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func TestServerClosesAnIdleKeepAliveConnection(t *testing.T) {
	addr := serveWithIdleTimeout(t, newMux(nil, nil, nil, nil), 100*time.Millisecond)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatalf("request: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Close {
		t.Fatal("the server closed the connection after the response, want it kept alive")
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("idle connection read %v, want io.EOF once the idle timeout passed", err)
	}
}

func TestIdleTimeoutLeavesAQuietTunnelOpen(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT 1", pgfake.Result{Cols: []pgfake.Col{{Name: "n", TypeOID: 23}}, Rows: [][]any{{int32(1)}}, Tag: "SELECT 1"})
	admit := func(*http.Request) (pgserverless.Upstream, error) {
		return pgserverless.Upstream{Addr: pg.Addr(), InsecureSkipVerify: true}, nil
	}
	addr := serveWithIdleTimeout(t, newMux(admit, admit, nil, nil), 100*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+addr+"/v2", &websocket.DialOptions{Subprotocols: []string{"pg"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.CloseNow()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	startup, _ := (&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u"}}).Encode(nil)
	if _, err := conn.Write(startup); err != nil {
		t.Fatalf("startup: %v", err)
	}
	fe := pgproto3.NewFrontend(conn, conn)
	readyForQuery := func(step string) {
		t.Helper()
		for {
			msg, err := fe.Receive()
			if err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
				return
			}
		}
	}
	readyForQuery("startup")

	time.Sleep(500 * time.Millisecond)
	fe.Send(&pgproto3.Query{String: "SELECT 1"})
	if err := fe.Flush(); err != nil {
		t.Fatalf("query after idling: %v", err)
	}
	readyForQuery("query after idling past the idle timeout")
}

func TestLoadClientCertReadsSSLCertAndSSLKey(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM := pgfake.ClientCertificate(t)
	certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	tls := tlsFor("postgres://u:p@db/app?sslmode=require&sslcert=" + certFile + "&sslkey=" + keyFile)
	cert, err := loadClientCert(tls.certFile, tls.keyFile)
	if err != nil || cert == nil {
		t.Fatalf("a PEM pair: got %v, %v, want the certificate", cert, err)
	}
	if cert, err := loadClientCert("", ""); cert != nil || err != nil {
		t.Errorf("neither set: got %v, %v, want no certificate", cert, err)
	}
	for name, pair := range map[string][2]string{
		"sslcert alone":    {certFile, ""},
		"sslkey alone":     {"", keyFile},
		"missing key file": {certFile, filepath.Join(dir, "missing.key")},
		"key is not a key": {certFile, certFile},
	} {
		if _, err := loadClientCert(pair[0], pair[1]); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if got := tlsFor("postgres://u:p@db/app?sslmode=disable&sslcert=" + certFile + "&sslkey=" + keyFile); got.certFile != "" || got.keyFile != "" {
		t.Errorf("sslmode=disable: read %q and %q, want neither", got.certFile, got.keyFile)
	}
}

func TestAdmissionsCarryTheClientCert(t *testing.T) {
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	cert := &tls.Certificate{}
	up := upstreamTLS{mode: pgserverless.TLSRequire, cert: cert}
	req := httptest.NewRequest(http.MethodPost, "/sql", nil)
	req.Header.Set("Connection-String", "postgres://reader:pw@db.example.test/app")
	for name, admit := range map[string]pgserverless.HTTPAdmission{"http": httpAdmission(db, up), "websocket": wsAdmission(db, up)} {
		got, err := admit(req)
		if err != nil {
			t.Fatal(err)
		}
		if got.ClientCert != cert {
			t.Errorf("%s: ClientCert not passed to the upstream", name)
		}
	}
}

func TestRunRefusesSSLCertWithoutSSLKey(t *testing.T) {
	t.Setenv("PGSERVERLESS_ADDR", "127.0.0.1:0")
	t.Setenv("DATABASE_URL", "postgres://u:p@db/app?sslmode=require&sslcert="+filepath.Join(t.TempDir(), "client.crt"))
	if err := run(); err == nil || !strings.Contains(err.Error(), "sslkey") {
		t.Errorf("run() = %v, want an sslcert and sslkey error", err)
	}
}

// servingCertFiles writes a self-signed certificate for 127.0.0.1 and its key as PEM files and returns their paths and the certificate.
func servingCertFiles(t *testing.T) (certFile, keyFile string, certPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "pgserverless-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, certPEM
}

func TestLoadServingCert(t *testing.T) {
	certFile, keyFile, _ := servingCertFiles(t)
	if cert, err := loadServingCert(certFile, keyFile); err != nil || cert == nil {
		t.Fatalf("a PEM pair: got %v, %v, want the certificate", cert, err)
	}
	if cert, err := loadServingCert("", ""); cert != nil || err != nil {
		t.Errorf("neither set: got %v, %v, want plain HTTP", cert, err)
	}
	if cfg := servingTLSConfig(nil); cfg != nil {
		t.Errorf("no certificate: TLS config %v, want none", cfg)
	}
	for name, pair := range map[string][2]string{
		"cert alone":       {certFile, ""},
		"key alone":        {"", keyFile},
		"missing key file": {certFile, filepath.Join(t.TempDir(), "missing.key")},
		"key is not a key": {certFile, certFile},
	} {
		if _, err := loadServingCert(pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "PGSERVERLESS_TLS_CERT and PGSERVERLESS_TLS_KEY") {
			t.Errorf("%s: got %v, want an error naming both variables", name, err)
		}
	}
}

func TestRunRefusesTLSCertWithoutTLSKey(t *testing.T) {
	certFile, _, _ := servingCertFiles(t)
	t.Setenv("PGSERVERLESS_ADDR", "127.0.0.1:0")
	t.Setenv("DATABASE_URL", "postgres://u:p@db/app")
	t.Setenv("PGSERVERLESS_TLS_CERT", certFile)
	t.Setenv("PGSERVERLESS_TLS_KEY", "")
	if err := run(); err == nil || !strings.Contains(err.Error(), "PGSERVERLESS_TLS_KEY") {
		t.Errorf("run() = %v, want the TLS pair refused", err)
	}
}

func TestServeAnswersOverTLSWithTheCertificate(t *testing.T) {
	certFile, keyFile, certPEM := servingCertFiles(t)
	cert, err := loadServingCert(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgserverless.ParseConnectionString("postgres://owner:secret@db.example.test:5433/app")
	if err != nil {
		t.Fatal(err)
	}
	admit := httpAdmission(db, upstreamTLS{})
	srv := newServer(context.Background(), "", newMux(admit, admit, nil, nil), idleTimeout)
	srv.TLSConfig = servingTLSConfig(cert)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serve(srv, ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve() = %v, want http.ErrServerClosed", err)
		}
	})

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}, Timeout: 10 * time.Second}
	base := "https://" + ln.Addr().String()

	res, err := client.Get(base + "/health")
	if err != nil {
		t.Fatalf("GET /health over TLS: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || res.TLS == nil || !strings.Contains(string(body), `"ok"`) {
		t.Errorf("GET /health = %d %q (TLS %v), want 200 ok over TLS", res.StatusCode, body, res.TLS != nil)
	}

	// No Connection-String: the handler answers before dialing, which shows POST /sql is served too.
	res, err = client.Post(base+"/sql", "application/json", strings.NewReader(`{"query":"SELECT 1"}`))
	if err != nil {
		t.Fatalf("POST /sql over TLS: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("POST /sql without Connection-String = %d, want 400", res.StatusCode)
	}

	plain, err := http.Get("http://" + ln.Addr().String() + "/health")
	if err == nil {
		_ = plain.Body.Close()
		if plain.StatusCode == http.StatusOK {
			t.Error("plain HTTP on the TLS listener answered 200, want it refused")
		}
	}
}

func TestMaxConnections(t *testing.T) {
	for in, want := range map[string]int{"": 0, " 5 ": 5, "1": 1} {
		if got, err := maxConnections(in); err != nil || got != want {
			t.Errorf("%q: got %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"0", "-1", "ten", "1.5"} {
		if _, err := maxConnections(in); err == nil {
			t.Errorf("%q: want an error", in)
		}
	}
}
