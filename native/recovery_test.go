package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestRecoveryChecksBeforeReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probes := 0
		r := recovery{
			probe: func(context.Context) bool { probes++; return probes > 1 },
			reset: func() { t.Fatal("one dropped ping must not reset the tunnel") },
		}
		start := time.Now()
		if retry, err := r.repair(start, false); err != nil || !retry || probes != 2 || time.Since(start) != 500*time.Millisecond {
			t.Fatalf("short outage: retry=%v err=%v probes=%d", retry, err, probes)
		}
		time.Sleep(4 * time.Second)
		if retry, err := r.repair(time.Now(), false); err != nil || retry || probes != 3 {
			t.Fatal("a healthy exit must not trigger recovery for a website error")
		}
	})
}

func TestConcurrentRecovery(t *testing.T) {
	resets, probes := 0, 0
	r := recovery{
		probe: func(context.Context) bool { probes++; return resets == 1 },
		reset: func() { resets++ },
	}
	var wg sync.WaitGroup
	start := time.Now()
	for range 8 {
		wg.Go(func() {
			if retry, err := r.repair(start, false); !retry || err != nil {
				t.Errorf("retry=%v err=%v", retry, err)
			}
		})
	}
	wg.Wait()
	if resets != 1 || probes != 3 {
		t.Fatalf("resets=%d probes=%d", resets, probes)
	}
	if retry, err := r.repair(time.Now(), false); err != nil || retry {
		t.Fatal("new requests must not replay due to an earlier recovery")
	}
}

func TestRecoveryLimitAndManualOverride(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resets := 0
		r := recovery{
			probe: func(context.Context) bool { return resets >= 3 },
			reset: func() { resets++ },
		}
		for range 3 {
			if retry, err := r.repair(time.Now(), false); retry || !errors.Is(err, errUnavailable) || resets != 2 {
				t.Fatalf("expected two resets then cooldown, retry=%v err=%v resets=%d", retry, err, resets)
			}
		}
		if _, err := r.repair(time.Now(), true); err != nil || resets != 3 {
			t.Fatal("manual recovery failed during cooldown")
		}
		r.probe = nil
		if _, err := r.repair(time.Now(), true); err != nil || resets != 4 {
			t.Fatal("manual reset in private-only mode failed")
		}
		r.stopped = true
		if _, err := r.repair(time.Now(), true); err == nil || resets != 4 {
			t.Fatal("old tunnel reset the current network")
		}
	})
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFetchRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			method   string
			body     string
			failure  error
			attempts int
		}{
			{"GET", "", context.DeadlineExceeded, 2},
			{"HEAD", "", io.ErrUnexpectedEOF, 2},
			{"POST", "form", context.DeadlineExceeded, 1},
			{"GET", "data", io.EOF, 1},
			{"GET", "", &tls.CertificateVerificationError{Err: errors.New("certificate")}, 1},
		} {
			attempts, resets := 0, 0
			tun := tunnel{
				public: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					if req.Header.Get("Range") != "bytes=10-20" || req.URL.RawQuery != "sig=opaque" {
						t.Error("lost request headers or query")
					}
					if attempts == 1 {
						return nil, tc.failure
					}
					return &http.Response{StatusCode: 206, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
				})},
				recovery: &recovery{
					probe: func(context.Context) bool { return resets > 0 },
					reset: func() { resets++ },
				},
			}
			got, err := tun.fetch(request{Method: tc.method, URL: "https://example.org/video?sig=opaque",
				Headers: map[string]string{"Range": "bytes=10-20"}, Body: []byte(tc.body)})
			if attempts != tc.attempts || resets != tc.attempts-1 || (tc.attempts == 2 && (err != nil || got.Status != 206)) || (tc.attempts == 1 && err == nil) {
				t.Errorf("%s attempts=%d resets=%d status=%d err=%v", tc.method, attempts, resets, got.Status, err)
			}
		}
	})
}

func TestLateGetRetriesAfterCooldownAndPreservesFormProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 1. Long GET started before a reset recovery fails after the 30s cooldown expires.
		resets := 0
		rec := &recovery{
			probe: func(context.Context) bool { return resets > 0 },
			reset: func() { resets++ },
		}
		var longAttempts, postAttempts, freshAttempts int
		tun := tunnel{
			public: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/long-get":
					longAttempts++
					if longAttempts == 1 {
						time.Sleep(40 * time.Second)
						return nil, context.DeadlineExceeded
					}
					return &http.Response{StatusCode: 206, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("chunk"))}, nil
				case "/trigger":
					return nil, io.EOF
				case "/late-post":
					postAttempts++
					time.Sleep(40 * time.Second)
					return nil, context.DeadlineExceeded
				default:
					freshAttempts++
					return nil, io.EOF
				}
			})},
			recovery: rec,
		}

		longRes := make(chan error, 1)
		go func() {
			got, err := tun.fetch(request{Method: "GET", URL: "https://example.org/long-get"})
			if err == nil && (got.Status != 206 || string(got.Body) != "chunk") {
				err = errors.New("unexpected response")
			}
			longRes <- err
		}()
		postRes := make(chan error, 1)
		go func() {
			_, err := tun.fetch(request{Method: "POST", URL: "https://example.org/late-post", Body: []byte("a=1")})
			postRes <- err
		}()

		time.Sleep(1 * time.Second)
		// Another request triggers reset recovery while long-get and late-post are still in flight.
		_, _ = tun.fetch(request{Method: "GET", URL: "https://example.org/trigger"})
		if resets != 1 {
			t.Fatalf("expected 1 reset, got %d", resets)
		}

		if err := <-longRes; err != nil || longAttempts != 2 || resets != 1 {
			t.Fatalf("late GET after 30s cooldown: err=%v attempts=%d resets=%d", err, longAttempts, resets)
		}
		if err := <-postRes; err == nil || postAttempts != 1 {
			t.Fatalf("late POST must not retry: err=%v attempts=%d", err, postAttempts)
		}

		// A fresh GET started AFTER recovery must not retry when the exit node is healthy.
		if _, err := tun.fetch(request{Method: "GET", URL: "https://example.org/fresh"}); err == nil || freshAttempts != 1 {
			t.Fatalf("fresh GET after recovery retried: err=%v attempts=%d", err, freshAttempts)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		// 2. Short-outage recovery (3s nextCheck): GET started before blip fails at 5s.
		probes := 0
		rec := &recovery{
			probe: func(context.Context) bool { probes++; return probes > 1 },
			reset: func() { t.Fatal("short outage must not reset") },
		}
		var attempts int
		tun := tunnel{
			public: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/short-get" {
					attempts++
					if attempts == 1 {
						time.Sleep(5 * time.Second)
						return nil, io.EOF
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
				}
				return nil, io.EOF
			})},
			recovery: rec,
		}
		done := make(chan error, 1)
		go func() {
			_, err := tun.fetch(request{Method: "GET", URL: "https://example.org/short-get"})
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		_, _ = tun.fetch(request{Method: "GET", URL: "https://example.org/blip"})
		if err := <-done; err != nil || attempts != 2 {
			t.Fatalf("late GET after 3s window: err=%v attempts=%d", err, attempts)
		}
	})
}
