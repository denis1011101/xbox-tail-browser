package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

func TestFetchUsesConfiguredClientAndPreservesRedirect(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Test") != "yes" {
			t.Error("lost request metadata")
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		w.Write([]byte("redirect"))
	}))
	defer endpoint.Close()
	client := endpoint.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tunnel := tunnel{public: client}
	got, err := tunnel.fetch(request{Method: "POST", URL: endpoint.URL, Headers: map[string]string{"X-Test": "yes"}})
	if err != nil || got.Status != 307 || got.Headers.Get("Location") != "/elsewhere" || string(got.Body) != "redirect" {
		t.Fatalf("unexpected result %v %v", got, err)
	}
}

func TestExitSelection(t *testing.T) {
	const address = "100.72.33.44"
	peer := &ipnstate.PeerStatus{
		ID: "node-1", TailscaleIPs: []netip.Addr{netip.MustParseAddr(address)},
		Online: true, ExitNodeOption: true,
	}
	st := &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{{}: peer}}
	if id, err := findExit(st, address); err != nil || id != peer.ID {
		t.Fatalf("exit not found: %v %v", id, err)
	}
	if id, err := findExit(st, ""); err != nil || id != "" {
		t.Fatal("empty exit must allow private-only mode")
	}
	for _, ip := range []string{"100.72.33.45", "not-an-address"} {
		if _, err := findExit(st, ip); err == nil {
			t.Fatalf("accepted %q", ip)
		}
	}
	peer.Online = false
	if _, err := findExit(st, address); err == nil {
		t.Fatal("accepted offline node")
	}
	peer.Online, peer.ExitNodeOption = true, false
	if _, err := findExit(st, address); err == nil {
		t.Fatal("accepted non-exit peer")
	}
}

func TestRouteSeparation(t *testing.T) {
	for _, tc := range []struct {
		ip              string
		public, private bool
	}{
		{"100.72.33.44", false, true}, {"fd7a:115c:a1e0::12", false, true},
		{"8.8.8.8", true, false}, {"2606:4700:4700::1111", true, false},
		{"::ffff:100.72.33.44", false, true}, {"127.0.0.1", false, false},
		{"169.254.169.254", false, false}, {"192.168.1.1", false, false},
		{"::1", false, false}, {"fd00::1", false, false},
	} {
		ip := netip.MustParseAddr(tc.ip)
		if allowedIP(ip, false) != tc.public || allowedIP(ip, true) != tc.private {
			t.Errorf("incorrect routing for %s", ip)
		}
	}
	privateOnly := tunnel{private: &http.Client{}}
	if _, err := privateOnly.fetch(request{URL: "https://www.youtube.com/"}); err == nil {
		t.Fatal("public request accepted without exit")
	}
}

func TestVideoSeek(t *testing.T) {
	data := bytes.Repeat([]byte{0, 0xff, 0x7f, 0x80}, 3<<20)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "range=0-100&sig=a%2Bb" || r.Header.Get("Origin") != "https://www.youtube.com" {
			t.Error("query or origin changed")
		}
		w.Header().Set("Access-Control-Allow-Origin", "https://www.youtube.com")
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "test.mp4", time.Time{}, bytes.NewReader(data))
	}))
	defer endpoint.Close()
	tun := tunnel{public: endpoint.Client()}
	segment, err := tun.fetch(request{
		URL:     endpoint.URL + "/videoplayback?range=0-100&sig=a%2Bb",
		Headers: map[string]string{"Range": "bytes=17-3500000", "Origin": "https://www.youtube.com"},
	})
	if err != nil || segment.Status != 206 || !bytes.Equal(segment.Body, data[17:3500001]) {
		t.Fatalf("explicit range truncated: %v, bytes %d", err, len(segment.Body))
	}
	for _, offset := range []int{0, 1, 9 << 20, len(data) - 901} {
		got, err := tun.fetch(request{
			URL:     endpoint.URL + "/videoplayback?range=0-100&sig=a%2Bb",
			Headers: map[string]string{"Range": fmt.Sprintf("bytes=%d-", offset), "Origin": "https://www.youtube.com"},
		})
		end := min(offset+chunkSize, len(data))
		expected := fmt.Sprintf("bytes %d-%d/%d", offset, end-1, len(data))
		if err != nil || got.Status != 206 || got.Headers.Get("Content-Range") != expected ||
			got.Headers.Get("Access-Control-Allow-Origin") != "https://www.youtube.com" ||
			!bytes.Equal(got.Body, data[offset:end]) {
			t.Fatalf("offset %d: %v, status %v, headers %v, bytes %d", offset, err, got.Status, got.Headers, len(got.Body))
		}
		meta, err := json.Marshal(got)
		if err != nil || bytes.Contains(meta, []byte(`"Error"`)) || bytes.Contains(meta, []byte(`"Body"`)) {
			t.Fatal("successful response must omit error and binary data")
		}
	}
}

func TestRangeFormats(t *testing.T) {
	for _, value := range []string{"bytes=17-24", "bytes=0-16777215", "bytes=-500", "bytes=0-20,40-60", "bytes=12-1", "unknown"} {
		if got := videoRange(value); got != value {
			t.Errorf("%s became %s", value, got)
		}
	}
	if got := videoRange("bytes=1024-20000000"); got != "bytes=1024-2098175" {
		t.Errorf("unexpected capped range %s", got)
	}
}

func TestDialCandidates(t *testing.T) {
	first := netip.MustParseAddr("2606:4700:4700::1111")
	second := netip.MustParseAddr("1.1.1.1")
	ips := []netip.Addr{netip.MustParseAddr("100.72.33.44"), netip.MustParseAddr("8.8.8.8"), first, second}
	routed := func(ip netip.Addr) bool { return ip.String() != "8.8.8.8" }
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	var attempts []netip.Addr
	dial := func(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
		attempts = append(attempts, dst.Addr())
		if dst.Addr() == second && dst.Port() == 443 {
			return client, nil
		}
		return nil, errors.New("unreachable")
	}
	if _, err := dialCandidates(t.Context(), ips[:2], 443, false, routed, dial); !errors.Is(err, errNoRoute) {
		t.Fatalf("unrouted addresses: %v", err)
	}
	got, err := dialCandidates(t.Context(), ips, 443, false, routed, dial)
	if got != client || err != nil || len(attempts) != 2 || attempts[0] != first || attempts[1] != second {
		t.Fatalf("unexpected attempts %v, error %v", attempts, err)
	}
}

func TestConnectionError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.DNSError{Err: "secret"}, "DNS"},
		{&tls.CertificateVerificationError{Err: errors.New("secret")}, "TLS"},
		{context.DeadlineExceeded, "время ожидания"},
		{errNoRoute, "маршрута"},
		{errors.New("secret"), "Ошибка соединения"},
	} {
		raw := &url.Error{Op: "Get", URL: "https://example.org/media?sig=secret", Err: tc.err}
		msg := connectionError("example.org", raw).Error()
		if !strings.Contains(msg, tc.want) || strings.Contains(msg, "secret") {
			t.Errorf("unsafe or imprecise error: %s", msg)
		}
	}
}

func TestExitPrefsDisablesSubnetRoutes(t *testing.T) {
	prefs := ipn.Prefs{
		RouteAll:   true,
		ExitNodeID: "old-node",
		ExitNodeIP: netip.MustParseAddr("100.72.33.44"),
	}
	mp := exitPrefs("node-1")
	if !mp.RouteAllSet || mp.RouteAll || !mp.ExitNodeIDSet || !mp.ExitNodeIPSet {
		t.Fatalf("unexpected masked prefs: %+v", mp)
	}
	prefs.ApplyEdits(mp)
	if prefs.RouteAll || prefs.ExitNodeID != "node-1" || prefs.ExitNodeIP.IsValid() {
		t.Fatalf("exit prefs not applied cleanly: %+v", prefs)
	}
	prefs.RouteAll = true
	prefs.ApplyEdits(exitPrefs(""))
	if prefs.RouteAll || prefs.ExitNodeID != "" || prefs.ExitNodeIP.IsValid() {
		t.Fatalf("private-only prefs not applied cleanly: %+v", prefs)
	}
}

func TestExitSwitchBlocksOldAndDelayedRequests(t *testing.T) {
	var m tunnelManager
	var gen1Done, gen1RetryDone atomic.Bool
	var gen2Calls atomic.Int32
	gen1Started := make(chan struct{})
	gen1RetryInProbe := make(chan struct{})

	gen1, err := m.switchTunnel(func(bool) (*tunnel, error) {
		ctx, cancel := context.WithCancel(context.Background())
		var retryAttempts atomic.Int32
		return &tunnel{
			ctx:    ctx,
			cancel: cancel,
			public: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/retry" {
					if retryAttempts.Add(1) > 1 {
						t.Error("retried request after exit switch")
					}
					return nil, io.EOF
				}
				defer gen1Done.Store(true)
				close(gen1Started)
				<-req.Context().Done()
				return nil, req.Context().Err()
			})},
			recovery: &recovery{
				ctx: ctx,
				probe: func(pctx context.Context) bool {
					select {
					case <-gen1RetryInProbe:
					default:
						close(gen1RetryInProbe)
					}
					defer gen1RetryDone.Store(true)
					<-pctx.Done()
					return false
				},
				reset: func() { t.Error("old tunnel reset during exit switch") },
			},
		}, nil
	})
	if err != nil || gen1 != 1 {
		t.Fatalf("initial tunnel: gen=%d err=%v", gen1, err)
	}

	inflightErr := make(chan error, 1)
	go func() {
		_, err := m.fetch(request{Method: "GET", URL: "https://example.org/slow", Generation: gen1})
		inflightErr <- err
	}()
	retryErr := make(chan error, 1)
	go func() {
		_, err := m.fetch(request{Method: "GET", URL: "https://example.org/retry", Generation: gen1})
		retryErr <- err
	}()
	<-gen1Started
	<-gen1RetryInProbe

	gen2, err := m.switchTunnel(func(bool) (*tunnel, error) {
		if !gen1Done.Load() || !gen1RetryDone.Load() {
			t.Error("route switch started before old requests and retries finished")
		}
		ctx, cancel := context.WithCancel(context.Background())
		return &tunnel{
			ctx:    ctx,
			cancel: cancel,
			public: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				gen2Calls.Add(1)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("new-exit"))}, nil
			})},
		}, nil
	})
	if err != nil || gen2 != 2 {
		t.Fatalf("second tunnel: gen=%d err=%v", gen2, err)
	}
	if err := <-inflightErr; !errors.Is(err, errTunnelChanged) {
		t.Fatalf("inflight error=%v, want %v", err, errTunnelChanged)
	}
	if err := <-retryErr; !errors.Is(err, errTunnelChanged) {
		t.Fatalf("retry error=%v, want %v", err, errTunnelChanged)
	}

	// Delayed POST queued in C# with old generation must never reach gen2.
	if _, err := m.fetch(request{
		Method: "POST", URL: "https://example.org/submit", Body: []byte("form=1"), Generation: gen1,
	}); !errors.Is(err, errTunnelChanged) {
		t.Fatalf("delayed POST error=%v, want %v", err, errTunnelChanged)
	}
	if _, err := m.fetch(request{Method: "GET", URL: "https://example.org/zero"}); !errors.Is(err, errTunnelChanged) {
		t.Fatalf("zero-generation error=%v, want %v", err, errTunnelChanged)
	}
	if gen2Calls.Load() != 0 {
		t.Fatalf("old generation reached new exit node %d times", gen2Calls.Load())
	}

	got, err := m.fetch(request{Method: "GET", URL: "https://example.org/ok", Generation: gen2})
	if err != nil || got.Status != 200 || string(got.Body) != "new-exit" || gen2Calls.Load() != 1 {
		t.Fatalf("gen2 request failed: got=%v err=%v calls=%d", got, err, gen2Calls.Load())
	}
}

func TestSwitchWaitsForDetachedDial(t *testing.T) {
	var m tunnelManager
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := &tunnel{ctx: ctx, cancel: cancel}
	if _, err := m.switchTunnel(func(bool) (*tunnel, error) { return old, nil }); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var finished atomic.Bool
	dial := old.bindDial(func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(started)
		<-ctx.Done()
		finished.Store(true)
		return nil, ctx.Err()
	})
	result := make(chan error, 1)
	go func() {
		_, err := dial(context.Background(), "tcp", "example.org:443")
		result <- err
	}()
	<-started
	_, err := m.switchTunnel(func(replacing bool) (*tunnel, error) {
		if !replacing || !finished.Load() {
			t.Error("configuration changed before the old dial ended")
		}
		return &tunnel{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, errTunnelChanged) {
		t.Fatalf("old dial returned %v", err)
	}
	if _, err := dial(context.Background(), "tcp", "example.org:443"); !errors.Is(err, errTunnelChanged) {
		t.Fatalf("delayed dial returned %v", err)
	}
}
