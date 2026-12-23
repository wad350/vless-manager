package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Independently generated with Node's crypto.argon2Sync and SHA3-512 HMAC.
const ndw4ClientVector = "76mnZumy3DN8KqW9UTPuJ55N5SxteTq/cDHkUBD2x+zcOdXusqx9q9afq1YXu1ytc30aqZjYdGuFav+wuxyN+w=="
const ndw4StoredVector = "c5hhOocHgUjREXhk3aiFlCv3NOaog4f0Wa8hB6P44x4LoeO6iD0IEUnElyg2msprJzyvaszBFBGC+Q33tqIWdQ=="
const ndw4ServerVector = "A8k6lDMuF1VZKIjTVvp0HgVL6Ve9cr80mF05RUAidzQAgxXZY2zYkUILVn72NwzRw5W2QLzQpLuq2uAnZR+3pw=="

func ndw4TestChallenge() keeneticNDW4Challenge {
	return keeneticNDW4Challenge{
		Salt:  base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")),
		Nonce: base64.StdEncoding.EncodeToString([]byte("fedcba9876543210")), Iter: 2, Memcost: 8,
	}
}

func TestKeeneticNDW4KeyVectors(t *testing.T) {
	challenge := ndw4TestChallenge()
	// Server nonces are opaque, not necessarily padded Base64. Only the salt
	// is decoded; the nonce is included verbatim in the signed transcript.
	challenge.Nonce = "opaque-server-nonce-0123456789"
	client, stored, server, err := keeneticNDW4Keys(context.Background(), "secret", challenge)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		got  []byte
		want string
	}{{client, ndw4ClientVector}, {stored, ndw4StoredVector}, {server, ndw4ServerVector}} {
		if got := base64.StdEncoding.EncodeToString(pair.got); got != pair.want {
			t.Fatalf("derived key = %s, want %s", got, pair.want)
		}
	}
}

func TestKeeneticNDW4ChallengeBounds(t *testing.T) {
	for _, change := range []func(*keeneticNDW4Challenge){
		func(c *keeneticNDW4Challenge) { c.Salt = "invalid" },
		func(c *keeneticNDW4Challenge) { c.Nonce = "invalid" },
		func(c *keeneticNDW4Challenge) { c.Nonce = strings.Repeat("a", 257) },
		func(c *keeneticNDW4Challenge) { c.Salt = base64.StdEncoding.EncodeToString([]byte("short")) },
		func(c *keeneticNDW4Challenge) { c.Iter = 0 },
		func(c *keeneticNDW4Challenge) { c.Iter = 9 },
		func(c *keeneticNDW4Challenge) { c.Memcost = 7 },
		func(c *keeneticNDW4Challenge) { c.Memcost = 16385 },
		func(c *keeneticNDW4Challenge) { c.Iter, c.Memcost = 8, 16384 },
	} {
		c := ndw4TestChallenge()
		change(&c)
		if _, _, _, err := keeneticNDW4Keys(context.Background(), "secret", c); err == nil {
			t.Fatalf("unsafe challenge accepted: %+v", c)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := keeneticNDW4Keys(ctx, "secret", ndw4TestChallenge()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled derivation error = %v", err)
	}
	for _, data := range []string{"", "not base64", strings.Repeat("A", 8193), base64.StdEncoding.EncodeToString([]byte("not JSON"))} {
		h := make(http.Header)
		h.Set("X-NDM-Data", data)
		if err := keeneticNDW4Data(h, &keeneticNDW4Challenge{}); err == nil {
			t.Fatal("malformed response accepted")
		}
	}
}

func TestKeeneticNDW4Authentication(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong-password", "bad-signature", "missing-signature", "missing-session"} {
		t.Run(scenario, func(t *testing.T) {
			c := ndw4TestChallenge()
			client, _ := base64.StdEncoding.DecodeString(ndw4ClientVector)
			stored, _ := base64.StdEncoding.DecodeString(ndw4StoredVector)
			serverKey, _ := base64.StdEncoding.DecodeString(ndw4ServerVector)
			var message, signature string
			phase3Calls := 0
			allowBadProof := false
			var mu sync.Mutex
			respond := func(w http.ResponseWriter, cookie string, data any) {
				body, _ := json.Marshal(data)
				w.Header().Set("X-NDM-Data", base64.StdEncoding.EncodeToString(body))
				http.SetCookie(w, &http.Cookie{Name: "ndm_session", Value: cookie})
				w.WriteHeader(http.StatusUnauthorized)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path != "/auth" {
					t.Errorf("unexpected auth path: %s", r.URL.Path)
				}
				cookie, _ := r.Cookie("ndm_session")
				if r.Method == http.MethodGet {
					if cookie != nil && cookie.Value == "complete" && scenario != "missing-session" {
						w.WriteHeader(http.StatusOK)
						return
					}
					w.Header().Add("WWW-Authenticate", `x-ndw2-interactive realm="Keenetic"`)
					w.Header().Add("WWW-Authenticate", `x-ndw4-interactive endpoint="https://untrusted.invalid/auth"`)
					respond(w, "initial", struct{}{})
					return
				}
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if _, exists := body["password"]; exists {
					t.Error("NDW4 failure must not downgrade to NDW2")
				}
				if cookie == nil || body["login"] != "admin" {
					t.Error("login or session cookie missing")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch cookie.Value {
				case "initial":
					nonce, err := base64.StdEncoding.DecodeString(body["nonce"])
					if err != nil || len(nonce) != 16 {
						t.Error("client nonce is not 16 random bytes")
					}
					message = fmt.Sprintf("login1=admin,nonce1=%s;iter2=2,memcost2=8,nonce2=%s,salt2=%s;login3=admin,nonce3=%s", body["nonce"], c.Nonce, c.Salt, c.Nonce)
					respond(w, "phase1", c)
				case "phase1":
					if scenario != "wrong-password" && !allowBadProof && body["proof"] != keeneticNDW4Proof(client, keeneticNDW4HMAC(stored, message)) {
						t.Error("client proof is incorrect")
					}
					if scenario == "missing-signature" {
						w.Header().Add("WWW-Authenticate", "x-ndw2-interactive")
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					mac := keeneticNDW4HMAC(serverKey, message)
					if scenario == "bad-signature" {
						mac[0] ^= 1
					}
					signature = base64.StdEncoding.EncodeToString(mac)
					respond(w, "phase2", map[string]string{"signature": signature})
				case "phase2":
					phase3Calls++
					if body["signature-proof"] != keeneticNDW4Proof(client, keeneticNDW4HMAC(stored, message+";signature4="+signature)) {
						t.Error("final proof is incorrect")
					}
					http.SetCookie(w, &http.Cookie{Name: "ndm_session", Value: "complete"})
					w.WriteHeader(http.StatusOK)
				default:
					t.Errorf("unexpected session: %s", cookie.Value)
				}
			}))
			defer server.Close()
			auth := newKeeneticAuthenticator("")
			target, _ := url.Parse(server.URL)
			auth.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != "http://127.0.0.1:79/auth" {
					t.Errorf("NDW4 must stay on the local auth endpoint: %s", r.URL)
				}
				clone := r.Clone(r.Context())
				clone.URL.Scheme, clone.URL.Host = target.Scheme, target.Host
				return http.DefaultTransport.RoundTrip(clone)
			})
			password := "secret"
			if scenario == "wrong-password" {
				password = "wrong"
			}
			err := auth.Authenticate(context.Background(), "admin", password)
			if scenario == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				// Reusing the authenticator must start a new credential check.
				mu.Lock()
				allowBadProof = true
				mu.Unlock()
				if err := auth.Authenticate(context.Background(), "admin", "wrong"); !errors.Is(err, errInvalidCredentials) {
					t.Fatalf("prior session accepted a new password: %v", err)
				}
			} else if err == nil {
				t.Fatal("invalid authentication was accepted")
			}
			if scenario == "missing-signature" && (errors.Is(err, errKeeneticNDW4NoChallenge) || errors.Is(err, errKeeneticLocalNDW4Unavailable)) {
				t.Fatal("a missing server signature must not trigger authentication fallback")
			}
			if scenario == "wrong-password" || scenario == "bad-signature" {
				mu.Lock()
				defer mu.Unlock()
				if !errors.Is(err, errInvalidCredentials) || phase3Calls != 0 {
					t.Fatalf("invalid credentials: error=%v final_proofs=%d", err, phase3Calls)
				}
			}
		})
	}
}

func TestKeenetic523AuthNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		calls int
	}{
		{"valid", 5}, {"wrong-password", 4}, {"missing-session", 5},
		{"local-only", 2}, {"ndw4-only", 2}, {"no-methods", 2},
		{"malformed-data", 2}, {"missing-realm", 3}, {"unprotected", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := newKeeneticAuthenticator("http://router.test")
			calls := 0
			auth.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				h := make(http.Header)
				h.Add("WWW-Authenticate", "x-ndw4-interactive")
				if tc.name != "ndw4-only" {
					h.Add("WWW-Authenticate", `x-ndw2-interactive endpoint="/auth"`)
				}
				status := http.StatusUnauthorized
				var payload map[string]string
				if r.Method == http.MethodPost {
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
				}
				switch calls {
				case 1, 3:
					if r.Method != http.MethodGet {
						t.Fatal("expected a fresh GET challenge")
					}
					h.Set("X-NDM-Realm", "Keenetic")
					h.Set("X-NDM-Challenge", fmt.Sprint(calls))
					h.Set("Set-Cookie", fmt.Sprintf("session=%d; Path=/", calls))
					if calls == 3 && tc.name == "missing-realm" {
						h.Del("X-NDM-Realm")
					}
					if calls == 3 && tc.name == "unprotected" {
						status = http.StatusOK
					}
				case 2:
					if payload["nonce"] == "" || payload["password"] != "" {
						t.Fatal("expected the NDW4 nonce exchange first")
					}
					if tc.name == "no-methods" {
						h.Del("WWW-Authenticate")
					}
					if tc.name == "malformed-data" {
						h.Set("X-NDM-Data", "invalid!")
					}
				case 4:
					cookie, err := r.Cookie("session")
					if err != nil || cookie.Value != "3" || payload["password"] != keeneticPasswordHash("admin", "secret", "Keenetic", "3") {
						t.Fatal("NDW2 did not use the renewed challenge and cookie")
					}
					if tc.name != "wrong-password" {
						status = http.StatusOK
					}
				case 5:
					if r.Method != http.MethodGet {
						t.Fatal("expected final session verification")
					}
					if tc.name != "missing-session" {
						status = http.StatusOK
					}
				default:
					t.Fatal("unexpected auth retry")
				}
				return &http.Response{StatusCode: status, Header: h, Body: http.NoBody, Request: r}, nil
			})
			err := auth.authenticateAt(context.Background(), auth.baseURL+"/auth", "admin", "secret", tc.name == "local-only")
			if calls != tc.calls || (err == nil) != (tc.name == "valid") {
				t.Fatalf("calls=%d, error=%v", calls, err)
			}
			if tc.name == "wrong-password" && !errors.Is(err, errInvalidCredentials) {
				t.Fatalf("incorrect rejection: %v", err)
			}
		})
	}
}

func TestKeeneticAuthenticatorRejectsUnchallengedAccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	if err := newKeeneticAuthenticator(server.URL).Authenticate(context.Background(), "admin", "arbitrary"); err == nil {
		t.Fatal("unprotected local endpoint accepted arbitrary credentials")
	}
}

func TestKeeneticAuthenticationGateHonorsCancellation(t *testing.T) {
	auth := newKeeneticAuthenticator("http://unused.invalid")
	auth.gate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := auth.Authenticate(ctx, "admin", "secret"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued authentication ignored deadline: %v", err)
	}
}

func TestKeeneticAuthKeepsRequestsDirectAndMarked(t *testing.T) {
	transport, ok := newKeeneticAuthenticator("").client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil || transport.DialContext == nil || !transport.DisableKeepAlives {
		t.Fatal("auth transport must directly dial the router, bypassing managed routing and environment proxies")
	}
}

func TestKeeneticLegacyLocalEndpointCannotBypassPassword(t *testing.T) {
	for _, localStatus := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(fmt.Sprint(localStatus), func(t *testing.T) {
			auth := newKeeneticAuthenticator("")
			localCalls, passwordCalls := 0, 0
			auth.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status, headers := http.StatusUnauthorized, make(http.Header)
				if r.URL.Host == "127.0.0.1:79" {
					localCalls++
					if r.Method != http.MethodGet {
						t.Error("legacy local endpoint must never receive credentials")
					}
					status = localStatus
				} else if r.Method == http.MethodGet {
					headers.Set("X-NDM-Challenge", "challenge")
					headers.Set("X-NDM-Realm", "Keenetic")
				} else {
					passwordCalls++
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			if err := auth.Authenticate(context.Background(), "admin", "wrong"); !errors.Is(err, errInvalidCredentials) {
				t.Fatalf("legacy password check = %v", err)
			}
			if localCalls != 1 || passwordCalls != 1 {
				t.Fatalf("local probes=%d credential checks=%d", localCalls, passwordCalls)
			}
		})
	}
}

func TestKeeneticAuthenticatorLive(t *testing.T) {
	endpoint, password := os.Getenv("VLESS_MANAGER_AUTH_TEST_URL"), os.Getenv("VLESS_MANAGER_AUTH_TEST_PASSWORD")
	if endpoint == "" || password == "" {
		t.Skip("opt-in live auth check requires endpoint and password in environment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := newKeeneticAuthenticator(endpoint).Authenticate(ctx, "admin", password); err != nil {
		t.Fatal(err)
	}
}
