package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestMonitorOffEvenWithDSN(t *testing.T) {
	t.Setenv("LANE_SENTRY_ENABLED", "false")
	t.Setenv("LANE_SENTRY_DSN", "https://00000000000000000000000000000000@example.test/1")
	client, err := laneSentryFromEnv()
	if client != nil || err != nil {
		t.Fatal("client must be off without the separate flag")
	}
}

func TestInternalErrorDoesNotSendRequestData(t *testing.T) {
	captured := make(chan []byte, 1)
	ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/1/envelope/" {
			captured <- data
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ingest.Close()
	dsn, _ := url.Parse(ingest.URL)
	dsn.User = url.User("00000000000000000000000000000000")
	dsn.Path = "/1"
	t.Setenv("LANE_SENTRY_ENABLED", "true")
	t.Setenv("LANE_SENTRY_DSN", dsn.String())
	t.Setenv("LANE_SENTRY_ENVIRONMENT", "staging")
	h, flush := monitorLaneServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private example body", http.StatusInternalServerError)
	}))
	req := httptest.NewRequest(http.MethodPost, "/private-account?token=private-token", strings.NewReader("private-body"))
	req.Header.Set("Authorization", "private-auth")
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("handler returned %d", recorder.Code)
	}
	flush()
	select {
	case payload := <-captured:
		if !bytes.Contains(payload, []byte("Lane Ledger internal-server-error")) {
			t.Fatal("missing generic failure label")
		}
		if bytes.Contains(payload, []byte("private")) {
			t.Fatal("private request data was included")
		}
	case <-time.After(time.Second):
		t.Fatal("no synthetic error reached intercepted endpoint")
	}
}

func TestMonitoringPreservesPanicRecovery(t *testing.T) {
	calls := 0
	h := instrumentErrors(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("do not copy this value") }), func(kind string) {
		if kind != "panic" {
			t.Fatal(kind)
		}
		calls++
	})
	defer func() {
		if got := recover(); got != "do not copy this value" || calls != 1 {
			t.Fatal("panic not preserved and counted")
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}
