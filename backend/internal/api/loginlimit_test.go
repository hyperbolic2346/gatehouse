package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperbolic2346/gatehouse/internal/db"
)

func loginFrom(h *AuthHandler, ip, username, password string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(string(body)))
	req.Header.Set("CF-Connecting-IP", ip)
	rec := httptest.NewRecorder()
	h.Login(rec, req)
	return rec
}

func TestLoginLimitedAfterRepeatedFailures(t *testing.T) {
	d := newAPITestDB(t)
	hash, _ := hashForTest("rosebud")
	mustCreate(t, d, &db.User{Username: "nana", PasswordHash: hash})
	now := time.Now()
	h := &AuthHandler{DB: d, JWTSecret: "test"}
	h.limiter.now = func() time.Time { return now }

	// Successful logins never use up attempts.
	for range maxFailuresPerAddress + 2 {
		if rec := loginFrom(h, "203.0.113.5", "nana", "rosebud"); rec.Code != http.StatusOK {
			t.Fatalf("good login: %d, want 200", rec.Code)
		}
	}
	for i := range maxFailuresPerAddress {
		if rec := loginFrom(h, "203.0.113.5", "nana", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d, want 401", i+1, rec.Code)
		}
	}

	rec := loginFrom(h, "203.0.113.5", "nana", "rosebud")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after limit: %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "900" {
		t.Errorf("Retry-After = %q, want 900", got)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("refused login set a cookie")
	}
	if rec := loginFrom(h, "198.51.100.7", "nana", "rosebud"); rec.Code != http.StatusOK {
		t.Errorf("other address: %d, want 200", rec.Code)
	}

	now = now.Add(addressFailureWindow)
	if rec := loginFrom(h, "203.0.113.5", "nana", "rosebud"); rec.Code != http.StatusOK {
		t.Errorf("after the window: %d, want 200", rec.Code)
	}
}

func TestLoginLimitPerUsernameAcrossAddresses(t *testing.T) {
	var l loginLimiter
	for i := range maxFailuresPerUsername {
		if wait := l.begin(fmt.Sprintf("10.0.%d.%d", i/250, i%250), " Nana"); wait != 0 {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if l.begin("192.0.2.1", "nana") == 0 {
		t.Error("username limit not applied")
	}
	if l.begin("192.0.2.1", "bob") != 0 {
		t.Error("another user was refused")
	}
}

func TestLoginLimitHoldsForParallelAttempts(t *testing.T) {
	var l loginLimiter
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.begin("203.0.113.5", "nana") == 0 {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := allowed.Load(); n != maxFailuresPerAddress {
		t.Errorf("%d parallel attempts allowed, want %d", n, maxFailuresPerAddress)
	}
}

func TestAddressKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.5":         "203.0.113.5",
		"203.0.113.5:4444":    "203.0.113.5",
		"::ffff:203.0.113.5":  "203.0.113.5",
		"2001:db8:1:2:3::4":   "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::": "2001:db8:1:2::/64",
		"nonsense":            "unknown",
	} {
		if got := addressKey(in); got != want {
			t.Errorf("addressKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoginRejectsOversizedBody(t *testing.T) {
	h := &AuthHandler{DB: newAPITestDB(t), JWTSecret: "test"}
	if rec := loginFrom(h, "203.0.113.5", "nana", strings.Repeat("x", maxLoginBody)); rec.Code != http.StatusBadRequest {
		t.Errorf("oversized body: %d, want 400", rec.Code)
	}
}
