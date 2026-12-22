package silo

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientRequestHeadersAndNoTrailingQuestionMark(t *testing.T) {
	var gotRawQuery, gotAuth, gotProfile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		if strings.HasSuffix(r.RequestURI, "?") {
			t.Errorf("unexpected trailing ? in %q", r.RequestURI)
		}
		gotAuth = r.Header.Get("Authorization")
		gotProfile = r.Header.Get("X-Profile-Id")
		_, _ = w.Write([]byte(`{"username":"admin","role":"admin"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "sa_test", srv.Client())
	acct, err := c.Account(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if acct.Username != "admin" || gotRawQuery != "" || gotAuth != "Bearer sa_test" || gotProfile != "" {
		t.Fatalf("acct=%+v query=%q auth=%q profile=%q", acct, gotRawQuery, gotAuth, gotProfile)
	}
}

func TestClientRetryAfterAndErrors(t *testing.T) {
	mode := "seconds"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "seconds":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"slow down"}`))
		case "date":
			w.Header().Set("Retry-After", time.Now().Add(10*time.Second).UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"title":"rate limited"}`))
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "sa_test", srv.Client())
	_, err := c.Account(t.Context())
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 429 || se.RetryAfter != 7*time.Second || se.Detail != "slow down" {
		t.Fatalf("seconds retry-after: err=%v se=%+v", err, se)
	}

	mode = "date"
	_, err = c.Account(t.Context())
	if !errors.As(err, &se) || se.Status != 429 || se.RetryAfter <= 0 || se.RetryAfter > 15*time.Second || se.Detail != "rate limited" {
		t.Fatalf("date retry-after: err=%v se=%+v", err, se)
	}
}

func TestExplain(t *testing.T) {
	if Explain(nil) != "" {
		t.Fatal("nil error should explain as empty")
	}
	for status, want := range map[int]string{
		http.StatusUnauthorized: "rejected the API key",
		http.StatusForbidden:    "without scopes",
		http.StatusNotFound:     "Update Silo",
		http.StatusBadGateway:   "502",
	} {
		if got := Explain(&StatusError{Status: status}); !strings.Contains(got, want) {
			t.Errorf("Explain(%d) = %q, want substring %q", status, got, want)
		}
	}
}
