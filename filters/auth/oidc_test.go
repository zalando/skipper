package auth

import (
	"cmp"
	"compress/flate"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"text/template"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/net/dnstest"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
	"github.com/zalando/skipper/secrets"
	"github.com/zalando/skipper/secrets/secrettest"
)

type mapSecretsReader map[string][]byte

func (m mapSecretsReader) GetSecret(k string) ([]byte, bool) {
	b, ok := m[k]
	return b, ok
}

func (m mapSecretsReader) Close() {
	_ = m
}

const (
	testRedirectUrl   = "http://redirect-somewhere.com/some-path?arg=param"
	validClient       = "valid-client"
	validCode         = "valid-code"
	validRefreshToken = "valid-refresh-token"
	validAccessToken  = "valid-access-token"
	tokenExp          = 2 * time.Hour

	certPath = "../../skptesting/cert.pem"
	keyPath  = "../../skptesting/key.pem"
)

type insecureCookieJar struct {
	store map[string][]*http.Cookie
}

func newInsecureCookieJar() *insecureCookieJar {
	store := make(map[string][]*http.Cookie)
	return &insecureCookieJar{
		store: store,
	}
}

func (jar *insecureCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	cookieMap := make(map[string]*http.Cookie)
	for _, c := range jar.store[u.Hostname()] {
		cookieMap[c.Name] = c
	}
	for _, c := range cookies {
		if c.MaxAge < 0 {
			// MaxAge < 0 means delete: remove from the map.
			delete(cookieMap, c.Name)
		} else {
			cookieMap[c.Name] = c
		}
	}

	stored := make([]*http.Cookie, 0, len(cookieMap))
	for _, c := range cookieMap {
		stored = append(stored, c)
	}

	jar.store[u.Hostname()] = stored
}
func (jar *insecureCookieJar) Cookies(u *url.URL) []*http.Cookie {
	return jar.store[u.Hostname()]
}

var testOpenIDConfig = `{
"issuer": "https://accounts.google.com",
"authorization_endpoint": "https://accounts.google.com/o/oauth2/v2/auth",
"token_endpoint": "https://oauth2.googleapis.com/token",
"userinfo_endpoint": "https://openidconnect.googleapis.com/v1/userinfo",
"revocation_endpoint": "https://oauth2.googleapis.com/revoke",
"jwks_uri": "https://www.googleapis.com/oauth2/v3/certs",
"response_types_supported": [
"code",
"token",
"id_token",
"code token",
"code id_token",
"token id_token",
"code token id_token",
"none"
],
"subject_types_supported": [
"public"
],
"id_token_signing_alg_values_supported": [
"HS256",
"RS256"
],
"scopes_supported": [
"openid",
"email",
"uid",
"profile"
],
"token_endpoint_auth_methods_supported": [
"client_secret_post",
"client_secret_basic"
],
"claims_supported": [
"aud",
"email",
"email_verified",
"uid",
"exp",
"family_name",
"given_name",
"iat",
"iss",
"locale",
"name",
"picture",
"sub"
],
"code_challenge_methods_supported": [
"plain",
"S256",
"HS256"
]
}`

// returns a localhost instance implementation of an OpenID Connect
// server with configendpoint, tokenendpoint, authenticationserver endpoint, userinfor
// endpoint, jwks endpoint
func createOIDCServer(cb, client, clientsecret string, extraClaims jwt.MapClaims, removeClaims []string) *httptest.Server {
	var oidcServer *httptest.Server
	oidcServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			// dynamic config handling
			// set oidcServer local dynamic listener to us
			st := strings.ReplaceAll(testOpenIDConfig, "https://accounts.google.com", oidcServer.URL)
			st = strings.ReplaceAll(st, "https://oauth2.googleapis.com", oidcServer.URL)
			st = strings.ReplaceAll(st, "https://www.googleapis.com", oidcServer.URL)
			st = strings.ReplaceAll(st, "https://openidconnect.googleapis.com", oidcServer.URL)
			_, _ = w.Write([]byte(st))
		case "/o/oauth2/v2/auth":
			// https://openid.net/specs/openid-connect-core-1_0.html#CodeFlowSteps
			// 3. Authorization Server Authenticates the End-User.
			// 4. Authorization Server obtains End-User Consent/Authorization.
			// 5. Authorization Server sends the End-User back to the Client with an Authorization Code.
			clientID := r.URL.Query().Get("client_id")
			if clientID != validClient {
				w.WriteHeader(401)
				return
			}
			redirectURI := r.URL.Query().Get("redirect_uri")
			if redirectURI == "" {
				w.WriteHeader(401)
				return
			}
			responseType := r.URL.Query().Get("response_type")
			if responseType != "code" {
				w.WriteHeader(500) // not implemented
				return
			}

			scopesString := r.URL.Query().Get("scope")
			scopes := strings.Fields(scopesString)
			supportedScopes := []string{"openid", "sub", "email", "uid", "profile"}
			allScopesSupported := all(scopes, supportedScopes)
			if !allScopesSupported {
				w.WriteHeader(401)
				return
			}

			// endpoint: https://openid.net/specs/openid-connect-core-1_0.html#AuthorizationEndpoint
			// auth based on
			// https://openid.net/specs/openid-connect-core-1_0.html#AuthRequest
			// https://openid.net/specs/openid-connect-core-1_0.html#AuthRequestValidation
			//
			// redirect if we have a callback
			if cb != "" {
				state := r.URL.Query().Get("state")
				u, err := url.Parse(cb + "?state=" + state + "&code=" + validCode)
				if err != nil {
					log.Fatalf("Failed to parse cb: %v", err)
				}

				// response: https://openid.net/specs/openid-connect-core-1_0.html#AuthResponse
				w.Header().Set("Location", u.String())
				w.WriteHeader(302)
			} else {
				// error response https://openid.net/specs/openid-connect-core-1_0.html#AuthError
				w.WriteHeader(401)
			}
		case "/token":
			// exchange https://openid.net/specs/openid-connect-core-1_0.html#TokenEndpoint
			// req validation https://openid.net/specs/openid-connect-core-1_0.html#ImplicitValidation
			// - Authenticate the Client if it was issued Client Credentials or if it uses another Client Authentication method, per Section 9.
			// - Ensure the Authorization Code was issued to the authenticated Client.
			// - Verify that the Authorization Code is valid.
			// - If possible, verify that the Authorization Code has not been previously used.
			// - Ensure that the redirect_uri parameter value is identical to the redirect_uri parameter value that was included in the initial Authorization Request. If the redirect_uri parameter value is not present when there is only one registered redirect_uri value, the Authorization Server MAY return an error (since the Client should have included the parameter) or MAY proceed without an error (since OAuth 2.0 permits the parameter to be omitted in this case).
			// - Verify that the Authorization Code used was issued in response to an OpenID Connect Authentication Request (so that an ID Token will be returned from the Token Endpoint).

			user, password, ok := r.BasicAuth()
			if ok && user == client && password == clientsecret {
				// https://openid.net/specs/openid-connect-core-1_0.html#TokenResponse

				if err := r.ParseForm(); err != nil {
					log.Fatalf("Failed to parse form: %v", err)
				}

				code := r.Form.Get("code")
				if code != validCode {
					w.WriteHeader(401)
					return
				}
				redirectURI := r.Form.Get("redirect_uri")
				if redirectURI != cb {
					w.WriteHeader(401)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Pragma", "no-cache")

				claims := jwt.MapClaims{
					testKey: testValue, // claims to check
					"iss":   oidcServer.URL,
					"sub":   testSub,
					"aud":   validClient,
					"iat":   time.Now().Add(-time.Minute).UTC().Unix(),
					"exp":   time.Now().Add(tokenExp).UTC().Unix(),
					"email": "someone@example.org",
				}
				for k, v := range extraClaims {
					claims[k] = v
				}

				for _, k := range removeClaims {
					delete(claims, k)
				}

				token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)

				privKey, err := os.ReadFile(keyPath)
				if err != nil {
					log.Fatalf("Failed to read priv key: %v", err)
				}

				key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privKey))
				if err != nil {
					log.Fatalf("Failed to parse RSA PEM: %v", err)
				}

				// Sign and get the complete encoded token as a string using the secret
				validIDToken, err := token.SignedString(key)
				if err != nil {
					log.Fatalf("Failed to sign token: %v", err)
				}

				body := fmt.Sprintf(`{"access_token": "%s", "token_type": "Bearer", "refresh_token": "%s", "expires_in": 3600, "id_token": "%s"}`, validAccessToken, validRefreshToken, validIDToken)
				w.Write([]byte(body))
				return

			} else {
				// https://openid.net/specs/openid-connect-core-1_0.html#TokenErrorResponse
				w.WriteHeader(401)
			}
		case "/v1/userinfo":
			token := r.Header.Get(authHeaderName)
			if token == authHeaderPrefix+validAccessToken {
				body := fmt.Sprintf(`{"sub": "%s", "email": "%s", "email_verified": true}`, testSub, fmt.Sprintf("%s@example.org", testUID))
				w.Write([]byte(body))
			} else {
				w.WriteHeader(401)
			}
		case "/revoke":
			log.Fatalln("oidcServer /revoke - not implemented")
		case "/oauth2/v3/certs":
			certPEM, err := os.ReadFile(certPath)
			if err != nil {
				log.Fatalf("Failed to readfile cert: %v", err)
			}
			pemDecodeCert, _ := pem.Decode(certPEM)
			cert, err := x509.ParseCertificate(pemDecodeCert.Bytes)
			if err != nil {
				log.Fatalf("Failed to parse cert: %v", err)
			}

			privPEM, err := os.ReadFile(keyPath)
			if err != nil {
				log.Fatalf("Failed to readfile key: %v", err)
			}
			pemDecodePriv, _ := pem.Decode(privPEM)
			privKey, err := x509.ParsePKCS8PrivateKey(pemDecodePriv.Bytes)
			if err != nil {
				log.Fatalf("Failed to parse PKCS8 privkey: %v", err)
			}
			rsaPrivKey, ok := privKey.(*rsa.PrivateKey)
			if !ok {
				log.Fatal("Failed to convert privkey to rsa.PrivateKey")
			}

			j := jose.JSONWebKeySet{
				Keys: []jose.JSONWebKey{
					{
						Key:          &rsaPrivKey.PublicKey,
						Certificates: []*x509.Certificate{cert},
						KeyID:        "",
						Algorithm:    "RS256",
						Use:          "sig",
					},
				},
			}
			b, err := json.Marshal(j)
			if err != nil {
				log.Fatalf("Failed to marshal to json: %v", err)
			}

			_, err = w.Write(b)
			if err != nil {
				log.Fatalf("Failed to write: %v", err)
			}
		case "/v1.0/users/me/transitiveMemberOf":
			if r.Header.Get(authHeaderName) == authHeaderPrefix+validAccessToken &&
				r.URL.Query().Get("$select") == "onPremisesSamAccountName,id" {
				body, err := json.Marshal(azureGraphGroups{
					OdataNextLink: fmt.Sprintf("http://%s/v1.0/users/paginatedresponse", r.Host),
					Value: []struct {
						OnPremisesSamAccountName string `json:"onPremisesSamAccountName"`
						ID                       string `json:"id"`
					}{
						{OnPremisesSamAccountName: "CD-Administrators", ID: "1"},
						{OnPremisesSamAccountName: "Purchasing-Department", ID: "2"},
					}})
				if err != nil {
					log.Fatalf("Failed to marshal to json: %v", err)
				}
				w.Write(body)
			} else {
				w.WriteHeader(401)
			}
		case "/v1.0/users/paginatedresponse":
			if r.Header.Get(authHeaderName) == authHeaderPrefix+validAccessToken {
				body, err := json.Marshal(azureGraphGroups{
					OdataNextLink: "",
					Value: []struct {
						OnPremisesSamAccountName string `json:"onPremisesSamAccountName"`
						ID                       string `json:"id"`
					}{
						{OnPremisesSamAccountName: "AppX-Test-Users", ID: "3"},
						{OnPremisesSamAccountName: "white space", ID: "4"},
						{ID: "5"}, // null value
					}})
				if err != nil {
					log.Fatalf("Failed to marshal to json: %v", err)
				}
				w.Write(body)
			} else {
				w.WriteHeader(401)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return oidcServer
}

func makeTestingFilter(claims []string) (*tokenOidcFilter, error) {
	r := secrettest.NewTestRegistry()
	encrypter, err := r.GetEncrypter(5*time.Second, "key")
	if err != nil {
		return nil, err
	}

	f := &tokenOidcFilter{
		typ:    checkOIDCAnyClaims,
		claims: claims,
		config: &oauth2.Config{
			ClientID: "test",
			Endpoint: google.Endpoint,
		},
		encrypter: encrypter,
	}
	return f, err
}

func TestEncryptDecryptState(t *testing.T) {
	f, err := makeTestingFilter([]string{})
	assert.NoError(t, err, "could not refresh ciphers")

	nonce, err := f.encrypter.CreateNonce()
	if err != nil {
		t.Errorf("Failed to create nonce: %v", err)
	}

	// enc
	state, err := createState(nonce, testRedirectUrl)
	assert.NoError(t, err, "failed to create state")
	stateEnc, err := f.encrypter.Encrypt(state)
	if err != nil {
		t.Errorf("Failed to encrypt data block: %v", err)
	}
	stateEncHex := fmt.Sprintf("%x", stateEnc)

	// dec
	stateQueryEnc := make([]byte, len(stateEncHex))
	if _, err = fmt.Sscanf(stateEncHex, "%x", &stateQueryEnc); err != nil && err != io.EOF {
		t.Errorf("Failed to read hex string: %v", err)
	}
	stateQueryPlain, err := f.encrypter.Decrypt(stateQueryEnc)
	if err != nil {
		t.Errorf("token from state query is invalid: %v", err)
	}

	// test same
	if len(stateQueryPlain) != len(state) {
		t.Errorf("encoded and decoded states do no match")
	}
	for i, b := range stateQueryPlain {
		if b != state[i] {
			t.Errorf("encoded and decoded states do no match")
			break
		}
	}
	decOauthState, err := extractState(stateQueryPlain)
	if err != nil {
		t.Errorf("failed to recreate state from decrypted byte array.")
	}
	ts := time.Unix(decOauthState.Validity, 0)
	if time.Now().After(ts) {
		t.Errorf("now is after time from state but should be before: %s", ts)
	}

	if decOauthState.RedirectUrl != testRedirectUrl {
		t.Errorf("Decrypted Redirect Url %s does not match input %s", decOauthState.RedirectUrl, testRedirectUrl)
	}
}

func TestOidcValidateAllClaims(t *testing.T) {
	oidcFilter, err := makeTestingFilter([]string{"uid", "email"})
	assert.NoError(t, err, "error creating test filter")
	assert.True(t, oidcFilter.validateAllClaims(
		map[string]any{"uid": "test", "email": "test@example.org"}),
		"claims should be valid but filter returned false.")
	assert.False(t, oidcFilter.validateAllClaims(
		map[string]any{}), "claims are invalid but filter returned true.")
	assert.False(t, oidcFilter.validateAllClaims(
		map[string]any{"uid": "test"}),
		"claims are not enough but filter returned true.")
	assert.False(t, oidcFilter.validateAllClaims(
		map[string]any{}),
		"no claims but filter returned true.")
}

func TestOidcValidateAnyClaims(t *testing.T) {
	oidcFilter, err := makeTestingFilter([]string{"uid", "test", "email"})
	assert.NoError(t, err, "error creating test filter")
	assert.True(t, oidcFilter.validateAnyClaims(
		map[string]any{"uid": "test", "email": "test@example.org"}),
		"claims should be valid but filter returned false.")
	assert.False(t, oidcFilter.validateAnyClaims(
		map[string]any{}), "claims are invalid but filter returned true.")
	assert.True(t, oidcFilter.validateAnyClaims(
		map[string]any{"foo": "test", "email": "test@example.org"}),
		"claims are valid but filter returned false.")
	assert.True(t, oidcFilter.validateAnyClaims(
		map[string]any{"uid": "test", "email": "test@example.org", "hd": "something.com", "empty": ""}),
		"claims are valid but filter returned false.")
}

func TestOidcValidateIssuerAudience(t *testing.T) {
	f := &tokenOidcFilter{
		issuer: "https://idp.example.org",
		config: &oauth2.Config{ClientID: "client-a"},
	}

	for _, tc := range []struct {
		name   string
		claims map[string]any
		want   bool
	}{
		{"matching string audience", map[string]any{"iss": "https://idp.example.org", "aud": "client-a"}, true},
		{"matching audience in list", map[string]any{"iss": "https://idp.example.org", "aud": []any{"client-b", "client-a"}}, true},
		{"other issuer", map[string]any{"iss": "https://other.example.org", "aud": "client-a"}, false},
		{"other audience", map[string]any{"iss": "https://idp.example.org", "aud": "client-b"}, false},
		{"other audience list", map[string]any{"iss": "https://idp.example.org", "aud": []any{"client-b", 1.0}}, false},
		{"missing issuer", map[string]any{"aud": "client-a"}, false},
		{"missing audience", map[string]any{"iss": "https://idp.example.org"}, false},
		{"no claims", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, f.validateIssuerAudience(tc.claims))
		})
	}
}

func TestExtractDomainFromHost(t *testing.T) {

	for _, ht := range []struct {
		given               string
		expected            string
		domainLevelToRemove int
	}{
		{"localhost", "localhost", 1},
		{"localhost.localdomain", "localhost.localdomain", 1},
		{"www.example.local", "example.local", 1},
		{"one.two.three.www.example.local", "two.three.www.example.local", 1},
		{"localhost:9990", "localhost", 1},
		{"www.example.local:9990", "example.local", 1},
		{"127.0.0.1:9090", "127.0.0.1", 1},
		{"www.example.com", "www.example.com", 0},
		{"example.com", "example.com", 1},
		{"test.app.example.com", "example.com", 2},
		{"test.example.com", "test.example.com", 2},
	} {
		t.Run(fmt.Sprintf("test:%s", ht.given), func(t *testing.T) {
			got := extractDomainFromHost(ht.given, ht.domainLevelToRemove)
			assert.Equal(t, ht.expected, got)
		})
	}
}

func TestNewOidc(t *testing.T) {
	reg := secrets.NewRegistry()
	for _, tt := range []struct {
		name    string
		args    string
		f       func(string, secrets.EncrypterCreator, OidcOptions) filters.Spec
		options OidcOptions
		want    *tokenOidcSpec
	}{
		{
			name:    "test UserInfo",
			args:    "/foo",
			f:       NewOAuthOidcUserInfosWithOptions,
			options: OidcOptions{},
			want:    &tokenOidcSpec{typ: checkOIDCUserInfo, SecretsFile: "/foo", secretsRegistry: reg},
		},
		{
			name:    "test AnyClaims",
			args:    "/foo",
			f:       NewOAuthOidcAnyClaimsWithOptions,
			options: OidcOptions{},
			want:    &tokenOidcSpec{typ: checkOIDCAnyClaims, SecretsFile: "/foo", secretsRegistry: reg},
		},
		{
			name:    "test AllClaims",
			args:    "/foo",
			f:       NewOAuthOidcAllClaimsWithOptions,
			options: OidcOptions{},
			want:    &tokenOidcSpec{typ: checkOIDCAllClaims, SecretsFile: "/foo", secretsRegistry: reg},
		},
		{
			name: "test UserInfo with options",
			args: "/foo",
			f:    NewOAuthOidcUserInfosWithOptions,
			options: OidcOptions{
				CookieValidity: 6 * time.Hour,
			},
			want: &tokenOidcSpec{typ: checkOIDCUserInfo, SecretsFile: "/foo", secretsRegistry: reg, options: OidcOptions{CookieValidity: 6 * time.Hour}},
		},
		{
			name: "test AnyClaims with options",
			args: "/foo",
			f:    NewOAuthOidcAnyClaimsWithOptions,
			options: OidcOptions{
				CookieValidity: 6 * time.Hour,
			},
			want: &tokenOidcSpec{typ: checkOIDCAnyClaims, SecretsFile: "/foo", secretsRegistry: reg, options: OidcOptions{CookieValidity: 6 * time.Hour}},
		},
		{
			name: "test AllClaims with options",
			args: "/foo",
			f:    NewOAuthOidcAllClaimsWithOptions,
			options: OidcOptions{
				CookieValidity: 6 * time.Hour,
			},
			want: &tokenOidcSpec{typ: checkOIDCAllClaims, SecretsFile: "/foo", secretsRegistry: reg, options: OidcOptions{CookieValidity: 6 * time.Hour}},
		},
		{
			name:    "test AnyClaimsDropRegexp",
			args:    "/foo",
			f:       NewOAuthOidcAnyClaimsDropRegexpWithOptions,
			options: OidcOptions{},
			want:    &tokenOidcSpec{typ: checkOIDCAnyClaimsDropRegexp, SecretsFile: "/foo", secretsRegistry: reg},
		},
		{
			name: "test AnyClaimsDropRegexp with options",
			args: "/foo",
			f:    NewOAuthOidcAnyClaimsDropRegexpWithOptions,
			options: OidcOptions{
				CookieValidity: 6 * time.Hour,
			},
			want: &tokenOidcSpec{typ: checkOIDCAnyClaimsDropRegexp, SecretsFile: "/foo", secretsRegistry: reg, options: OidcOptions{CookieValidity: 6 * time.Hour}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f(tt.args, reg, tt.options); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Failed to create object: Want %v, got %v", tt.want, got)
			}
		})
	}

}

func TestCreateFilterOIDC(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	for _, tt := range []struct {
		name    string
		args    []any
		wantErr bool
	}{
		{
			name:    "test no args",
			args:    nil,
			wantErr: true,
		},
		{
			name:    "test wrong number of args",
			args:    []any{"s"},
			wantErr: true,
		},
		{
			name:    "test wrong number of args",
			args:    []any{"s", "d"},
			wantErr: true,
		},
		{
			name:    "test wrong number of args",
			args:    []any{"s", "d", "a"},
			wantErr: true,
		},
		{
			name:    "test wrong args",
			args:    []any{"s", "d", "a", "f"},
			wantErr: true,
		},
		{
			name: "test minimal args",
			args: []any{
				oidcServer.URL,               // provider/issuer
				"",                           // client ID
				"",                           // client secret
				oidcServer.URL + "/redirect", // redirect URL
				"",                           // scopes
				"",                           // claims
			},
			wantErr: false,
		},
		{
			name: "wrong provider",
			args: []any{
				"invalid url",                  // provider/issuer
				"",                             // client ID
				"",                             // client secret
				"http://skipper.test/redirect", // redirect URL
				"",                             // scopes
				"",                             // claims
			},
			wantErr: true,
		},
		{
			name: "invalid auth code option",
			args: []any{
				oidcServer.URL,               // provider/issuer
				"",                           // client ID
				"",                           // client secret
				oidcServer.URL + "/redirect", // redirect URL
				"",                           // scopes
				"",                           // claims
				"foo",                        // auth code options
			},
			wantErr: true,
		},
		{
			name: "unparsable value of subdomainsToRemove",
			args: []any{
				oidcServer.URL,               // provider/issuer
				"",                           // client ID
				"",                           // client secret
				oidcServer.URL + "/redirect", // redirect URL
				"",                           // scopes
				"",                           // claims
				"",                           // auth code options
				"",                           // upstream headers
				"sdsd",                       // subdomains to remove
			},
			wantErr: true,
		},
		{
			name: "negative value of subdomainsToRemove",
			args: []any{
				oidcServer.URL,               // provider/issuer
				"",                           // client ID
				"",                           // client secret
				oidcServer.URL + "/redirect", // redirect URL
				"",                           // scopes
				"",                           // claims
				"",                           // auth code options
				"",                           // upstream headers
				"-1",                         // subdomains to remove
			},
			wantErr: true,
		},
		{
			name: "missing claims result in error",
			args: []any{
				oidcServer.URL, // provider/issuer
				"cliendId",
				"clientSecret",
				oidcServer.URL + "/redirect", // redirect URL
				"email name",
			},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := &tokenOidcSpec{
				typ:             checkOIDCAllClaims,
				SecretsFile:     "/foo",
				secretsRegistry: secrettest.NewTestRegistry(),
			}

			got, err := spec.CreateFilter(tt.args)
			if tt.wantErr && err == nil {
				t.Errorf("Failed to get error but wanted, got: %v", got)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("Failed to get no error: %v", err)
			}

			if got == nil && !tt.wantErr {
				t.Errorf("Failed to create filter: got %v", got)
			}
		})
	}
}

func TestOidcAnyClaimsDropRegexpName(t *testing.T) {
	spec := NewOAuthOidcAnyClaimsDropRegexpWithOptions("/foo", secrettest.NewTestRegistry(), OidcOptions{})
	if spec.Name() != filters.OAuthOidcAnyClaimsDropRegexpName {
		t.Errorf("Name() = %q, want %q", spec.Name(), filters.OAuthOidcAnyClaimsDropRegexpName)
	}
}

func TestOidcAnyClaimsDropRegexpCookieName(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	createFilter := func(t *testing.T, typ roleCheckType, args []any) *tokenOidcFilter {
		t.Helper()
		spec := &tokenOidcSpec{
			typ:             typ,
			SecretsFile:     "/foo",
			secretsRegistry: secrettest.NewTestRegistry(),
		}
		f, err := spec.CreateFilter(args)
		if err != nil {
			t.Fatalf("CreateFilter failed: %v", err)
		}
		return f.(*tokenOidcFilter)
	}

	baseArgs := func(claimName, expr string) []any {
		return []any{
			oidcServer.URL,               // provider
			"valid-client",               // client ID
			"mysec",                      // client secret
			oidcServer.URL + "/redirect", // callback URL
			"uid",                        // scopes
			"groups",                     // claims
			"",                           // auth code options
			"",                           // upstream headers
			"",                           // subdomains to remove
			"",                           // cookie name (empty = auto)
			claimName,                    // drop claim name
			expr,                         // drop claim regexp
		}
	}

	t.Run("different regexp produces different cookie name", func(t *testing.T) {
		f1 := createFilter(t, checkOIDCAnyClaimsDropRegexp, baseArgs("groups", "^LEGACY-"))
		f2 := createFilter(t, checkOIDCAnyClaimsDropRegexp, baseArgs("groups", "^OTHER-"))
		if f1.cookiename == f2.cookiename {
			t.Errorf("expected different cookie names for different regexps, both got %q", f1.cookiename)
		}
	})

	t.Run("different claim name produces different cookie name", func(t *testing.T) {
		f1 := createFilter(t, checkOIDCAnyClaimsDropRegexp, baseArgs("groups", "^LEGACY-"))
		f2 := createFilter(t, checkOIDCAnyClaimsDropRegexp, baseArgs("roles", "^LEGACY-"))
		if f1.cookiename == f2.cookiename {
			t.Errorf("expected different cookie names for different claim names, both got %q", f1.cookiename)
		}
	})

	t.Run("drop-regexp variant differs from plain oauthOidcAnyClaims", func(t *testing.T) {
		plainArgs := []any{
			oidcServer.URL,               // provider
			"valid-client",               // client ID
			"mysec",                      // client secret
			oidcServer.URL + "/redirect", // callback URL
			"uid",                        // scopes
			"groups",                     // claims
			"",                           // auth code options
			"",                           // upstream headers
			"",                           // subdomains to remove
			"",                           // cookie name
		}
		plainFilter := createFilter(t, checkOIDCAnyClaims, plainArgs)
		dropFilter := createFilter(t, checkOIDCAnyClaimsDropRegexp, baseArgs("groups", "^LEGACY-"))
		if plainFilter.cookiename == dropFilter.cookiename {
			t.Errorf("plain and drop-regexp filters must have different cookie names, both got %q", plainFilter.cookiename)
		}
	})

	t.Run("explicit cookie name ignores pruning arguments", func(t *testing.T) {
		args1 := []any{
			oidcServer.URL,               // provider
			"valid-client",               // client ID
			"mysec",                      // client secret
			oidcServer.URL + "/redirect", // callback URL
			"uid",                        // scopes
			"groups",                     // claims
			"",                           // auth code options
			"",                           // upstream headers
			"",                           // subdomains to remove
			"my-custom-cookie",           // explicit cookie name
			"groups",                     // drop claim name
			"^LEGACY-",                   // drop claim regexp
		}
		args2 := []any{
			oidcServer.URL,               // provider
			"valid-client",               // client ID
			"mysec",                      // client secret
			oidcServer.URL + "/redirect", // callback URL
			"uid",                        // scopes
			"groups",                     // claims
			"",                           // auth code options
			"",                           // upstream headers
			"",                           // subdomains to remove
			"my-custom-cookie",           // same explicit cookie name
			"roles",                      // different claim name
			"^OTHER-",                    // different regexp
		}
		f1 := createFilter(t, checkOIDCAnyClaimsDropRegexp, args1)
		f2 := createFilter(t, checkOIDCAnyClaimsDropRegexp, args2)
		if f1.cookiename != "my-custom-cookie" {
			t.Errorf("expected explicit cookie name %q, got %q", "my-custom-cookie", f1.cookiename)
		}
		if f1.cookiename != f2.cookiename {
			t.Errorf("explicit cookie name should be identical regardless of pruning args: %q vs %q", f1.cookiename, f2.cookiename)
		}
	})
}

func TestCreateFilterOIDCAnyClaimsDropRegexp(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	for _, tt := range []struct {
		name    string
		args    []any
		wantErr bool
	}{
		{
			name: "valid 12 args",
			args: []any{
				oidcServer.URL,               // provider/issuer
				"",                           // client ID
				"",                           // client secret
				oidcServer.URL + "/redirect", // redirect URL
				"",                           // scopes
				"",                           // claims
				"",                           // auth code options
				"",                           // upstream headers
				"",                           // subdomains to remove
				"",                           // cookie name
				"groups",                     // claim name
				"^LEGACY-",                   // regexp
			},
			wantErr: false,
		},
		{
			name: "missing claim and expression (10 args)",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
			},
			wantErr: true,
		},
		{
			name: "missing expression only (11 args)",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				"groups",
			},
			wantErr: true,
		},
		{
			name: "too many arguments (13 args)",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				"groups",
				"^LEGACY-",
				"extra",
			},
			wantErr: true,
		},
		{
			name: "empty claim name",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				"", // empty claim
				"^LEGACY-",
			},
			wantErr: true,
		},
		{
			name: "empty expression",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				"groups",
				"", // empty regexp
			},
			wantErr: true,
		},
		{
			name: "invalid expression",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				"groups",
				"[invalid", // bad regexp
			},
			wantErr: true,
		},
		{
			name: "non-string claim argument",
			args: []any{
				oidcServer.URL,
				"",
				"",
				oidcServer.URL + "/redirect",
				"",
				"",
				"",
				"",
				"",
				"",
				42, // non-string
				"^LEGACY-",
			},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := &tokenOidcSpec{
				typ:             checkOIDCAnyClaimsDropRegexp,
				SecretsFile:     "/foo",
				secretsRegistry: secrettest.NewTestRegistry(),
			}

			got, err := spec.CreateFilter(tt.args)
			if tt.wantErr && err == nil {
				t.Errorf("expected error but got filter: %v", got)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if !tt.wantErr && got != nil {
				f := got.(*tokenOidcFilter)
				if f.dropClaimName != "groups" {
					t.Errorf("dropClaimName = %q, want %q", f.dropClaimName, "groups")
				}
				if f.dropClaimValueRegexp == nil {
					t.Error("dropClaimValueRegexp is nil, want compiled regexp")
				}
			}
		})
	}
}

func TestDropClaimValues(t *testing.T) {
	for _, tt := range []struct {
		name      string
		claims    map[string]any
		claimName string
		regexp    string
		want      map[string]any
	}{
		{
			name:      "claim absent",
			claims:    map[string]any{"sub": "user"},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"sub": "user"},
		},
		{
			name:      "claim is not an array",
			claims:    map[string]any{"groups": "scalar-value"},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": "scalar-value"},
		},
		{
			name:      "no values match",
			claims:    map[string]any{"groups": []any{"Admin", "Users"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{"Admin", "Users"}},
		},
		{
			name:      "one value matches",
			claims:    map[string]any{"groups": []any{"Admin", "LEGACY-Support", "Users"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{"Admin", "Users"}},
		},
		{
			name:      "multiple values match",
			claims:    map[string]any{"groups": []any{"LEGACY-A", "Admin", "LEGACY-B", "Users"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{"Admin", "Users"}},
		},
		{
			name:      "every value matches preserves empty array",
			claims:    map[string]any{"groups": []any{"LEGACY-A", "LEGACY-B"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{}},
		},
		{
			name:      "non-string array values retained",
			claims:    map[string]any{"groups": []any{"LEGACY-A", 42, true, "Admin"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{42, true, "Admin"}},
		},
		{
			name:      "input order preserved",
			claims:    map[string]any{"groups": []any{"Z-Keep", "LEGACY-Drop", "A-Keep", "M-Keep"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{"Z-Keep", "A-Keep", "M-Keep"}},
		},
		{
			name:      "unanchored match",
			claims:    map[string]any{"groups": []any{"foo-LEGACY-bar", "Admin"}},
			claimName: "groups",
			regexp:    "LEGACY",
			want:      map[string]any{"groups": []any{"Admin"}},
		},
		{
			name:      "anchored match respects boundaries",
			claims:    map[string]any{"groups": []any{"LEGACY-A", "not-LEGACY-B", "Admin"}},
			claimName: "groups",
			regexp:    "^LEGACY-",
			want:      map[string]any{"groups": []any{"not-LEGACY-B", "Admin"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			re := regexp.MustCompile(tt.regexp)
			f := &tokenOidcFilter{
				dropClaimName:        tt.claimName,
				dropClaimValueRegexp: re,
			}
			f.dropMatchingClaimValues(tt.claims)
			if !reflect.DeepEqual(tt.claims, tt.want) {
				t.Errorf("got %v, want %v", tt.claims, tt.want)
			}
		})
	}
}

func TestCreateFilterOIDCWithSecretRefCredentials(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	secretsRegistry := secrettest.NewTestRegistry()
	sr := mapSecretsReader{
		"/oidc/client-id":     []byte("valid-client"),
		"/oidc/client-secret": []byte("mysec"),
	}

	spec := NewOAuthOidcAnyClaimsWithOptions("/foo", secretsRegistry, OidcOptions{SecretsReader: sr}).(*tokenOidcSpec)

	args := []any{
		oidcServer.URL,
		"secretRef:/oidc/client-id",
		"secretRef:/oidc/client-secret",
		oidcServer.URL + "/redirect",
		"",
		"",
	}

	f, err := spec.CreateFilter(args)
	assert.NoError(t, err)
	assert.NotNil(t, f)
}

func TestOIDCSecretRefClientSecretIsReloaded(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	sr := mapSecretsReader{
		"/oidc/client-id":     []byte("valid-client"),
		"/oidc/client-secret": []byte("v1"),
	}

	spec := NewOAuthOidcAnyClaimsWithOptions("/foo", secrettest.NewTestRegistry(), OidcOptions{SecretsReader: sr}).(*tokenOidcSpec)

	f, err := spec.CreateFilter([]any{
		oidcServer.URL,
		"secretRef:/oidc/client-id",
		"secretRef:/oidc/client-secret",
		oidcServer.URL + "/redirect",
		"",
		"",
	})
	require.NoError(t, err)

	filter := f.(*tokenOidcFilter)
	assert.Equal(t, "v1", filter.oauth2Config().ClientSecret)

	sr["/oidc/client-secret"] = []byte("v2")
	assert.Equal(t, "v2", filter.oauth2Config().ClientSecret)
	assert.Equal(t, "v1", filter.config.ClientSecret)

	delete(sr, "/oidc/client-secret")
	assert.Equal(t, "v1", filter.oauth2Config().ClientSecret)
}

func TestOIDCLiteralClientSecretIsNotReloaded(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	spec := NewOAuthOidcAnyClaimsWithOptions("/foo", secrettest.NewTestRegistry(), OidcOptions{SecretsReader: mapSecretsReader{}}).(*tokenOidcSpec)

	f, err := spec.CreateFilter([]any{oidcServer.URL, "valid-client", "static", oidcServer.URL + "/redirect", "", ""})
	require.NoError(t, err)

	filter := f.(*tokenOidcFilter)
	assert.Same(t, filter.config, filter.oauth2Config())
}

func TestCreateFilterOIDCWithSecretRefMissingSecretFails(t *testing.T) {
	oidcServer := createOIDCServer("", "", "", nil, nil)
	defer oidcServer.Close()

	secretsRegistry := secrettest.NewTestRegistry()
	sr := mapSecretsReader{
		"/oidc/client-id": []byte("valid-client"),
		// client-secret missing
	}

	spec := NewOAuthOidcAnyClaimsWithOptions("/foo", secretsRegistry, OidcOptions{SecretsReader: sr}).(*tokenOidcSpec)

	args := []any{
		oidcServer.URL,
		"secretRef:/oidc/client-id",
		"secretRef:/oidc/client-secret",
		oidcServer.URL + "/redirect",
		"",
		"",
	}

	f, err := spec.CreateFilter(args)
	assert.Error(t, err)
	assert.Nil(t, f)
}

func TestOIDCSetup(t *testing.T) {
	resolver := dnstest.LoopbackResolver(t, "skipper.test", "foo.skipper.test", "bar.foo.skipper.test")
	tr := &http.Transport{
		DialContext: (&net.Dialer{Resolver: resolver}).DialContext,
	}
	t.Cleanup(tr.CloseIdleConnections)

	setHostname := func(u *url.URL, name string) {
		if name != "" {
			u.Host = net.JoinHostPort(name, u.Port())
		}
	}

	for _, tc := range []struct {
		msg                string
		hostname           string
		filter             string
		queries            []string
		cookies            []*http.Cookie
		expected           int
		expectRequest      string
		expectNoCookies    bool
		expectCookieDomain string
		filterCookies      []string
		extraClaims        jwt.MapClaims
		expectCookieName   string
		reqHeaders         map[string]string
		expectNoRequest    string
	}{{
		msg:             "wrong provider",
		filter:          `oauthOidcAnyClaims("no url", "", "", "{{ .RedirectURL }}", "", "")`,
		expected:        404, // fails to create filter and route due to invalid provider
		expectNoCookies: true,
	}, {
		msg:      "has authType, checkOIDCAnyClaims without claims",
		filter:   `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "")`,
		expected: 200,
	}, {
		msg:      "has authType, userinfo valid without claims requested",
		filter:   `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		expected: 200,
	}, {
		msg:      "has authType, userinfo valid with claims requested",
		filter:   `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "uid")`,
		expected: 200,
	}, {
		msg:      "has authType, userinfo with invalid claims requested",
		filter:   `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "uid invalid")`,
		expected: 401,
	}, {
		msg:      "has authType, userinfo with not existed claims requested",
		filter:   `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "does-not-exist")`,
		expected: 401,
	}, {
		msg:      "has authType, any claims 1 valid",
		filter:   `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "uid")`,
		expected: 200,
	}, {
		msg:      "has authType, any claims valid and invalid",
		filter:   `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "uid invalid")`,
		expected: 200,
	}, {
		msg:      "has authType, any claims invalid",
		filter:   `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "invalid")`,
		expected: 401,
	}, {
		msg:      "has authType, all claims valid",
		filter:   `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid")`,
		expected: 200,
	}, {
		msg:             "has authType, all claims: valid claims and invalid scope",
		filter:          `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "invalid", "uid")`,
		expected:        401,
		expectNoCookies: true, // 401 returned by OIDC server due to invalid scope before callback
	}, {
		msg:      "has authType, all claims valid and invalid",
		filter:   `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "uid invalid")`,
		expected: 401,
	}, {
		msg:      "has authType, all claims invalid",
		filter:   `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "invalid")`,
		expected: 401,
	}, {
		msg: "custom upstream headers",
		filter: `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid", "",
			"x-auth-email:claims.email x-auth-something:claims.sub x-auth-groups:claims.groups.#[%\"*-Users\"]"
		)`,
		extraClaims:   jwt.MapClaims{"groups": []string{"CD-Administrators", "Purchasing-Department", "AppX-Test-Users", "white space"}},
		expected:      200,
		expectRequest: "X-Auth-Email: someone@example.org\r\nX-Auth-Groups: AppX-Test-Users\r\nX-Auth-Something: somesub",
	}, {
		msg: "forged upstream identity header is stripped when claim is missing",
		// Maps X-Auth-User to a claim that does not exist, so setHeaders takes the
		// !match.Exists() miss path. Authorization still succeeds via "sub uid".
		filter: `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid", "",
			"x-auth-user:claims.does-not-exist")`,
		reqHeaders:      map[string]string{"X-Auth-User": "attacker"},
		expected:        200,
		expectNoRequest: "attacker",
	}, {
		msg: "distributed Azure claims looked up in Microsoft Graph ",
		filter: `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid", "",
		"x-auth-email:claims.email x-auth-something:claims.sub x-auth-groups:claims.groups.#[%\"*-Users\"]")`,
		extraClaims: jwt.MapClaims{
			"oid":            "me",
			"_claim_names":   map[string]string{"groups": "src1"},
			"_claim_sources": map[string]map[string]string{"src1": {"endpoint": "http://graph.windows.net/distributedClaims/getMemberObjects"}},
		},
		expected:      200,
		expectRequest: "X-Auth-Email: someone@example.org\r\nX-Auth-Groups: AppX-Test-Users\r\nX-Auth-Something: somesub\r\n\r\n",
	}, {
		msg: "distributed Azure claims with pagination resolved",
		filter: `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid", "",
		"x-auth-groups:claims.groups")`,
		extraClaims: jwt.MapClaims{
			"oid":            "me",
			"_claim_names":   map[string]string{"groups": "src1"},
			"_claim_sources": map[string]map[string]string{"src1": {"endpoint": "http://graph.windows.net/distributedClaims/getMemberObjects"}},
		},
		expected:      200,
		expectRequest: "X-Auth-Groups: [\"CD-Administrators\",\"Purchasing-Department\",\"AppX-Test-Users\",\"white space\"]\r\n\r\n",
	}, {
		msg: "distributed claims on unsupported IdP no groups claim returned",
		filter: `oauthOidcAllClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "sub uid", "",
	"x-auth-email:claims.email x-auth-something:claims.sub x-auth-groups:claims.groups.#[%\"*-Users\"]")`,
		extraClaims: jwt.MapClaims{
			"oid":            "me",
			"_claim_names":   map[string]string{"groups": "src1"},
			"_claim_sources": map[string]map[string]string{"src1": {"endpoint": "http://unknown.com/someendpoint"}},
		},
		expected:        401,
		expectNoCookies: true,
	}, {
		msg:      "auth code with a placeholder and a regular option",
		filter:   `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "", "foo=skipper-request-query bar=baz")`,
		queries:  []string{"foo=bar"},
		expected: 200,
	}, {
		msg:                "cookie domain for skipper.test",
		hostname:           "skipper.test",
		filter:             `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		expected:           200,
		expectCookieDomain: "skipper.test",
	}, {
		msg:                "cookie domain for foo.skipper.test",
		hostname:           "foo.skipper.test",
		filter:             `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		expected:           200,
		expectCookieDomain: "skipper.test",
	}, {
		msg:                "cookie domain for bar.foo.skipper.test",
		hostname:           "bar.foo.skipper.test",
		filter:             `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		expected:           200,
		expectCookieDomain: "foo.skipper.test",
	}, {
		msg:                "do not remove any subdomain",
		hostname:           "foo.skipper.test",
		filter:             `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "", "", "", "0")`,
		expected:           200,
		expectCookieDomain: "foo.skipper.test",
	}, {
		msg:                "do not remove subdomains if fewer than 2 levels remain",
		hostname:           "bar.foo.skipper.test",
		filter:             `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "", "", "", "3")`,
		expected:           200,
		expectCookieDomain: "bar.foo.skipper.test",
	}, {
		msg:                "remove unverified cookies",
		hostname:           "bar.foo.skipper.test",
		filter:             `oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid email", "", "", "", "3")`,
		expected:           200,
		expectCookieDomain: "bar.foo.skipper.test",
		filterCookies:      []string{"badheader", "malformed"},
	}, {
		msg:              "custom cookie name",
		filter:           `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "", "", "", "", "custom-cookie")`,
		expected:         200,
		expectCookieName: "custom-cookie",
	}, {
		msg:              "default cookie name when not specified",
		filter:           `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		expected:         200,
		expectCookieName: "skipperOauthOidc",
	}, {
		msg:                "cookies should be forwarded",
		hostname:           "skipper.test",
		filter:             `oauthOidcUserInfo("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		cookies:            []*http.Cookie{{Name: "please-forward", Value: "me", Domain: "skipper.test", MaxAge: 7200}},
		expected:           200,
		expectRequest:      "please-forward=me",
		expectCookieDomain: "skipper.test",
	}, {
		msg:           "drop regexp prunes direct groups claim",
		filter:        `oauthOidcAnyClaimsDropRegexp("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "groups", "", "x-auth-groups:claims.groups", "", "", "groups", "^LEGACY-")`,
		extraClaims:   jwt.MapClaims{"groups": []string{"LEGACY-Support", "Admin", "LEGACY-Old", "Users"}},
		expected:      200,
		expectRequest: "X-Auth-Groups: [\"Admin\",\"Users\"]",
	}, {
		msg:    "drop regexp prunes distributed Azure groups",
		filter: `oauthOidcAnyClaimsDropRegexp("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "groups", "", "x-auth-groups:claims.groups", "", "", "groups", "Purchasing")`,
		extraClaims: jwt.MapClaims{
			"oid":            "me",
			"_claim_names":   map[string]string{"groups": "src1"},
			"_claim_sources": map[string]map[string]string{"src1": {"endpoint": "http://graph.windows.net/distributedClaims/getMemberObjects"}},
		},
		expected:      200,
		expectRequest: "X-Auth-Groups: [\"CD-Administrators\",\"AppX-Test-Users\",\"white space\"]",
	}, {
		msg:           "drop regexp removing all values preserves authorization",
		filter:        `oauthOidcAnyClaimsDropRegexp("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "uid", "groups", "", "x-auth-groups:claims.groups", "", "", "groups", ".*")`,
		extraClaims:   jwt.MapClaims{"groups": []string{"Admin", "Users"}},
		expected:      200,
		expectRequest: "X-Auth-Groups: []",
	}} {
		t.Run(tc.msg, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestDump, _ := httputil.DumpRequest(r, false)
				assert.Contains(t, string(requestDump), tc.expectRequest, "expected request not fulfilled")
				if tc.expectNoRequest != "" {
					assert.NotContains(t, string(requestDump), tc.expectNoRequest,
						"forged inbound identity header must be stripped before reaching the backend")
				}
				assert.NotContains(t, string(requestDump), cmp.Or(tc.expectCookieName, oauthOidcCookieName), "oidc cookie should be dropped")
				w.Write([]byte("OK"))
			}))
			defer backend.Close()
			t.Logf("backend URL: %s", backend.URL)

			fd, err := os.CreateTemp("", "testSecrets")
			if err != nil {
				t.Fatal(err)
			}
			secretsFile := fd.Name()
			defer func() { os.Remove(secretsFile) }()

			secretsRegistry := secrettest.NewTestRegistry()

			fr := make(filters.Registry)
			fr.Register(NewOAuthOidcUserInfosWithOptions(secretsFile, secretsRegistry, OidcOptions{}))
			fr.Register(NewOAuthOidcAnyClaimsWithOptions(secretsFile, secretsRegistry, OidcOptions{}))
			fr.Register(NewOAuthOidcAnyClaimsDropRegexpWithOptions(secretsFile, secretsRegistry, OidcOptions{}))
			fr.Register(NewOAuthOidcAllClaimsWithOptions(secretsFile, secretsRegistry, OidcOptions{}))

			dc := testdataclient.New(nil)
			defer dc.Close()

			proxy := proxytest.WithRoutingOptions(fr, routing.Options{
				DataClients: []routing.DataClient{dc},
			})
			defer proxy.Close()

			reqURL, _ := url.Parse(proxy.URL)
			setHostname(reqURL, tc.hostname)

			redirectURL, _ := url.Parse(proxy.URL)
			setHostname(redirectURL, tc.hostname)
			redirectURL.Path = "/redirect"

			t.Logf("redirect URL: %s", redirectURL.String())

			oidcServer := createOIDCServer(redirectURL.String(), "valid-client", "mysec", tc.extraClaims, nil)
			defer oidcServer.Close()
			t.Logf("oidc server URL: %s", oidcServer.URL)

			oidcsrv, err := url.Parse(oidcServer.URL)
			assert.NoError(t, err)
			microsoftGraphHost = oidcsrv.Host

			if tc.queries != nil {
				q := reqURL.Query()
				for _, rq := range tc.queries {
					k, v, _ := strings.Cut(rq, "=")
					q.Add(k, v)
				}
				reqURL.RawQuery = q.Encode()
			}

			filters, err := parseFilter(tc.filter, oidcServer.URL, redirectURL.String())
			if err != nil {
				t.Fatal(err)
			}
			r := &eskip.Route{
				Filters: filters,
				Backend: backend.URL,
			}

			proxy.Log.Reset()
			dc.Update([]*eskip.Route{r}, nil)
			if err = proxy.Log.WaitFor("route settings applied", 10*time.Second); err != nil {
				t.Fatalf("Failed to get update: %v", err)
			}

			// do request through proxy
			req, err := http.NewRequest("GET", reqURL.String(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			req.Header.Set(authHeaderName, authHeaderPrefix+testToken)

			for k, v := range tc.reqHeaders {
				req.Header.Set(k, v)
			}

			for _, v := range tc.filterCookies {
				req.Header.Set("Set-Cookie", v)
			}

			// client with cookie handling to support 127.0.0.1 with ports
			client := http.Client{
				Timeout:   1 * time.Second,
				Jar:       newInsecureCookieJar(),
				Transport: tr,
			}
			client.Jar.SetCookies(reqURL, tc.cookies)

			// trigger OpenID Connect Authorization Code Flow
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("req: %+v: %v", req, err)
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.expected {
				t.Logf("response: %+v", resp)
				t.Errorf("auth filter failed got=%d, expected=%d, route=%s", resp.StatusCode, tc.expected, r)
				b, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatalf("Failed to read response body: %v", err)
				}
				t.Logf("Got body: %s", string(b))
			}

			allCookies := client.Jar.Cookies(reqURL)
			// Filter out CSRF helper cookies (-state, -verifier) when checking for session cookies.
			var cookies []*http.Cookie
			for _, c := range allCookies {
				if !strings.HasSuffix(c.Name, "-state") && !strings.HasSuffix(c.Name, "-verifier") {
					cookies = append(cookies, c)
				}
			}
			if tc.expectNoCookies {
				assert.Empty(t, cookies)
			} else {
				assert.NotEmpty(t, cookies)
				for _, c := range cookies {
					if tc.expectCookieDomain != "" {
						assert.Equal(t, tc.expectCookieDomain, c.Domain)
					}
					// make sure cookies have correct maxAge according to exp claim
					left, right := tokenExp-time.Minute, tokenExp
					maxAge := time.Duration(c.MaxAge) * time.Second
					assert.True(t, left <= maxAge && maxAge <= right, "maxAge has to be within [%v, %v]", left, right)

					for _, v := range tc.filterCookies {
						if v == c.Name {
							assert.True(t, c.Value == "")
						}
					}

					// Check for custom cookie name
					if tc.expectCookieName != "" {
						assert.True(t, strings.HasPrefix(c.Name, tc.expectCookieName),
							"Cookie name should start with %s, but got %s", tc.expectCookieName, c.Name)
					}
				}
			}
		})
	}
}

// Substitutes {{ .OIDCServerURL }} and {{ .RedirectURL }} template variables and parses filter definition string
func parseFilter(def, oidcServerURL, redirectURL string) ([]*eskip.Filter, error) {
	template, err := template.New("test filter def").Parse(def)
	if err != nil {
		return nil, err
	}
	params := struct {
		OIDCServerURL string
		RedirectURL   string
	}{
		OIDCServerURL: oidcServerURL,
		RedirectURL:   redirectURL,
	}
	out := new(strings.Builder)
	if err := template.Execute(out, params); err != nil {
		return nil, err
	}
	return eskip.ParseFilters(out.String())
}

func TestChunkAndMergerCookie(t *testing.T) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	tinyCookie := http.Cookie{
		Name:     "skipperOauthOidcHASHHASH-",
		Value:    "eyJ0eXAiOiJKV1QiLCJhbGciO",
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		MaxAge:   3600,
		Domain:   "www.example.com",
	}
	emptyCookie := tinyCookie
	emptyCookie.Value = ""
	largeCookie := tinyCookie
	for i := 0; i < 5*cookieMaxSize; i++ {
		largeCookie.Value += string(rune(r.Intn('Z'-'A') + 'A' + i%2*32))
	}
	oneCookie := largeCookie
	oneCookie.Value = oneCookie.Value[:len(oneCookie.Value)-(len(oneCookie.String())-cookieMaxSize)-1]
	twoCookies := largeCookie
	twoCookies.Value = twoCookies.Value[:len(twoCookies.Value)-(len(twoCookies.String())-cookieMaxSize)]

	for _, ht := range []struct {
		name  string
		given http.Cookie
		num   int
	}{
		{"short cookie", tinyCookie, 1},
		{"cookie without content", emptyCookie, 1},
		{"large cookie == 6 chunks", largeCookie, 6},
		{"fits exactly into one cookie", oneCookie, 1},
		{"chunked up cookie", twoCookies, 2},
	} {
		t.Run(fmt.Sprintf("test:%v", ht.name), func(t *testing.T) {
			assert := assert.New(t)
			got := chunkCookie(&ht.given)
			assert.NotNil(t, got, "it should not be empty")
			// shuffle the order of response cookies
			r.Shuffle(len(got), func(i, j int) {
				got[i], got[j] = got[j], got[i]
			})
			assert.Len(got, ht.num, "should result in a different number of chunks")
			mergedCookie := mergerCookies(got)
			assert.NotNil(mergedCookie, "should receive a valid cookie")
			assert.Equal(ht.given, *mergedCookie, "after chunking and remerging the content must be equal")
			// verify no cookie exceeds limits
			for _, ck := range got {
				assert.True(func() bool {
					return len(ck.String()) <= cookieMaxSize
				}(), "its size should not exceed limits cookieMaxSize")
			}
		})
	}
}

var cookieCompressRuns = []struct {
	name       string
	compressor cookieCompression
}{
	{"flate/min", newDeflatePoolCompressor(flate.BestSpeed)},
	{"flate/default", newDeflatePoolCompressor(flate.DefaultCompression)},
	{"flate/max", newDeflatePoolCompressor(flate.BestCompression)},
}

func Test_deflatePoolCompressor(t *testing.T) {
	for _, run := range cookieCompressRuns {
		t.Run(fmt.Sprintf("test:%v", run.name), func(t *testing.T) {
			assert := assert.New(t)
			compressed, err := run.compressor.compress([]byte(testOpenIDConfig))
			assert.NoError(err)
			decomp, err := run.compressor.decompress(compressed)
			assert.NoError(err)
			assert.Equal(decomp, []byte(testOpenIDConfig), "compressed and decompressed should result to equal")
			assert.True(len(compressed) < len([]byte(testOpenIDConfig)), "should be smaller than original")
		})
	}
}

func Benchmark_deflatePoolCompressor(b *testing.B) {
	for _, rw := range []string{"comp", "decomp"} {
		for _, run := range cookieCompressRuns {
			b.Run(fmt.Sprintf("ST/%s/%s", rw, run.name), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					compressed, _ := run.compressor.compress([]byte(testOpenIDConfig))
					run.compressor.decompress(compressed)
					b.ReportMetric(float64(len(compressed)), "byte")
					b.ReportMetric(float64(len([]byte(testOpenIDConfig)))/float64(len(compressed)), "/1-ratio")
				}
			})
			b.Run(fmt.Sprintf("MT/%s/%s", rw, run.name), func(b *testing.B) {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						compressed, _ := run.compressor.compress([]byte(testOpenIDConfig))
						run.compressor.decompress(compressed)
					}
				})
			})
		}
	}
}

func Test_tokenOidcFilter_getMaxAge(t *testing.T) {
	type args struct {
		claimsMap map[string]any
	}
	tests := []struct {
		name string
		args args
		want time.Duration
	}{
		{
			name: "Success",
			args: args{
				claimsMap: map[string]any{
					"exp": float64(time.Now().Add(2 * time.Hour).Unix()),
				},
			},
			want: time.Hour * 2,
		},
		{
			name: "No exp set",
			args: args{},
			want: time.Hour,
		},
		{
			name: "Wrong exp type",
			args: args{
				claimsMap: map[string]any{
					"exp": int64(time.Now().Add(2 * time.Hour).Unix()),
				},
			},
			want: time.Hour,
		},
		{
			name: "Exp too early",
			args: args{
				claimsMap: map[string]any{
					"exp": float64(time.Now().Add(10 * time.Second).Unix()),
				},
			},
			want: time.Hour,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &tokenOidcFilter{
				validity: time.Hour,
			}

			got := f.getMaxAge(tt.args.claimsMap)
			assert.True(t, got >= tt.want-time.Minute && got <= 2*tt.want,
				fmt.Sprintf("maxAge has to be within [%s - 1m, %s]", tt.want, tt.want))
		})
	}
}

// setupOIDCProxy creates the shared proxy+oidcServer infrastructure used by
// the OIDC CSRF and normal-flow tests.
func setupOIDCProxy(t *testing.T) (proxy *proxytest.TestProxy, oidcServer *httptest.Server, backend *httptest.Server, cleanup func()) {
	t.Helper()
	return setupOIDCProxyWithOptions(t, OidcOptions{})
}

func setupOIDCProxyWithOptions(t *testing.T, options OidcOptions) (proxy *proxytest.TestProxy, oidcServer *httptest.Server, backend *httptest.Server, cleanup func()) {
	t.Helper()

	backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	fd, err := os.CreateTemp("", "testSecrets")
	if err != nil {
		backend.Close()
		t.Fatal(err)
	}
	secretsFile := fd.Name()

	fr := make(filters.Registry)
	fr.Register(NewOAuthOidcAnyClaimsWithOptions(secretsFile, secrettest.NewTestRegistry(), options))

	dc := testdataclient.New(nil)

	proxy = proxytest.WithRoutingOptions(fr, routing.Options{
		DataClients: []routing.DataClient{dc},
	})

	redirectURL, _ := url.Parse(proxy.URL)
	redirectURL.Path = "/redirect"

	oidcServer = createOIDCServer(redirectURL.String(), "valid-client", "mysec", nil, nil)

	f, err := parseFilter(
		`oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
		oidcServer.URL, redirectURL.String())
	if err != nil {
		oidcServer.Close()
		proxy.Close()
		dc.Close()
		backend.Close()
		os.Remove(secretsFile)
		t.Fatal(err)
	}

	proxy.Log.Reset()
	dc.Update([]*eskip.Route{{Filters: f, Backend: backend.URL}}, nil)
	if err := proxy.Log.WaitFor("route settings applied", 10*time.Second); err != nil {
		oidcServer.Close()
		proxy.Close()
		dc.Close()
		backend.Close()
		os.Remove(secretsFile)
		t.Fatal(err)
	}

	cleanup = func() {
		oidcServer.Close()
		proxy.Close()
		dc.Close()
		backend.Close()
		os.Remove(secretsFile)
	}
	return proxy, oidcServer, backend, cleanup
}

// TestOIDCNormalFlow verifies that a browser completing the full OIDC authorization
// code flow receives a session cookie and can access the protected resource.
func TestOIDCNormalFlow(t *testing.T) {
	t.Run("without discovery cache", func(t *testing.T) {
		testOIDCNormalFlow(t, OidcOptions{})
	})
	t.Run("with discovery cache", func(t *testing.T) {
		cache := NewOpenIDConfigCache()
		defer cache.Close()
		testOIDCNormalFlow(t, OidcOptions{OpenIDConfigCache: cache})
	})
}

func testOIDCNormalFlow(t *testing.T, options OidcOptions) {
	proxy, _, _, cleanup := setupOIDCProxyWithOptions(t, options)
	defer cleanup()

	// Use a client that does NOT auto-follow redirects so we can manually drive
	// each hop and verify the cookie jar is populated correctly.
	noRedirects := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	browser := &http.Client{
		Timeout:       5 * time.Second,
		Jar:           newInsecureCookieJar(),
		CheckRedirect: noRedirects,
	}

	// 1. First unauthenticated request → proxy redirects to OIDC provider and
	//    sets state + verifier cookies.
	rsp, err := browser.Get(proxy.URL + "/")
	if err != nil {
		t.Fatalf("step 1: %v", err)
	}
	rsp.Body.Close()
	if rsp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("step 1: expected 307, got %d", rsp.StatusCode)
	}
	oidcAuthURL := rsp.Header.Get("Location")
	t.Logf("step 1: redirecting to OIDC: %s", oidcAuthURL)

	// 2. Follow to OIDC provider → provider authenticates and redirects to callback.
	rsp, err = browser.Get(oidcAuthURL)
	if err != nil {
		t.Fatalf("step 2: %v", err)
	}
	rsp.Body.Close()
	callbackURL := rsp.Header.Get("Location")
	t.Logf("step 2: provider returned callback: %s", callbackURL)

	// 3. Follow callback → proxy validates state cookie, exchanges code for token,
	//    sets session cookie, redirects to original URL.
	rsp, err = browser.Get(callbackURL)
	if err != nil {
		t.Fatalf("step 3: %v", err)
	}
	rsp.Body.Close()
	t.Logf("step 3: callback response %d", rsp.StatusCode)
	if rsp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("step 3: expected 307 redirect after callback, got %d", rsp.StatusCode)
	}
	finalURL := rsp.Header.Get("Location")

	// 4. Follow to original URL with session cookie → backend responds.
	// The callback redirect Location may be relative (e.g. "/") — resolve it.
	if !strings.HasPrefix(finalURL, "http") {
		base, _ := url.Parse(proxy.URL)
		rel, err := url.Parse(finalURL)
		if err != nil {
			t.Fatalf("step 4: bad location %q: %v", finalURL, err)
		}
		finalURL = base.ResolveReference(rel).String()
	}
	rsp, err = browser.Get(finalURL)
	if err != nil {
		t.Fatalf("step 4: %v", err)
	}
	rsp.Body.Close()
	if rsp.StatusCode != http.StatusNoContent {
		t.Errorf("step 4: expected 204 from backend, got %d", rsp.StatusCode)
	}
}

// TestOIDCRedirectStaysOnOrigin verifies that the post-login redirect for a
// request path starting with "//" does not become a protocol-relative URL
// pointing to another host.
func TestOIDCRedirectStaysOnOrigin(t *testing.T) {
	proxy, _, _, cleanup := setupOIDCProxy(t)
	defer cleanup()

	noRedirects := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	browser := &http.Client{
		Timeout:       5 * time.Second,
		Jar:           newInsecureCookieJar(),
		CheckRedirect: noRedirects,
	}

	rsp, err := browser.Get(proxy.URL + "//evil.example/path?q=1")
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()
	if rsp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307, got %d", rsp.StatusCode)
	}

	rsp, err = browser.Get(rsp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()

	rsp, err = browser.Get(rsp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()
	if rsp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307 after callback, got %d", rsp.StatusCode)
	}

	location := rsp.Header.Get("Location")
	base, _ := url.Parse(proxy.URL)
	rel, err := url.Parse(location)
	if err != nil {
		t.Fatalf("bad location %q: %v", location, err)
	}
	if got := base.ResolveReference(rel); got.Host != base.Host {
		t.Errorf("post-login redirect %q leaves the origin: %s", location, got.Host)
	}
	assert.Equal(t, "/evil.example/path?q=1", location)
}

// TestOIDCLoginCSRF verifies that a browser which never started a login flow
// cannot be authenticated by a callback URL crafted by an attacker.
// After the cookie-based CSRF protection is in place, the victim's request to
// the callback endpoint is rejected (no state cookie → 400 Bad Request).
func TestOIDCLoginCSRF(t *testing.T) {
	proxy, _, _, cleanup := setupOIDCProxy(t)
	defer cleanup()

	noRedirects := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// 1. Attacker starts the flow on their own browser (no cookie jar → cookies discarded).
	attacker := &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirects}

	rsp, err := attacker.Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()
	if rsp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected redirect from proxy, got %d", rsp.StatusCode)
	}

	// 2. Attacker follows to provider, captures the callback URL.
	rsp, err = attacker.Get(rsp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()

	callbackURL := rsp.Header.Get("Location")
	parsed, err := url.Parse(callbackURL)
	if err != nil || parsed.Query().Get("code") == "" {
		t.Fatalf("expected callback URL with code, got: %s", callbackURL)
	}

	// 3. Victim (no cookie jar) follows the attacker's callback URL.
	victim := &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirects}

	rsp, err = victim.Get(callbackURL)
	if err != nil {
		t.Fatal(err)
	}
	rsp.Body.Close()

	// The callback must be rejected: no state cookie → Unauthorized.
	if rsp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for victim without state cookie, got %d", rsp.StatusCode)
	}
	// CSRF cookie cleanup (MaxAge=0, empty value) may be present in the response;
	// ensure no session cookies (non-empty value, positive MaxAge) were issued.
	for _, c := range rsp.Cookies() {
		if c.Value != "" && c.MaxAge > 0 {
			t.Errorf("victim received unexpected session cookie: %v", c)
		}
	}
}

func TestOIDCSessionCookieFromOtherProvider(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	fd, err := os.CreateTemp("", "testSecrets")
	require.NoError(t, err)
	fd.Close()
	defer os.Remove(fd.Name())

	fr := make(filters.Registry)
	fr.Register(NewOAuthOidcAnyClaimsWithOptions(fd.Name(), secrettest.NewTestRegistry(), OidcOptions{}))

	dc := testdataclient.New(nil)
	defer dc.Close()

	proxy := proxytest.WithRoutingOptions(fr, routing.Options{DataClients: []routing.DataClient{dc}})
	defer proxy.Close()

	var routes []*eskip.Route
	for _, p := range []string{"/a", "/b"} {
		redirectURL := proxy.URL + p + "/redirect"
		oidcServer := createOIDCServer(redirectURL, validClient, "mysec", nil, nil)
		defer oidcServer.Close()

		f, err := parseFilter(
			`oauthOidcAnyClaims("{{ .OIDCServerURL }}", "valid-client", "mysec", "{{ .RedirectURL }}", "", "")`,
			oidcServer.URL, redirectURL)
		require.NoError(t, err)

		routes = append(routes, &eskip.Route{
			Id:         strings.TrimPrefix(p, "/"),
			Predicates: []*eskip.Predicate{{Name: "PathSubtree", Args: []any{p}}},
			Filters:    f,
			Backend:    backend.URL,
		})
	}

	proxy.Log.Reset()
	dc.Update(routes, nil)
	require.NoError(t, proxy.Log.WaitFor("route settings applied", 10*time.Second))

	noRedirects := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	browser := &http.Client{Timeout: 5 * time.Second, Jar: newInsecureCookieJar(), CheckRedirect: noRedirects}

	cookieName := func(rsp *http.Response) string {
		for _, c := range rsp.Cookies() {
			if name, ok := strings.CutSuffix(c.Name, "-state"); ok {
				return name
			}
		}
		t.Fatalf("no state cookie in %v", rsp.Header)
		return ""
	}

	get := func(c *http.Client, u string) *http.Response {
		rsp, err := c.Get(u)
		require.NoError(t, err)
		rsp.Body.Close()
		return rsp
	}

	rsp := get(browser, proxy.URL+"/a")
	require.Equal(t, http.StatusTemporaryRedirect, rsp.StatusCode)
	cookieA := cookieName(rsp)

	rsp = get(browser, rsp.Header.Get("Location"))
	rsp = get(browser, rsp.Header.Get("Location"))
	require.Equal(t, http.StatusTemporaryRedirect, rsp.StatusCode)

	var session []*http.Cookie
	for _, c := range rsp.Cookies() {
		if strings.HasPrefix(c.Name, cookieA) && c.MaxAge > 0 {
			session = append(session, c)
		}
	}
	require.NotEmpty(t, session)

	rsp = get(browser, proxy.URL+"/a")
	require.Equal(t, http.StatusNoContent, rsp.StatusCode)

	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirects}
	rsp = get(client, proxy.URL+"/b")
	require.Equal(t, http.StatusTemporaryRedirect, rsp.StatusCode)
	cookieB := cookieName(rsp)
	require.NotEqual(t, cookieA, cookieB)

	req, err := http.NewRequest("GET", proxy.URL+"/b", nil)
	require.NoError(t, err)
	for _, c := range session {
		req.AddCookie(&http.Cookie{Name: cookieB + strings.TrimPrefix(c.Name, cookieA), Value: c.Value})
	}
	rsp, err = client.Do(req)
	require.NoError(t, err)
	rsp.Body.Close()

	assert.Equal(t, http.StatusTemporaryRedirect, rsp.StatusCode, "session cookie issued by another provider was accepted")
	assert.True(t, strings.HasPrefix(rsp.Header.Get("Location"), routes[1].Filters[0].Args[0].(string)), "expected login redirect to the route's provider, got %q", rsp.Header.Get("Location"))
}

func TestOidcConstructorsAndInternalServerError(t *testing.T) {
	secFile := "secrets.yaml"
	secRegistry := secrets.NewRegistry()

	specs := []struct {
		name string
		spec filters.Spec
	}{
		{name: filters.OAuthOidcUserInfoName, spec: NewOAuthOidcUserInfos(secFile, secRegistry)},
		{name: filters.OAuthOidcAnyClaimsName, spec: NewOAuthOidcAnyClaims(secFile, secRegistry)},
		{name: filters.OAuthOidcAllClaimsName, spec: NewOAuthOidcAllClaims(secFile, secRegistry)},
	}

	for _, s := range specs {
		t.Run(s.name, func(t *testing.T) {
			if s.spec.Name() != s.name {
				t.Errorf("expected name %s, got %s", s.name, s.spec.Name())
			}
		})
	}

	t.Run("internalServerError", func(t *testing.T) {
		f := &tokenOidcFilter{}
		ctx := &filtertest.Context{}
		f.internalServerError(ctx)

		if !ctx.FServed {
			t.Fatal("expected response to be served")
		}
		if ctx.FResponse == nil || ctx.FResponse.StatusCode != http.StatusInternalServerError {
			t.Fatalf("expected status 500, got %+v", ctx.FResponse)
		}
	})
}

func TestOidcSpecRedactArgs(t *testing.T) {
	args := []any{"https://issuer.example.org", "client-id", "client-secret", "https://app.example.org/callback"}

	spec := NewOAuthOidcAnyClaims("", nil).(filters.RedactableSpec)
	got := spec.RedactArgs(args)
	if got[paramClientSecret] != "<redacted>" || got[paramClientID] != "client-id" || got[paramCallbackURL] != args[paramCallbackURL] {
		t.Errorf("unexpected redacted args: %v", got)
	}
	if args[paramClientSecret] != "client-secret" {
		t.Errorf("original args modified: %v", args)
	}
}

func TestCreateFilterOIDCDiscoveryTimeout(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)

	spec := NewOAuthOidcAnyClaimsWithOptions("/foo", secrettest.NewTestRegistry(), OidcOptions{
		DiscoveryTimeout:      50 * time.Millisecond,
		DiscoveryAttempts:     2,
		DiscoveryRetryBackoff: 10 * time.Millisecond,
	}).(*tokenOidcSpec)
	args := []any{slow.URL, "client-id", "client-secret", slow.URL + "/redirect", "", ""}

	done := make(chan error, 1)
	go func() {
		_, err := spec.CreateFilter(args)
		done <- err
	}()

	select {
	case err := <-done:
		assert.Error(t, err)
		assert.EqualValues(t, 2, calls.Load())
	case <-time.After(5 * time.Second):
		t.Fatal("CreateFilter did not return after the discovery timeout")
	}
}

func TestDiscoverOidcProviderDefaultsForNonPositiveOptions(t *testing.T) {
	for _, tt := range []struct {
		name       string
		opts       OidcOptions
		wantCalls  int32
		minElapsed time.Duration
	}{
		{
			name:      "zero attempts means 3 attempts",
			opts:      OidcOptions{DiscoveryAttempts: 0, DiscoveryRetryBackoff: time.Millisecond},
			wantCalls: 3,
		},
		{
			name:      "negative attempts means 3 attempts",
			opts:      OidcOptions{DiscoveryAttempts: -1, DiscoveryRetryBackoff: time.Millisecond},
			wantCalls: 3,
		},
		{
			name:       "zero backoff means 500ms",
			opts:       OidcOptions{DiscoveryAttempts: 2},
			wantCalls:  2,
			minElapsed: 500 * time.Millisecond,
		},
		{
			name:       "negative backoff means 500ms",
			opts:       OidcOptions{DiscoveryAttempts: 2, DiscoveryRetryBackoff: -time.Second},
			wantCalls:  2,
			minElapsed: 500 * time.Millisecond,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()

			start := time.Now()
			if _, err := discoverOidcProvider(context.Background(), srv.URL, tt.opts); err == nil {
				t.Fatal("expected discovery to fail")
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("attempts: got %d, want %d", got, tt.wantCalls)
			}
			if elapsed := time.Since(start); elapsed < tt.minElapsed {
				t.Errorf("elapsed %v, want at least %v", elapsed, tt.minElapsed)
			}
		})
	}
}

func TestDiscoverOidcProviderStopsOnCancelledContext(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := discoverOidcProvider(ctx, srv.URL, OidcOptions{
		DiscoveryAttempts:     5,
		DiscoveryRetryBackoff: 10 * time.Second,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got error %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("retry loop did not stop early, took %v", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("attempts: got %d, want 1", got)
	}
}
