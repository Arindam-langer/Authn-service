package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Arindam-langer/authn-service/handlers"
	"github.com/Arindam-langer/authn-service/internal/db"
	"github.com/Arindam-langer/authn-service/routes"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// These tests need real Postgres and Redis (DATABASE_URL and REDIS_URL, from .env or the shell).
// They use their own database, authn_test, so dev data is never touched.
const testDB = "authn_test"

const password = "correct horse battery"

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	ctx := context.Background()

	devURL := os.Getenv("DATABASE_URL")
	conn, err := pgx.Connect(ctx, devURL)
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, testDB).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+testDB); err != nil {
			t.Fatal(err)
		}
	}

	u, err := url.Parse(devURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + testDB
	store, err := db.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	redis, err := db.NewRedis(os.Getenv("REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}

	// TLS, because the refresh cookie is Secure and clients only send it over https.
	srv := httptest.NewTLSServer(routes.Init(handlers.New(store, store, redis), redis))
	t.Cleanup(func() {
		srv.Close()
		store.Close()
		_ = redis.Close()
	})
	return srv
}

// browser is a client that stores and sends cookies by the same rules a browser uses.
func browser(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: srv.Client().Transport, Jar: jar}
}

func post(t *testing.T, c *http.Client, url, accessToken string, body any) (int, string, http.Header) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if accessToken != "" {
		req.Header.Set("Authorization", accessToken)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Message string `json:"message"`
	}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out.Message, res.Header
}

func newUser() map[string]string {
	id := uuid.NewString()
	return map[string]string{"username": id, "email": id + "@example.com", "phone_number": id, "password": password}
}

// signedIn makes a new user and signs them in. It returns their browser and access token.
func signedIn(t *testing.T, srv *httptest.Server) (*http.Client, string) {
	t.Helper()
	c, user := browser(t, srv), newUser()
	if code, msg, _ := post(t, c, srv.URL+"/signup", "", user); code != http.StatusCreated {
		t.Fatalf("signup: %d %s", code, msg)
	}
	code, msg, header := post(t, c, srv.URL+"/signin", "", user)
	if code != http.StatusCreated {
		t.Fatalf("signin: %d %s", code, msg)
	}
	return c, header.Get("Authorization")
}

func refreshCookie(t *testing.T, c *http.Client, srv *httptest.Server) *http.Cookie {
	t.Helper()
	u, err := url.Parse(srv.URL + "/refresh")
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range c.Jar.Cookies(u) {
		if cookie.Name == "RefreshToken" {
			return cookie
		}
	}
	t.Fatal("no refresh cookie")
	return nil
}

func refreshWith(t *testing.T, srv *httptest.Server, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/refresh", nil)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	req.AddCookie(&http.Cookie{Name: "RefreshToken", Value: token})
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	for _, cookie := range res.Cookies() {
		if cookie.Name == "RefreshToken" {
			return res.StatusCode, cookie.Value
		}
	}
	return res.StatusCode, ""
}

func TestSignOutWorksInABrowser(t *testing.T) {
	srv := newServer(t)
	c, access := signedIn(t, srv)
	old := refreshCookie(t, c, srv).Value

	if code, msg, _ := post(t, c, srv.URL+"/signout", access, nil); code != http.StatusOK {
		t.Fatalf("signout: %d %s", code, msg)
	}
	if code, _, _ := post(t, c, srv.URL+"/verify/token", access, nil); code != http.StatusUnauthorized {
		t.Errorf("access token after signout: got %d, want 401", code)
	}
	if code, _ := refreshWith(t, srv, old); code != http.StatusUnauthorized {
		t.Errorf("refresh token after signout: got %d, want 401", code)
	}
}

func TestDuplicateSignUpIsConflict(t *testing.T) {
	srv := newServer(t)
	c, user := browser(t, srv), newUser()

	if code, msg, _ := post(t, c, srv.URL+"/signup", "", user); code != http.StatusCreated {
		t.Fatalf("first signup: %d %s", code, msg)
	}
	if code, msg, _ := post(t, c, srv.URL+"/signup", "", user); code != http.StatusConflict {
		t.Errorf("second signup: got %d %q, want 409", code, msg)
	}
}

func TestSignInDoesNotShowWhoHasAnAccount(t *testing.T) {
	srv := newServer(t)
	c, user := browser(t, srv), newUser()
	if code, msg, _ := post(t, c, srv.URL+"/signup", "", user); code != http.StatusCreated {
		t.Fatalf("signup: %d %s", code, msg)
	}

	try := func(phone string) (int, string, time.Duration) {
		fastest := time.Hour
		var code int
		var msg string
		for range 5 {
			start := time.Now()
			code, msg, _ = post(t, c, srv.URL+"/signin", "", map[string]string{"phone_number": phone, "password": "wrong"})
			fastest = min(fastest, time.Since(start))
		}
		return code, msg, fastest
	}

	code1, msg1, time1 := try(user["phone_number"])
	code2, msg2, time2 := try(uuid.NewString())

	if code1 != http.StatusUnauthorized || code1 != code2 || msg1 != msg2 {
		t.Errorf("wrong password gave %d %q, unknown user gave %d %q", code1, msg1, code2, msg2)
	}
	// Without the extra bcrypt check the unknown user is about 50 times faster.
	if time2 < time1/3 {
		t.Errorf("unknown user took %v, wrong password took %v", time2, time1)
	}
}

func TestRefreshRotatesTheToken(t *testing.T) {
	srv := newServer(t)
	c, _ := signedIn(t, srv)
	old := refreshCookie(t, c, srv).Value

	code, next := refreshWith(t, srv, old)
	if code != http.StatusCreated || next == "" || next == old {
		t.Fatalf("refresh: got %d, new token %v", code, next != "" && next != old)
	}
	if code, _ := refreshWith(t, srv, next); code != http.StatusCreated {
		t.Errorf("new token: got %d, want 201", code)
	}
	if code, _ := refreshWith(t, srv, old); code != http.StatusUnauthorized {
		t.Errorf("old token: got %d, want 401", code)
	}
}

func TestSameRefreshTokenAtTheSameTimeWorksOnce(t *testing.T) {
	srv := newServer(t)
	for range 5 {
		c, _ := signedIn(t, srv)
		token := refreshCookie(t, c, srv).Value

		var mu sync.Mutex
		var winners []string
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 10 {
			wg.Go(func() {
				<-start
				if code, next := refreshWith(t, srv, token); code == http.StatusCreated {
					mu.Lock()
					winners = append(winners, next)
					mu.Unlock()
				}
			})
		}
		close(start)
		wg.Wait()

		if len(winners) != 1 {
			t.Fatalf("%d of 10 requests got new tokens, want 1", len(winners))
		}
		// The other 9 look like a stolen token, so the winner is logged out too.
		if code, _ := refreshWith(t, srv, winners[0]); code != http.StatusUnauthorized {
			t.Errorf("winner after reuse: got %d, want 401", code)
		}
	}
}

func TestMain(m *testing.M) {
	for _, name := range []string{"DATABASE_URL", "REDIS_URL"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			println(name + " is required to run the tests")
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}
