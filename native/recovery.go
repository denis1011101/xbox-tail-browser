package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

var (
	errUnavailable   = errors.New("Exit Node не отвечает. Проверьте узел и сеть Xbox. Если нет интернета, переподключите Wi-Fi в настройках консоли")
	errTunnelChanged = errors.New("Подключение Tailscale изменилось")
)

// One recovery cycle per tunnel. Concurrent video requests must not each
// reset the transport or start another round of probes.
type recovery struct {
	mu        sync.Mutex
	ctx       context.Context
	nextCheck time.Time
	recovered time.Time
	lastErr   error
	stopped   bool
	probe     func(context.Context) bool
	reset     func()
}

func refreshNetwork(s *tsnet.Server) {
	sys := s.Sys()
	sys.NetMon.Get().Poll()
	sock := sys.MagicSock.Get()
	sock.Rebind()
	sock.ReSTUN("browser-network-recovery")
}

func newRecovery(s *tsnet.Server, t *tunnel, exit netip.Addr) *recovery {
	r := &recovery{
		ctx: t.context(),
		reset: func() {
			t.closeIdle()
			refreshNetwork(s)
		},
	}
	if exit.IsValid() {
		r.probe = func(ctx context.Context) bool {
			lc, err := s.LocalClient()
			if err != nil {
				return false
			}
			result, err := lc.Ping(ctx, exit, tailcfg.PingDisco)
			return err == nil && result != nil && result.Err == ""
		}
	}
	return r
}

func (t *tunnel) closeIdle() {
	if t.private != nil {
		t.private.CloseIdleConnections()
	}
	if t.public != nil {
		t.public.CloseIdleConnections()
	}
}

func (r *recovery) context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}

func (r *recovery) isStopped() bool {
	return r.stopped || r.context().Err() != nil
}

func (r *recovery) stop() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

func (r *recovery) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.context().Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *recovery) reachable() bool {
	ctx, cancel := context.WithTimeout(r.context(), 2*time.Second)
	defer cancel()
	return r.probe(ctx)
}

// Retry reads interrupted by a confirmed outage once the peer responds again.
// A manual reset also works without an exit node, with no external probes.
func (r *recovery) repair(started time.Time, manual bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isStopped() {
		return false, errTunnelChanged
	}
	if !manual {
		if r.probe == nil {
			return false, nil
		}
		if time.Now().Before(r.nextCheck) {
			return r.recovered.After(started) && r.lastErr == nil, r.lastErr
		}
		if r.reachable() {
			if r.isStopped() {
				return false, errTunnelChanged
			}
			r.nextCheck, r.lastErr = time.Now().Add(3*time.Second), nil
			return r.recovered.After(started), nil
		}
		if r.isStopped() || !r.sleep(500*time.Millisecond) {
			return false, errTunnelChanged
		}
		if r.reachable() {
			if r.isStopped() {
				return false, errTunnelChanged
			}
			r.recovered, r.lastErr = time.Now(), nil
			r.nextCheck = r.recovered.Add(3 * time.Second)
			return true, nil
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if r.isStopped() {
			return false, errTunnelChanged
		}
		r.reset()
		if r.probe != nil {
			if !r.sleep(2 * time.Second) {
				return false, errTunnelChanged
			}
			if !r.reachable() {
				if r.isStopped() {
					return false, errTunnelChanged
				}
				continue
			}
		}
		if r.isStopped() {
			return false, errTunnelChanged
		}
		r.recovered, r.lastErr = time.Now(), nil
		r.nextCheck = r.recovered.Add(30 * time.Second)
		return true, nil
	}
	if r.isStopped() {
		return false, errTunnelChanged
	}
	r.nextCheck, r.lastErr = time.Now().Add(30*time.Second), errUnavailable
	return false, errUnavailable
}

func canRetry(req *http.Request, err error) bool {
	if (req.Method != http.MethodGet && req.Method != http.MethodHead) || req.ContentLength != 0 {
		return false
	}
	var cert *tls.CertificateVerificationError
	var dns *net.DNSError
	var op *net.OpError
	var timeout net.Error
	if errors.As(err, &cert) || errors.Is(err, context.Canceled) {
		return false
	}
	return errors.As(err, &op) || errors.As(err, &dns) || errors.Is(err, errNoRoute) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || (errors.As(err, &timeout) && timeout.Timeout())
}
