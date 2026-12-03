package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSubscriptionHWIDEditAndRestart(t *testing.T) {
	old := currentSubscriptionDeviceID()
	t.Cleanup(func() {
		subscriptionDeviceIDMu.Lock()
		subscriptionDeviceID = old
		subscriptionDeviceIDMu.Unlock()
	})
	dir := t.TempDir()
	s := &apiServer{cfgPath: filepath.Join(dir, "config.json")}
	call := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/subscription-hwid", strings.NewReader(body))
		w := httptest.NewRecorder()
		s.handleSubscriptionHWID(w, r)
		return w
	}
	w := call(http.MethodPut, `{"hwid":"Device-123_test"}`)
	if w.Code != http.StatusOK || currentSubscriptionDeviceID() != "Device-123_test" {
		t.Fatalf("save: status=%d body=%s", w.Code, w.Body)
	}
	info, err := os.Stat(filepath.Join(dir, "device-hwid"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %v %v", info, err)
	}
	for _, value := range []string{"", "with space", "line\nbreak", strings.Repeat("a", 129), "юникод"} {
		if validSubscriptionDeviceID(value) {
			t.Errorf("unexpectedly valid HWID %q", value)
		}
	}
	for _, body := range []string{`{"hwid":"bad value"}`, `{"hwid":"ok","other":1}`, `{}`} {
		if got := call(http.MethodPut, body).Code; got != http.StatusBadRequest {
			t.Fatalf("invalid body %s: %d", body, got)
		}
	}
	if got := call(http.MethodGet, ""); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Device-123_test") {
		t.Fatalf("get: %d %s", got.Code, got.Body)
	}
	if err := initializeSubscriptionDeviceID(dir); err != nil || currentSubscriptionDeviceID() != "Device-123_test" {
		t.Fatalf("reload: id=%q err=%v", currentSubscriptionDeviceID(), err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("X-Hwid"); got != "Device-123_test" {
			t.Errorf("header: got %q", got)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("vless://00000000-0000-0000-0000-000000000002@example.com:443?security=tls#test")), Header: make(http.Header)}, nil
	})}
	if _, err := fetchSubscriptionWithClientContext(context.Background(), "https://example.com/sub", client); err != nil {
		t.Fatal(err)
	}
	s.cfgPath = filepath.Join(dir, "missing", "config.json")
	if got := call(http.MethodPut, `{"hwid":"will-not-save"}`).Code; got != http.StatusInternalServerError || currentSubscriptionDeviceID() != "Device-123_test" {
		t.Fatalf("failed save changed live HWID, status=%d", got)
	}
}

func TestSubscriptionHWIDConcurrentReadAndWrite(t *testing.T) {
	old := currentSubscriptionDeviceID()
	t.Cleanup(func() {
		subscriptionDeviceIDMu.Lock()
		subscriptionDeviceID = old
		subscriptionDeviceIDMu.Unlock()
	})
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if i == 0 {
					if err := setSubscriptionDeviceID(dir, []string{"first", "second"}[j%2]); err != nil {
						t.Error(err)
					}
				} else {
					_ = currentSubscriptionDeviceID()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestSubscriptionDeviceName(t *testing.T) {
	oldName := currentSubscriptionDeviceName()
	oldID := currentSubscriptionDeviceID()
	t.Cleanup(func() {
		subscriptionDeviceNameMu.Lock()
		subscriptionDeviceName = oldName
		subscriptionDeviceNameMu.Unlock()
	})
	dir := t.TempDir()
	initializeSubscriptionDeviceName(dir)
	if currentSubscriptionDeviceName() != "Keenetic" {
		t.Fatal("default name changed")
	}
	s := &apiServer{cfgPath: filepath.Join(dir, "config.json")}
	call := func(method, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleSubscriptionDeviceName(w, httptest.NewRequest(method, "/api/subscription-device-name", strings.NewReader(body)))
		return w
	}
	if w := call(http.MethodPut, `{"name":"Chernogubovo Keenetic"}`); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if currentSubscriptionDeviceID() != oldID {
		t.Fatal("editing name changed HWID")
	}
	initializeSubscriptionDeviceName(dir)
	if currentSubscriptionDeviceName() != "Chernogubovo Keenetic" {
		t.Fatal("name was not persisted")
	}
	info, err := os.Stat(filepath.Join(dir, "device-name"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %v %v", info, err)
	}
	for _, value := range []string{"", " leading", "trailing ", "newline\nvalue", strings.Repeat("a", 65), "кириллица"} {
		if validSubscriptionDeviceName(value) {
			t.Errorf("unexpectedly valid device name %q", value)
		}
	}
	if w := call(http.MethodPut, `{"name":"bad\nname"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid name: %d", w.Code)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Hwid") != oldID || r.Header.Get("X-Device-Model") != "Chernogubovo Keenetic" {
			t.Errorf("unexpected subscription device headers")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("vless://00000000-0000-0000-0000-000000000002@example.com:443?security=tls#test")), Header: make(http.Header)}, nil
	})}
	if _, err := fetchSubscriptionWithClientContext(context.Background(), "https://example.com/sub", client); err != nil {
		t.Fatal(err)
	}
	s.cfgPath = filepath.Join(dir, "missing", "config.json")
	if w := call(http.MethodPut, `{"name":"another"}`); w.Code != http.StatusInternalServerError || currentSubscriptionDeviceName() != "Chernogubovo Keenetic" {
		t.Fatal("failed save changed the live name")
	}
}

func TestSubscriptionHWIDEmptyRestoresStableDefault(t *testing.T) {
	oldID := currentSubscriptionDeviceID()
	oldPaths := routerIdentityPaths
	t.Cleanup(func() {
		subscriptionDeviceIDMu.Lock()
		subscriptionDeviceID = oldID
		subscriptionDeviceIDMu.Unlock()
		routerIdentityPaths = oldPaths
	})
	dir := t.TempDir()
	identity := filepath.Join(dir, "identity")
	if err := os.WriteFile(identity, []byte("test-hardware"), 0600); err != nil {
		t.Fatal(err)
	}
	routerIdentityPaths = []string{identity}
	if err := initializeSubscriptionDeviceID(dir); err != nil {
		t.Fatal(err)
	}
	defaultID := currentSubscriptionDeviceID()
	if err := setSubscriptionDeviceID(dir, "custom-hwid"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, []byte("changed-interface"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &apiServer{cfgPath: filepath.Join(dir, "config.json")}
	reset := func() {
		w := httptest.NewRecorder()
		s.handleSubscriptionHWID(w, httptest.NewRequest(http.MethodPut, "/api/subscription-hwid", strings.NewReader(`{"hwid":""}`)))
		if w.Code != http.StatusOK || currentSubscriptionDeviceID() != defaultID {
			t.Fatalf("reset: status=%d body=%s", w.Code, w.Body)
		}
	}
	reset()
	if err := setSubscriptionDeviceID(dir, "another-hwid"); err != nil {
		t.Fatal(err)
	}
	reset()
	if err := initializeSubscriptionDeviceID(dir); err != nil || currentSubscriptionDeviceID() != defaultID {
		t.Fatalf("restart after reset: %v", err)
	}
}
