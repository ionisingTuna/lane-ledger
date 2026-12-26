package main

import (
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

func laneSentryFromEnv() (*sentry.Client, error) {
	if os.Getenv("LANE_SENTRY_ENABLED") != "true" || strings.TrimSpace(os.Getenv("LANE_SENTRY_DSN")) == "" {
		return nil, nil
	}
	return sentry.NewClient(sentry.ClientOptions{
		Dsn:            strings.TrimSpace(os.Getenv("LANE_SENTRY_DSN")),
		Environment:    os.Getenv("LANE_SENTRY_ENVIRONMENT"),
		SendDefaultPII: false,
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			return &sentry.Event{EventID: event.EventID, Timestamp: event.Timestamp, Environment: event.Environment, Platform: event.Platform, Level: event.Level, Message: event.Message, Fingerprint: event.Fingerprint}
		},
	})
}

func instrumentErrors(next http.Handler, capture func(kind string)) http.Handler {
	if capture == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &errorResponseWriter{ResponseWriter: w, capture: capture}
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					capture("panic")
				}
				panic(v) // Preserve net/http's existing recovery and connection behavior.
			}
		}()
		next.ServeHTTP(recorder, r)
	})
}

type errorResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	capture     func(kind string)
}

func (w *errorResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *errorResponseWriter) WriteHeader(status int) {
	if status >= 200 && !w.wroteHeader {
		w.wroteHeader = true
		if status == http.StatusInternalServerError {
			w.capture("internal-server-error")
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *errorResponseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func monitorLaneServer(handler http.Handler) (http.Handler, func()) {
	client, err := laneSentryFromEnv()
	if err != nil {
		log.Print("Lane Ledger error monitoring disabled: invalid configuration")
	}
	if client == nil {
		return handler, func() {}
	}
	return instrumentErrors(handler, func(kind string) {
		client.CaptureEvent(&sentry.Event{Level: sentry.LevelError, Message: "Lane Ledger " + kind, Fingerprint: []string{"lane-ledger", kind}}, nil, nil)
	}), func() { client.Flush(2 * time.Second) }
}
