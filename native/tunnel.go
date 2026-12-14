package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/tsaddr"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

type tunnelManager struct {
	connectMu  sync.Mutex
	mu         sync.Mutex
	server     *tsnet.Server
	tunnel     *tunnel
	generation int64
}

// Serialize configuration changes, but reject queued calls immediately while
// the previous generation drains. EditPrefs changes routes for the whole server.
func (m *tunnelManager) switchTunnel(build func(replacing bool) (*tunnel, error)) (int64, error) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	m.mu.Lock()
	old := m.tunnel
	m.tunnel = nil
	m.mu.Unlock()
	if old != nil {
		old.stop()
	}

	t, err := build(old != nil)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	t.generation = m.generation
	m.tunnel = t
	return t.generation, nil
}

func (m *tunnelManager) fetch(r request) (reply, error) {
	m.mu.Lock()
	t := m.tunnel
	if t == nil {
		m.mu.Unlock()
		return reply{}, errors.New("Tailscale не подключён")
	}
	if r.Generation == 0 || t.generation != r.Generation {
		m.mu.Unlock()
		return reply{}, errTunnelChanged
	}
	t.inflight.Add(1)
	m.mu.Unlock()
	defer t.inflight.Done()
	return t.fetch(r)
}

func (m *tunnelManager) repair(now time.Time) error {
	m.mu.Lock()
	t := m.tunnel
	if t == nil {
		m.mu.Unlock()
		return errors.New("Сначала подключите Tailscale")
	}
	t.inflight.Add(1)
	m.mu.Unlock()
	defer t.inflight.Done()
	_, err := t.recovery.repair(now, true)
	return err
}

type tunnel struct {
	generation      int64
	private, public *http.Client
	recovery        *recovery
	ctx             context.Context
	cancel          context.CancelFunc
	inflight        sync.WaitGroup
	dials           sync.RWMutex
}

func (t *tunnel) context() context.Context {
	if t.ctx != nil {
		return t.ctx
	}
	return context.Background()
}

func (t *tunnel) stop() {
	if t.cancel != nil {
		t.cancel()
	}
	if t.recovery != nil {
		t.recovery.stop()
	}
	t.closeIdle()
	t.inflight.Wait()
	// net/http may detach an in-progress dial from the request context.
	// Drain those dials before the next generation changes tsnet routes.
	t.dials.Lock()
	defer t.dials.Unlock()
	t.closeIdle()
}

func exitPrefs(id tailcfg.StableNodeID) *ipn.MaskedPrefs {
	return &ipn.MaskedPrefs{
		Prefs:         ipn.Prefs{ExitNodeID: id, RouteAll: false},
		ExitNodeIDSet: true,
		ExitNodeIPSet: true,
		RouteAllSet:   true,
	}
}

func findExit(st *ipnstate.Status, address string) (tailcfg.StableNodeID, error) {
	if address == "" {
		return "", nil
	}
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return "", errors.New("Введите Tailscale IP выходного узла")
	}
	for _, p := range st.Peer {
		if slices.Contains(p.TailscaleIPs, ip) && p.ExitNodeOption && p.Online && p.ID != "" {
			return p.ID, nil
		}
	}
	return "", errors.New("Exit Node недоступен. Проверьте IP, статус и разрешение в Tailscale")
}

func configure(ctx context.Context, s *tsnet.Server, address string) (*tunnel, error) {
	lc, err := s.LocalClient()
	if err != nil {
		return nil, err
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	id, err := findExit(st, address)
	if err != nil {
		return nil, err
	}
	_, err = lc.EditPrefs(ctx, exitPrefs(id))
	if err != nil {
		return nil, err
	}
	tunCtx, cancel := context.WithCancel(context.Background())
	t := &tunnel{ctx: tunCtx, cancel: cancel}
	t.private = t.clientFor(s, true)
	if id != "" {
		// EditPrefs returns before the default route is necessarily installed.
		d := s.Sys().Dialer.Get()
		for {
			status, err := lc.StatusWithoutPeers(ctx)
			if err != nil {
				cancel()
				return nil, err
			}
			exit := status.ExitNodeStatus
			if exit != nil && exit.ID == id && exit.Online && d.UseNetstackForIP(netip.MustParseAddr("1.1.1.1")) {
				break
			}
			select {
			case <-ctx.Done():
				cancel()
				return nil, errors.New("Маршрут через Exit Node не появился")
			case <-time.After(250 * time.Millisecond):
			}
		}
		t.public = t.clientFor(s, false)
	}
	exitIP, _ := netip.ParseAddr(address) // findExit validated non-empty addresses.
	t.recovery = newRecovery(s, t, exitIP)
	return t, nil
}

func allowedIP(ip netip.Addr, private bool) bool {
	ip = ip.Unmap()
	if private {
		return tsaddr.IsTailscaleIP(ip)
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !tsaddr.IsTailscaleIP(ip)
}

var errNoRoute = errors.New("Нет разрешённого маршрута Tailscale")

func dialCandidates(ctx context.Context, ips []netip.Addr, port uint16, private bool,
	routed func(netip.Addr) bool, dial func(context.Context, netip.AddrPort) (net.Conn, error)) (net.Conn, error) {
	lastErr := errNoRoute
	for _, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ip = ip.Unmap()
		if !allowedIP(ip, private) || !routed(ip) {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := dial(attempt, netip.AddrPortFrom(ip, port))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (t *tunnel) bindDial(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		t.dials.RLock()
		defer t.dials.RUnlock()
		if t.context().Err() != nil {
			return nil, errTunnelChanged
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		stop := context.AfterFunc(t.context(), cancel)
		defer stop()
		conn, err := dial(ctx, network, addr)
		if t.context().Err() != nil {
			if conn != nil {
				conn.Close()
			}
			return nil, errTunnelChanged
		}
		return conn, err
	}
}

func (t *tunnel) clientFor(s *tsnet.Server, private bool) *http.Client {
	c := s.HTTPClient()
	c.Timeout = 45 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d := s.Sys().Dialer.Get()
	// Server.Dial can use the host network for unadvertised destinations.
	// Use only the tsnet userspace TCP stack, even if routes disappear.
	c.Transport.(*http.Transport).DialContext = t.bindDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		host, service, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.ParseUint(service, 10, 16)
		if err != nil {
			return nil, err
		}
		ips, err := s.LookupIP(ctx, "ip"+strings.TrimPrefix(network, "tcp"), host)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, &net.DNSError{Name: host, Err: err.Error()}
		}
		return dialCandidates(ctx, ips, uint16(port), private, d.UseNetstackForIP, d.NetstackDialTCP)
	})
	return c
}

type request struct {
	Method, URL string
	Headers     map[string]string
	Body        []byte
	Private     bool
	Generation  int64
}

type reply struct {
	Status  int
	Headers http.Header
	Body    []byte `json:"-"`
	Error   string `json:",omitempty"`
}

const (
	maxResponse = 16 << 20
	chunkSize   = 2 << 20
)

// WebView2 requires the whole response before completing its deferral.
// Bound open ranges, preserving explicit media segments that fit in memory.
func videoRange(value string) string {
	start, end, ok := strings.Cut(strings.TrimPrefix(value, "bytes="), "-")
	if !ok || !strings.HasPrefix(value, "bytes=") {
		return value
	}
	first, err := strconv.ParseUint(start, 10, 63)
	if err != nil {
		return value
	}
	last := first + chunkSize - 1
	if end != "" {
		n, err := strconv.ParseUint(end, 10, 63)
		if err != nil || n < first+maxResponse {
			return value
		}
	}
	return fmt.Sprintf("bytes=%d-%d", first, last)
}

// Never expose raw transport errors, which may contain a signed URL.
func connectionError(host string, err error) error {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var timeout net.Error
	reason := "Ошибка соединения"
	switch {
	case errors.Is(err, errNoRoute):
		return errNoRoute
	case errors.As(err, &dns):
		reason = "Ошибка DNS"
	case errors.As(err, &cert):
		reason = "Ошибка проверки сертификата TLS"
	case errors.As(err, &timeout) && timeout.Timeout():
		reason = "Истекло время ожидания"
	}
	return fmt.Errorf("%s (%s через Tailscale)", reason, host)
}

func (t *tunnel) fetch(r request) (reply, error) {
	if t.context().Err() != nil {
		return reply{}, errTunnelChanged
	}
	client := t.public
	if r.Private {
		client = t.private
	}
	if client == nil {
		return reply{}, errors.New("Для интернета через Tailscale укажите Exit Node")
	}
	var body io.Reader
	if len(r.Body) > 0 {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(t.context(), r.Method, r.URL, body)
	if err != nil || req.URL.User != nil || req.URL.Hostname() == "" ||
		(req.URL.Scheme != "https" && req.URL.Scheme != "http") || req.Method == "CONNECT" {
		return reply{}, errors.New("Недопустимый HTTP-запрос")
	}
	for k, v := range r.Headers {
		switch http.CanonicalHeaderKey(k) {
		case "Host", "Content-Length", "Connection", "Transfer-Encoding", "Proxy-Authorization", "Accept-Encoding":
			continue
		case "Range":
			v = videoRange(v)
		}
		req.Header.Set(k, v)
	}
	started := time.Now()
	out, err := readResponse(client, req)
	if t.context().Err() != nil {
		return reply{}, errTunnelChanged
	}
	if err != nil && !r.Private && t.recovery != nil && canRetry(req, err) {
		retry, failure := t.recovery.repair(started, false)
		if failure != nil {
			return reply{}, failure
		}
		if retry {
			if t.context().Err() != nil {
				return reply{}, errTunnelChanged
			}
			out, err = readResponse(client, req.Clone(req.Context()))
			if t.context().Err() != nil {
				return reply{}, errTunnelChanged
			}
		}
	}
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return reply{}, err
		}
		return reply{}, connectionError(req.URL.Hostname(), err)
	}
	return out, nil
}

var errTooLarge = errors.New("Ответ больше 16 МиБ. Сервер должен поддерживать загрузку частями")

func readResponse(client *http.Client, req *http.Request) (reply, error) {
	res, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return reply{}, err
	}
	if len(body) > maxResponse {
		return reply{}, errTooLarge
	}
	res.Header.Del("Alt-Svc")
	res.Header.Del("Connection")
	res.Header.Del("Transfer-Encoding")
	return reply{Status: res.StatusCode, Headers: res.Header, Body: body}, nil
}
