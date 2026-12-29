package oidcauth

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"

	"github.com/zekihan/go-commons/mockidp"
	"github.com/zekihan/go-commons/sqlitestore"
)

type testIdentity struct {
	Subject string
	Label   string
}

func openAuthDB(t *testing.T) *sqlitestore.Store {
	t.Helper()

	st, err := sqlitestore.Open(t.Context(), ":memory:", []string{Migration})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = st.Close() })

	return st
}

func newIDPService(t *testing.T) (*Service[testIdentity], *mockidp.Server) {
	t.Helper()

	idp, err := mockidp.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = idp.Close() })

	st := openAuthDB(t)

	service, err := New(t.Context(), &Config[testIdentity]{
		PublicURL:    "https://app.example",
		Issuer:       idp.Config.Issuer,
		ClientID:     idp.Config.ClientID,
		ClientSecret: idp.Config.ClientSecret,
		OwnerSubject: idp.Config.Subject,
		AppName:      "Test App",
		Authorize: func(info IdentityInfo) (testIdentity, bool) {
			return testIdentity{Subject: info.Subject, Label: "owner"}, info.Subject != ""
		},
	}, st.DB())
	if err != nil {
		t.Fatal(err)
	}

	return service, idp
}

func TestNewRequiresAuthorize(t *testing.T) {
	t.Parallel()

	_, err := New[IdentityInfo](t.Context(), &Config[IdentityInfo]{}, openAuthDB(t).DB())
	if err == nil {
		t.Fatal("New without Authorize succeeded")
	}
}

func TestIdentityInfoAuthorize(t *testing.T) {
	t.Parallel()

	info := IdentityInfo{Issuer: "https://issuer.example", Subject: "sub-1"}

	got, ok := IdentityInfoAuthorize(info)
	if !ok || got.Subject != "sub-1" {
		t.Fatalf("IdentityInfoAuthorize = %v, %v", got, ok)
	}

	if _, ok := IdentityInfoAuthorize(IdentityInfo{}); ok {
		t.Fatal("empty subject authorized")
	}
}

func noRedirectClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func doLoginFlow(t *testing.T, service *Service[testIdentity]) *http.Cookie {
	t.Helper()

	// Start sign-in.
	loginRec := httptest.NewRecorder()
	service.LoginHandler().ServeHTTP(loginRec,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/login", nil))

	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login status = %d, body %s", loginRec.Code, loginRec.Body.String())
	}

	var txCookie *http.Cookie

	for _, cookie := range loginRec.Result().Cookies() {
		if cookie.Name == "oidc_tx" {
			txCookie = cookie
		}
	}

	if txCookie == nil {
		t.Fatal("login did not set transaction cookie")
	}

	// Ask the provider to authorize; it redirects to the callback with a code.
	authReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		loginRec.Header().Get("Location"), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := noRedirectClient().Do(authReq)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	callbackURL, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	if callbackURL.Query().Get("code") == "" {
		t.Fatalf("authorize redirect has no code: %s", callbackURL)
	}

	// Complete sign-in at the callback.
	callbackReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/auth/callback?"+callbackURL.RawQuery, nil)
	callbackReq.AddCookie(txCookie)

	callbackRec := httptest.NewRecorder()
	service.CallbackHandler().ServeHTTP(callbackRec, callbackReq)

	if callbackRec.Code != http.StatusSeeOther {
		t.Fatalf("callback status = %d, body %s", callbackRec.Code, callbackRec.Body.String())
	}

	if location := callbackRec.Header().Get("Location"); location != "/" {
		t.Fatalf("callback redirect = %q, want /", location)
	}

	for _, cookie := range callbackRec.Result().Cookies() {
		if cookie.Name == "session" {
			return cookie
		}
	}

	t.Fatal("callback did not set session cookie")

	return nil
}

func TestLoginSessionAndLogout(t *testing.T) {
	t.Parallel()

	service, idp := newIDPService(t)
	sessionCookie := doLoginFlow(t, service)

	// The session authenticates and exposes the mapped generic identity.
	var got testIdentity

	var gotOK bool

	protected := service.RequireSession(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, gotOK = Identity[testIdentity](r.Context())

			w.WriteHeader(http.StatusOK)
		}),
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api", nil)
	req.AddCookie(sessionCookie)

	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !gotOK || got.Subject != idp.Config.Subject ||
		got.Label != "owner" {
		t.Fatalf("protected = %d, identity %v (ok %v)", rec.Code, got, gotOK)
	}

	// CSRF token is tied to the session cookie.
	formReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/submit",
		strings.NewReader(url.Values{"csrf": {service.CSRFToken(req)}}.Encode()))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formReq.AddCookie(sessionCookie)

	err := formReq.ParseForm()
	if err != nil {
		t.Fatal(err)
	}

	if !service.ValidCSRF(formReq) {
		t.Fatal("valid CSRF token rejected")
	}

	if service.CSRFToken(
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil),
	) != "" {
		t.Fatal("CSRF token without session cookie is not empty")
	}

	// Logout deletes the session.
	logoutReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/logout", nil)
	logoutReq.AddCookie(sessionCookie)

	logoutRec := httptest.NewRecorder()
	service.LogoutHandler().ServeHTTP(logoutRec, logoutReq)

	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d", logoutRec.Code)
	}

	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout status = %d, want 401", rec.Code)
	}
}

func TestRequireSessionRejectsMissingAndCallbackRejectsBadState(t *testing.T) {
	t.Parallel()

	service, _ := newIDPService(t)

	rec := httptest.NewRecorder()
	service.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session status = %d, want 401", rec.Code)
	}

	if !strings.Contains(rec.Body.String(), `"unauthenticated"`) {
		t.Fatalf("no session body = %s", rec.Body.String())
	}

	badReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/auth/callback?code=x&state=y", nil)
	//nolint:gosec // Test request cookie.
	badReq.AddCookie(&http.Cookie{Name: "oidc_tx", Value: "bogus"})

	badRec := httptest.NewRecorder()
	service.CallbackHandler().ServeHTTP(badRec, badReq)

	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad callback status = %d, want 400", badRec.Code)
	}
}

// Bearer fixture: a local issuer serving discovery and JWKS for a test RSA key.

type bearerFixture struct {
	now          time.Time
	service      *Service[IdentityInfo]
	key          *rsa.PrivateKey
	mldsaKey     *mldsa.PrivateKey
	issuer       string
	failNextJWKS atomic.Bool
}

const (
	testMCPClient   = "mcp-client"
	testMCPAudience = "https://app.example/mcp"
	testSubject     = "owner-subject"
)

func newBearerFixture(t *testing.T, client *http.Client) *bearerFixture {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	mldsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	issuer := httptest.NewServer(mux)
	t.Cleanup(issuer.Close)

	fixture := &bearerFixture{
		key:      key,
		mldsaKey: mldsaKey,
		issuer:   issuer.URL,
		now:      time.Now().Truncate(time.Second),
	}

	writeJSON := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")

		encodeErr := json.NewEncoder(w).Encode(value)
		if encodeErr != nil {
			t.Error(encodeErr)
		}
	}

	mux.HandleFunc("/.well-known/openid-configuration",
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{
				"issuer":                 issuer.URL,
				"authorization_endpoint": issuer.URL + "/authorize",
				"token_endpoint":         issuer.URL + "/token",
				"jwks_uri":               issuer.URL + "/jwks",
			})
		})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		if fixture.failNextJWKS.Swap(false) {
			http.Error(w, "Retry later", http.StatusServiceUnavailable)

			return
		}

		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: key.Public(), KeyID: "k1", Use: "sig", Algorithm: oidc.RS256},
			{Key: mldsaKey.Public(), KeyID: "k2", Use: "sig", Algorithm: oidc.MLDSA65},
		}})
	})

	service, err := New(t.Context(), &Config[IdentityInfo]{
		PublicURL:    "https://app.example",
		Issuer:       issuer.URL,
		ClientID:     "web-client",
		ClientSecret: "secret",
		OwnerSubject: testSubject,
		MCPClientID:  testMCPClient,
		MCPAudience:  testMCPAudience,
		Authorize:    IdentityInfoAuthorize,
		HTTPClient:   client,
	}, openAuthDB(t).DB())
	if err != nil {
		t.Fatal(err)
	}

	fixture.service = service
	service.now = func() time.Time { return fixture.now }

	return fixture
}

func TestDefaultHTTPClientAndJWKSRecovery(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)

	client := fixture.service.cfg.HTTPClient
	if client == nil || client == http.DefaultClient || client.Timeout != 12*time.Second {
		t.Fatalf("HTTP client = %+v, want dedicated client with a 12s timeout", client)
	}

	token := fixture.token(t, nil)
	fixture.failNextJWKS.Store(true)

	if rec := fixture.call(t, token); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer status after JWKS failure = %d, want 401", rec.Code)
	}

	if rec := fixture.call(t, token); rec.Code != http.StatusOK {
		t.Fatalf("bearer status after JWKS recovery = %d, want 200", rec.Code)
	}
}

func TestNewPreservesCustomHTTPClient(t *testing.T) {
	t.Parallel()

	client := &http.Client{Timeout: time.Second}

	fixture := newBearerFixture(t, client)
	if got := fixture.service.cfg.HTTPClient; got != client || got.Timeout != time.Second {
		t.Fatalf("HTTP client = %+v, want original client with a 1s timeout", got)
	}
}

func (fixture *bearerFixture) token(t *testing.T, mutate func(jwt.MapClaims)) string {
	t.Helper()

	claims := jwt.MapClaims{
		"iss":       fixture.issuer,
		"sub":       testSubject,
		"aud":       []string{testMCPAudience},
		"exp":       fixture.now.Add(5 * time.Minute).Unix(),
		"iat":       fixture.now.Unix(),
		"nbf":       fixture.now.Unix(),
		"client_id": testMCPClient,
		"name":      "Owner",
		"email":     "owner@example.com",
	}
	if mutate != nil {
		mutate(claims)
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["typ"] = "at+jwt"

	signed, err := token.SignedString(fixture.key)
	if err != nil {
		t.Fatal(err)
	}

	// jwt v5 omits kid unless set; the verifier does not require one here.
	return signed
}

func TestIDTokenAlgorithms(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)

	stranger, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]struct {
		alg    jose.SignatureAlgorithm
		key    any
		kid    string
		accept bool
	}{
		"RS256":               {jose.RS256, fixture.key, "k1", true},
		"ML-DSA-65":           {jose.MLDSA65, fixture.mldsaKey, "k2", true},
		"ML-DSA-65 wrong key": {jose.MLDSA65, stranger, "k2", false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			signer, err := jose.NewSigner(
				jose.SigningKey{Algorithm: test.alg, Key: test.key},
				(&jose.SignerOptions{}).WithHeader("kid", test.kid),
			)
			if err != nil {
				t.Fatal(err)
			}

			payload, err := json.Marshal(map[string]any{
				"iss": fixture.issuer,
				"sub": testSubject,
				"aud": "web-client",
				"iat": fixture.now.Unix(),
				"exp": fixture.now.Add(time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}

			signed, err := signer.Sign(payload)
			if err != nil {
				t.Fatal(err)
			}

			token, err := signed.CompactSerialize()
			if err != nil {
				t.Fatal(err)
			}

			_, err = fixture.service.verifier.Verify(t.Context(), token)
			if (err == nil) != test.accept {
				t.Fatalf("Verify() = %v, want accepted %v", err, test.accept)
			}
		})
	}
}

func (fixture *bearerFixture) call(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	fixture.service.RequireBearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := Identity[IdentityInfo](r.Context())
		if !ok || info.Subject != testSubject {
			t.Errorf("bearer identity = %v, ok %v", info, ok)
		}

		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)

	return rec
}

func TestRequireBearer(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)

	if rec := fixture.call(t, fixture.token(t, nil)); rec.Code != http.StatusOK {
		t.Fatalf("valid bearer status = %d, body %s", rec.Code, rec.Body.String())
	}

	cases := map[string]func(jwt.MapClaims){
		"wrong audience": func(c jwt.MapClaims) { c["aud"] = []string{"https://other.example"} },
		"wrong subject":  func(c jwt.MapClaims) { c["sub"] = "someone-else" },
		"wrong client":   func(c jwt.MapClaims) { c["client_id"] = "other-client" },
		"expired": func(c jwt.MapClaims) {
			c["exp"] = fixture.now.Add(-time.Minute).Unix()
			c["iat"] = fixture.now.Add(-time.Hour).Unix()
			c["nbf"] = fixture.now.Add(-time.Hour).Unix()
		},
	}

	for name, mutate := range cases {
		if rec := fixture.call(t, fixture.token(t, mutate)); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
	}

	if rec := fixture.call(t, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rec.Code)
	}

	if rec := fixture.call(t, "not-a-jwt"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed token status = %d, want 401", rec.Code)
	}

	// Protected resource metadata is served while bearer auth is enabled.
	rec := httptest.NewRecorder()
	fixture.service.ProtectedResourceHandler().ServeHTTP(rec,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/.well-known/oauth-protected-resource", nil))

	if rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), fmt.Sprintf(`"resource":%q`, testMCPAudience)) {
		t.Fatalf("protected resource = %d %s", rec.Code, rec.Body.String())
	}

	// Context without the middleware carries no identity.
	if _, ok := Identity[IdentityInfo](t.Context()); ok {
		t.Fatal("identity present on empty context")
	}
}

func TestBearerDisabled(t *testing.T) {
	t.Parallel()

	service, _ := newIDPService(t)

	if service.MCPEnabled() {
		t.Fatal("MCP reported enabled without a client")
	}

	rec := httptest.NewRecorder()
	service.ProtectedResourceHandler().ServeHTTP(rec,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/.well-known/oauth-protected-resource", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled protected resource status = %d, want 404", rec.Code)
	}
}

func TestRequireBearerAcceptsEveryConfiguredClient(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		single  string
		claim   string
		list    []string
		want    int
		enabled bool
	}{
		"single client":     {"one", "one", nil, http.StatusOK, true},
		"listed client":     {"", "two", []string{"one", "two"}, http.StatusOK, true},
		"single and listed": {"one", "one", []string{"two"}, http.StatusOK, true},
		"unlisted client":   {"one", "three", []string{"two"}, http.StatusUnauthorized, true},
		"empty claim":       {"one", "", []string{""}, http.StatusUnauthorized, true},
		"no clients":        {"", "", []string{""}, http.StatusNotFound, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newBearerFixture(t, nil)
			fixture.service.cfg.MCPClientID = test.single
			fixture.service.cfg.MCPClientIDs = test.list

			if got := fixture.service.MCPEnabled(); got != test.enabled {
				t.Errorf("MCPEnabled() = %v, want %v", got, test.enabled)
			}

			for _, claim := range []string{"client_id", "azp"} {
				token := fixture.token(t, func(c jwt.MapClaims) {
					delete(c, "client_id")
					c[claim] = test.claim
				})
				if rec := fixture.call(t, token); rec.Code != test.want {
					t.Errorf("%s status = %d, want %d", claim, rec.Code, test.want)
				}
			}
		})
	}
}

func TestRequireBearerExposesVerifiedClient(t *testing.T) {
	t.Parallel()

	const otherClient = "other-mcp-client"

	fixture := newBearerFixture(t, nil)
	fixture.service.cfg.MCPClientIDs = []string{otherClient}

	call := func(claims map[string]any) (int, *IdentityInfo) {
		var got *IdentityInfo

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+fixture.token(t, func(c jwt.MapClaims) {
			delete(c, "client_id")
			maps.Copy(c, claims)
		}))

		rec := httptest.NewRecorder()
		fixture.service.RequireBearer(
			http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if info, ok := Identity[IdentityInfo](r.Context()); ok {
					got = &info
				}
			}),
		).ServeHTTP(rec, req)

		return rec.Code, got
	}

	accepted := map[string]struct {
		claims map[string]any
		want   string
	}{
		"first by client_id":  {map[string]any{"client_id": testMCPClient}, testMCPClient},
		"first by azp":        {map[string]any{"azp": testMCPClient}, testMCPClient},
		"second by client_id": {map[string]any{"client_id": otherClient}, otherClient},
		"second by azp":       {map[string]any{"azp": otherClient}, otherClient},
		"client_id over unchecked azp": {
			map[string]any{"client_id": otherClient, "azp": "unknown"}, otherClient,
		},
	}
	for name, test := range accepted {
		code, info := call(test.claims)
		if code != http.StatusOK || info == nil || info.MCPClientID != test.want {
			t.Errorf("%s: status = %d, identity %+v, want client %q", name, code, info, test.want)
		}
	}

	refused := map[string]map[string]any{
		"unknown client_id":           {"client_id": "unknown"},
		"unknown azp":                 {"azp": "unknown"},
		"unknown client_id, good azp": {"client_id": "unknown", "azp": testMCPClient},
		"no client":                   {},
	}
	for name, claims := range refused {
		if code, info := call(claims); code != http.StatusUnauthorized || info != nil {
			t.Errorf("%s: status = %d, identity %+v, want 401", name, code, info)
		}
	}
}

func TestBrowserSignInHasNoMCPClient(t *testing.T) {
	t.Parallel()

	service, _ := newIDPService(t)
	// Even a web client that is also an MCP client must not be reported.
	service.cfg.MCPClientID = service.cfg.ClientID

	var seen []IdentityInfo

	authorize := service.cfg.Authorize
	service.cfg.Authorize = func(info IdentityInfo) (testIdentity, bool) {
		seen = append(seen, info)

		return authorize(info)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api", nil)
	req.AddCookie(doLoginFlow(t, service))

	rec := httptest.NewRecorder()
	service.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)

	// Authorize runs at the callback and again with the stored claims.
	if rec.Code != http.StatusOK || len(seen) != 2 {
		t.Fatalf("status = %d, Authorize calls = %d, want 200 and 2", rec.Code, len(seen))
	}

	for i, info := range seen {
		if info.MCPClientID != "" {
			t.Errorf("Authorize call %d: MCP client = %q, want empty", i, info.MCPClientID)
		}
	}
}

func (fixture *bearerFixture) session(t *testing.T, cookie *http.Cookie) IdentityInfo {
	t.Helper()

	var got IdentityInfo

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api", nil)
	req.AddCookie(cookie)

	rec := httptest.NewRecorder()
	fixture.service.RequireSession(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got, _ = Identity[IdentityInfo](r.Context())
		}),
	).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || got.Subject != testSubject {
		t.Fatalf("session status = %d, identity %+v", rec.Code, got)
	}

	return got
}

func TestSessionDoesNotStoreMCPClient(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)
	rec := httptest.NewRecorder()

	if !fixture.service.createSession(t.Context(), rec, IdentityInfo{
		Issuer: fixture.issuer, Subject: testSubject, MCPClientID: testMCPClient,
	}) {
		t.Fatal("could not create session")
	}

	if got := fixture.session(t, rec.Result().Cookies()[0]); got.MCPClientID != "" {
		t.Fatalf("session MCP client = %q, want empty", got.MCPClientID)
	}
}

// TestSessionStoredByV150 uses the schema and row format v1.5.0 wrote.
func TestSessionStoredByV150(t *testing.T) {
	t.Parallel()

	old, err := sqlitestore.Open(t.Context(), ":memory:", []string{`
		CREATE TABLE sessions (
			token_hash TEXT PRIMARY KEY,
			issuer TEXT NOT NULL,
			subject TEXT NOT NULL,
			name TEXT,
			email TEXT,
			created_at TEXT NOT NULL,
			renewed_at TEXT NOT NULL,
			expires_at TEXT NOT NULL
		);`})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = old.Close() })

	fixture := newBearerFixture(t, nil)
	fixture.service.db = old.DB()

	const cookieValue = "stored-session"

	// Renewal is due, so the update of an old row is covered as well.
	created := timestamp(fixture.now.Add(-2 * time.Hour))

	_, err = old.DB().ExecContext(t.Context(), `
		INSERT INTO sessions VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tokenHash(cookieValue), fixture.issuer, testSubject, "Owner", "owner@example.com",
		created, created, timestamp(fixture.now.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // Test request cookie.
	got := fixture.session(t, &http.Cookie{Name: "session", Value: cookieValue})
	if got.Name == nil || *got.Name != "Owner" || got.Email == nil ||
		*got.Email != "owner@example.com" || got.MCPClientID != "" {
		t.Fatalf("stored session identity = %+v", got)
	}
}

func TestIdentityInfoJSONOmitsMCPClient(t *testing.T) {
	t.Parallel()

	got, err := json.Marshal(IdentityInfo{Subject: testSubject, MCPClientID: testMCPClient})
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"name":null,"email":null,"subject":"owner-subject"}`; string(got) != want {
		t.Fatalf("JSON = %s, want %s", got, want)
	}
}

func TestLogoutKeepsCookieWhenDeletionFails(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)
	created := httptest.NewRecorder()

	if !fixture.service.createSession(t.Context(), created, IdentityInfo{
		Issuer: fixture.issuer, Subject: testSubject,
	}) {
		t.Fatal("could not create session")
	}

	cookie := created.Result().Cookies()[0]
	exec := func(query string) {
		t.Helper()

		_, err := fixture.service.db.ExecContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
	}
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/logout", nil)
		req.AddCookie(cookie)

		rec := httptest.NewRecorder()
		fixture.service.LogoutHandler().ServeHTTP(rec, req)

		return rec
	}

	exec(`CREATE TRIGGER keep_sessions BEFORE DELETE ON sessions
		BEGIN SELECT RAISE(ABORT, 'deletion refused'); END`)

	rec := logout()
	if rec.Code != http.StatusInternalServerError || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("failed logout = %d, cookies %v, want 500 and none",
			rec.Code, rec.Result().Cookies())
	}

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	err := json.Unmarshal(rec.Body.Bytes(), &body)
	if err != nil || body.Error.Code != "internal" || body.Error.Message == "" ||
		rec.Header().Get("Content-Type") != "application/json" ||
		strings.Contains(rec.Body.String(), "refused") {
		t.Fatalf("failed logout body = %s (error %v)", rec.Body.String(), err)
	}

	fixture.session(t, cookie)
	exec("DROP TRIGGER keep_sessions")

	// The retry ends the session; repeating it finds none and still succeeds.
	for _, name := range []string{"retry", "session already gone"} {
		rec = logout()

		cookies := rec.Result().Cookies()
		if rec.Code != http.StatusNoContent || len(cookies) != 1 || cookies[0].MaxAge >= 0 {
			t.Errorf("%s: status = %d, cookies %v, want 204 and a cleared cookie",
				name, rec.Code, cookies)
		}
	}
}

func TestLogoutWithoutCookie(t *testing.T) {
	t.Parallel()

	fixture := newBearerFixture(t, nil)

	// Without a cookie there is nothing to delete, so a broken database is no error.
	err := fixture.service.db.Close()
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	fixture.service.LogoutHandler().ServeHTTP(rec,
		httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/logout", nil))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout without cookie status = %d, want 204", rec.Code)
	}
}
