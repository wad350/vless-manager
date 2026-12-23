package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"time"
)

const authCookieName = "vless_manager_session"

var errInvalidCredentials = errors.New("invalid credentials")
var errKeeneticLocalNDW4Unavailable = errors.New("local NDW4 authentication unavailable")
var apiOriginProtection http.CrossOriginProtection

type credentialAuthenticator interface {
	Authenticate(context.Context, string, string) error
}

type keeneticAuthenticator struct {
	baseURL string
	client  *http.Client
	gate    chan struct{}
}

func newKeeneticAuthenticator(baseURL string) *keeneticAuthenticator {
	transport := http.DefaultTransport
	if strings.TrimSpace(baseURL) == "" {
		// Authentication talks to the router itself. Mark the socket so global
		// OUTPUT routing cannot send this request into the managed VPN tunnel.
		transport = &http.Transport{
			DialContext:       wanDialer(6 * time.Second).DialContext,
			DisableKeepAlives: true,
		}
	}
	return &keeneticAuthenticator{
		baseURL: strings.TrimRight(baseURL, "/"),
		gate:    make(chan struct{}, 1),
		client: &http.Client{
			Timeout:   6 * time.Second,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (a *keeneticAuthenticator) Authenticate(ctx context.Context, login, password string) error {
	select {
	case a.gate <- struct{}{}:
		defer func() { <-a.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	baseURL := a.baseURL
	if baseURL == "" {
		// 5.2 exposes the credential challenge on its local RCI listener. Its
		// public LAN listener can drop connections originating from itself.
		// Older firmware's unprotected RCI must NEVER validate credentials.
		err := a.authenticateAt(ctx, "http://127.0.0.1:79/auth", login, password, true)
		if !errors.Is(err, errKeeneticLocalNDW4Unavailable) {
			return err
		}
		baseURL = "http://" + keeneticLANAddress()
	}
	return a.authenticateAt(ctx, baseURL+"/auth", login, password, false)
}

func keeneticOffersNDW2(headers http.Header) bool {
	for _, header := range headers.Values("WWW-Authenticate") {
		fields := strings.Fields(header)
		if len(fields) > 0 && strings.EqualFold(fields[0], "x-ndw2-interactive") {
			return true
		}
	}
	return false
}

func (a *keeneticAuthenticator) authenticateAt(ctx context.Context, authURL, login, password string, requireNDW4 bool) error {
	// A fresh jar for every attempt prevents a prior login from validating a
	// different password, and retains cookie rotations during NDW4's phases.
	client := *a.client
	client.Jar, _ = cookiejar.New(nil)
	status, headers, err := keeneticAuthRequest(ctx, &client, authURL, nil)
	useNDW4 := strings.Contains(strings.ToLower(strings.Join(headers.Values("WWW-Authenticate"), ",")), "x-ndw4-interactive")
	if requireNDW4 && (err != nil || status != http.StatusUnauthorized || !useNDW4) {
		return errKeeneticLocalNDW4Unavailable
	}
	if err != nil {
		return fmt.Errorf("keenetic auth challenge: %w", err)
	}
	if status != http.StatusUnauthorized {
		return fmt.Errorf("keenetic auth requires a credential challenge, got status %d", status)
	}
	if useNDW4 {
		err = keeneticNDW4Authenticate(ctx, &client, authURL, login, password)
		if errors.Is(err, errKeeneticNDW4NoChallenge) && keeneticOffersNDW2(headers) {
			if requireNDW4 {
				return errKeeneticLocalNDW4Unavailable
			}
			// The initial challenge predates the nonce exchange. Request a
			// fresh one on the same LAN endpoint, as the Keenetic panel does.
			status, headers, err = keeneticAuthRequest(ctx, &client, authURL, nil)
			if err != nil {
				return fmt.Errorf("keenetic NDW2 challenge: %w", err)
			}
			if status != http.StatusUnauthorized || !keeneticOffersNDW2(headers) {
				return errors.New("keenetic did not renew the NDW2 challenge")
			}
			useNDW4 = false
		} else if err != nil {
			return err
		}
	}
	if !useNDW4 {
		challenge := strings.TrimSpace(headers.Get("X-NDM-Challenge"))
		realm := strings.TrimSpace(headers.Get("X-NDM-Realm"))
		if challenge == "" || realm == "" {
			return errors.New("keenetic auth challenge is missing realm or nonce")
		}
		status, _, err = keeneticAuthRequest(ctx, &client, authURL, map[string]string{
			"login": login, "password": keeneticPasswordHash(login, password, realm, challenge),
		})
		if err != nil {
			return fmt.Errorf("keenetic auth response: %w", err)
		}
		if status == http.StatusUnauthorized {
			return errInvalidCredentials
		}
		if status != http.StatusOK {
			return fmt.Errorf("keenetic auth returned status %d", status)
		}
	}
	status, _, err = keeneticAuthRequest(ctx, &client, authURL, nil)
	if err != nil {
		return fmt.Errorf("keenetic auth session check: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("keenetic auth session was not established: status %d", status)
	}
	return nil
}

func keeneticAuthRequest(ctx context.Context, client *http.Client, url string, payload any) (int, http.Header, error) {
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, resp.Header, nil
}

func keeneticPasswordHash(login, password, realm, challenge string) string {
	md5Sum := md5.Sum([]byte(login + ":" + realm + ":" + password))
	shaSum := sha256.Sum256([]byte(challenge + hex.EncodeToString(md5Sum[:])))
	return hex.EncodeToString(shaSum[:])
}

func keeneticLANAddress() string {
	if iface, err := net.InterfaceByName("br0"); err == nil {
		if addrs, err := iface.Addrs(); err == nil {
			for _, addr := range addrs {
				ip, _, err := net.ParseCIDR(addr.String())
				if err == nil && ip.To4() != nil && !ip.IsLoopback() {
					return ip.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

type authSession struct {
	Login     string
	ExpiresAt time.Time
}

type authAttempt struct {
	Failures   int
	BlockedTil time.Time
	LastSeen   time.Time
}

const (
	maxAuthSessions = 128
	maxAuthAttempts = 256
)

type authService struct {
	mu            sync.Mutex
	sessions      map[string]authSession
	attempts      map[string]authAttempt
	authenticator credentialAuthenticator
	now           func() time.Time
}

func newAuthService(authenticator credentialAuthenticator) *authService {
	return &authService{
		sessions:      make(map[string]authSession),
		attempts:      make(map[string]authAttempt),
		authenticator: authenticator,
		now:           time.Now,
	}
}

func (a *authService) createSession(login string, ttl time.Duration) (string, authSession, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", authSession{}, err
	}
	token := hex.EncodeToString(tokenBytes)
	now := a.now()
	session := authSession{Login: login, ExpiresAt: now.Add(ttl)}
	a.mu.Lock()
	a.cleanupLocked(now)
	if len(a.sessions) >= maxAuthSessions {
		a.deleteOldestSessionLocked()
	}
	a.sessions[token] = session
	a.mu.Unlock()
	return token, session, nil
}

func (a *authService) session(token string, ttl time.Duration) (authSession, bool) {
	if token == "" {
		return authSession{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.cleanupLocked(now)
	session, ok := a.sessions[token]
	if !ok || !session.ExpiresAt.After(now) {
		delete(a.sessions, token)
		return authSession{}, false
	}
	// Sliding expiration keeps an actively used local admin session alive.
	session.ExpiresAt = now.Add(ttl)
	a.sessions[token] = session
	return session, true
}

func (a *authService) deleteSession(token string) {
	a.mu.Lock()
	delete(a.sessions, token)
	a.mu.Unlock()
}

func (a *authService) blocked(client string) (time.Duration, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.cleanupLocked(now)
	attempt := a.attempts[client]
	remaining := attempt.BlockedTil.Sub(now)
	if remaining > 0 {
		return remaining, true
	}
	if !attempt.BlockedTil.IsZero() {
		delete(a.attempts, client)
	}
	return 0, false
}

func (a *authService) failed(client string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.cleanupLocked(now)
	if _, exists := a.attempts[client]; !exists && len(a.attempts) >= maxAuthAttempts {
		a.deleteOldestAttemptLocked()
	}
	attempt := a.attempts[client]
	attempt.Failures++
	attempt.LastSeen = now
	if attempt.Failures >= 5 {
		attempt.BlockedTil = now.Add(30 * time.Second)
		attempt.Failures = 0
	}
	a.attempts[client] = attempt
}

func (a *authService) cleanupLocked(now time.Time) {
	for token, session := range a.sessions {
		if !session.ExpiresAt.After(now) {
			delete(a.sessions, token)
		}
	}
	for client, attempt := range a.attempts {
		if (!attempt.BlockedTil.IsZero() && !attempt.BlockedTil.After(now)) ||
			(attempt.BlockedTil.IsZero() && !attempt.LastSeen.IsZero() && now.Sub(attempt.LastSeen) > 10*time.Minute) {
			delete(a.attempts, client)
		}
	}
}

func (a *authService) deleteOldestSessionLocked() {
	var oldestToken string
	var oldest time.Time
	for token, session := range a.sessions {
		if oldestToken == "" || session.ExpiresAt.Before(oldest) {
			oldestToken, oldest = token, session.ExpiresAt
		}
	}
	delete(a.sessions, oldestToken)
}

func (a *authService) deleteOldestAttemptLocked() {
	var oldestClient string
	var oldest time.Time
	for client, attempt := range a.attempts {
		if oldestClient == "" || attempt.LastSeen.Before(oldest) {
			oldestClient, oldest = client, attempt.LastSeen
		}
	}
	delete(a.attempts, oldestClient)
}

func (a *authService) succeeded(client string) {
	a.mu.Lock()
	delete(a.attempts, client)
	a.mu.Unlock()
}

func authClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
