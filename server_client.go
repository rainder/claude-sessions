package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	localServerHost    = "127.0.0.1"
	localServerPort    = 8765
	localServerTimeout = 750 * time.Millisecond
	// listSessionsServerTimeout is the budget for one GET /sessions from
	// list-sessions. The TUI's 750ms budget is a paint tick. This command
	// can wait for one collect inside the long-lived service. A miss falls
	// back to a local collect that does not scan cost logs.
	listSessionsServerTimeout = 15 * time.Second
)

// localServiceDialTimeout caps the connect check before the Tailscale leg.
// The address is this host's own, so a listening service accepts in well
// under a millisecond.
const localServiceDialTimeout = 250 * time.Millisecond

// errNoLocalService: nothing accepted a connection at this host's Tailscale
// address.
var errNoLocalService = errors.New("no service listening")

// localServiceDial is one TCP connect to addr, closed at once. TestMain
// replaces it so tests with made-up Tailscale addresses never dial.
var localServiceDial = localServiceDialReal

func localServiceDialReal(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, localServiceDialTimeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

var (
	// Test seams let local fallback behavior be exercised without a running
	// Tailscale daemon or any network listener.
	localServerRequestAttempt = serverRequestAttempt
	localTailscaleIPv4        = tailscaleIPv4Context
)

func sessionServerConfig(host string) (ServerConfig, error) {
	if host != "" {
		srv, ok := LookupServer(host)
		if !ok {
			return ServerConfig{}, fmt.Errorf("unknown server: %s", host)
		}
		return srv, nil
	}
	token, err := loadOrCreateToken()
	if err != nil {
		return ServerConfig{}, err
	}
	return ServerConfig{
		Host:  localServerHost,
		Port:  localServerPort,
		Token: token,
	}, nil
}

// localServerRequestWithTimeout tries loopback first. It falls back to this
// host's Tailscale IPv4 only when the loopback transport did not receive an HTTP
// response, and both attempts share one operation deadline.
func localServerRequestWithTimeout(srv ServerConfig, path, method string, body []byte, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	data, responseReceived, err := localServerRequestAttempt(ctx, srv, path, method, body)
	if err == nil || responseReceived {
		return data, err
	}

	tailscaleHost := localTailscaleIPv4(ctx)
	if tailscaleHost == "" {
		return data, err
	}
	fallback := srv
	fallback.Host = tailscaleHost
	data, _, err = localServerRequestAttempt(ctx, fallback, path, method, body)
	return data, err
}

func parseServerSessions(data []byte) ([]Session, error) {
	var response struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("bad response: %w", err)
	}
	return response.Sessions, nil
}

func fetchSessionsFromServer(
	srv ServerConfig,
	timeout time.Duration,
) ([]Session, error) {
	data, err := serverRequestWithTimeout(
		srv,
		"/sessions",
		http.MethodGet,
		nil,
		timeout,
	)
	if err != nil {
		return nil, err
	}
	return parseServerSessions(data)
}

// fetchLocalServerSessions is the TUI's GET /sessions to this host's
// service. It uses the list-sessions rule (localServiceGetSessions): a 404 on
// loopback is the paste-only listener a --bind tailscale service leaves
// there, so it retries on the Tailscale address. Before this, the TUI took
// that 404 as "no service" and fell back to an in-process CollectLocal,
// whose cold cost scan of every live transcript held the first frame for
// seconds. The host that answered is remembered so later refreshes skip the
// loopback miss and the `tailscale ip` exec; any failure forgets it.
//
// A fresh Tailscale retry that fails turns the Tailscale leg off for
// localTailscaleBackoff: later refreshes try loopback only (a refusal there
// costs about a millisecond, so a service that starts is still found at
// once). It runs every interval on the TUI's LocalHub, and a failing
// Tailscale leg costs up to the localServiceDial cap each time.
func fetchLocalServerSessions() ([]Session, error) {
	now := localSessionsNow()
	localSessionsHost.Lock()
	start := localSessionsHost.host
	tryTailscale := start != "" || !now.Before(localSessionsHost.tailscaleSkipUntil)
	localSessionsHost.Unlock()
	data, host, err := localServiceGetSessions(localServerTimeout, start, tryTailscale)
	localSessionsHost.Lock()
	if err != nil {
		localSessionsHost.host = ""
		if start == "" && host != "" && host != localServerHost {
			localSessionsHost.tailscaleSkipUntil = now.Add(localTailscaleBackoff)
		}
	} else {
		localSessionsHost.host = host
	}
	localSessionsHost.Unlock()
	if err != nil {
		return nil, err
	}
	return parseServerSessions(data)
}

// localSessionsHost is the service address that last answered the TUI's
// GET /sessions ("" = start at loopback).
var localSessionsHost struct {
	sync.Mutex
	host               string
	tailscaleSkipUntil time.Time
}

// localTailscaleBackoff is how long the TUI skips the Tailscale leg after a
// fresh retry there failed. localSessionsNow is the clock, a test seam.
const localTailscaleBackoff = 5 * time.Minute

var localSessionsNow = time.Now

// localServiceGetSessions is one GET /sessions against this host's service
// under tryLocalService's retry rule. start, when set, replaces loopback as
// the first host tried. tryTailscale false skips the Tailscale retry. It
// returns the body and the host that answered, or on failure the host tried
// last.
func localServiceGetSessions(timeout time.Duration, start string, tryTailscale bool) ([]byte, string, error) {
	srv, err := listSessionsServiceConfig()
	if err != nil {
		return nil, "", err
	}
	if start != "" {
		srv.Host = start
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var data []byte
	tailscale := listSessionsTailscaleIPv4
	if !tryTailscale {
		tailscale = func(context.Context) string { return "" }
	}
	used, _, err := tryLocalService(ctx, srv, tailscale,
		func(ctx context.Context, srv ServerConfig) (int, error) {
			var status int
			var err error
			data, status, err = listSessionsAttempt(ctx, srv)
			return status, err
		})
	if err != nil {
		return nil, used.Host, err
	}
	return data, used.Host, nil
}

func collectClientLocalWith(
	serverFetch, directCollect func() ([]Session, error),
) ([]Session, error) {
	if sessions, err := serverFetch(); err == nil {
		return sessions, nil
	}
	return directCollect()
}

func collectClientLocal() ([]Session, error) {
	return collectClientLocalWith(fetchLocalServerSessions, CollectLocal)
}

// listSessionsFromService is what list-sessions calls for this host's rows.
// Tests replace it. A real call would read the developer's own service and
// hide the temp-home session files the command tests set up. TestMain
// installs a miss so those tests stay on the local fallback.
var listSessionsFromService = fetchListSessionsFromService

// listSessionsServiceConfig reads the existing server token. It does not
// create one: a missing token means there is no service to ask.
var listSessionsServiceConfig = localServiceConfig

// localServiceConfig names this host's own service on loopback with the
// token already on disk. It does not create a token: a missing one means
// there is no service to ask.
func localServiceConfig() (ServerConfig, error) {
	tok, err := readServerToken()
	if err != nil {
		return ServerConfig{}, err
	}
	return ServerConfig{Host: localServerHost, Port: localServerPort, Token: tok}, nil
}

// tryLocalService runs attempt against srv, then against this host's
// Tailscale address when the loopback answer says the service may live
// there. A --bind tailscale service answers loopback only for
// /paste-request, so a status of 0 or 404 there retries; the retry is
// skipped after a timeout (the deadline is spent), when tailscale yields no
// address, and when that address is the host just tried. attempt returns the
// HTTP status (0 when no response arrived). The result is the config that
// was last tried (its Host is the host that answered), that status and error.
//
// The Tailscale leg first checks that something accepts a connection there
// (localServiceDial). macOS drops a SYN to its own Tailscale address on a
// closed port rather than refusing it, so with no service an HTTP attempt
// hung for the caller's whole budget (15s for list-sessions), and its
// timeout read as "service there but slow". A failed check is
// errNoLocalService, which is not a timeout.
func tryLocalService(ctx context.Context, srv ServerConfig, tailscale func(context.Context) string,
	attempt func(context.Context, ServerConfig) (int, error)) (ServerConfig, int, error) {
	status, err := attempt(ctx, srv)
	if err != nil && (status == 0 || status == http.StatusNotFound) && !isTimeoutErr(err) {
		if ts := tailscale(ctx); ts != "" && ts != srv.Host {
			srv.Host = ts
			if derr := localServiceDial(ctx, hostPort(srv.Host, srv.Port)); derr != nil {
				// The caller's own budget ran out during the check: that is
				// a timeout, not proof that nothing listens.
				if cerr := ctx.Err(); cerr != nil {
					return srv, 0, cerr
				}
				return srv, 0, fmt.Errorf("%s: %w", hostPort(srv.Host, srv.Port), errNoLocalService)
			}
			status, err = attempt(ctx, srv)
		}
	}
	return srv, status, err
}

// listSessionsAttempt is one GET /sessions. status is the HTTP status when
// a response arrived, and 0 when none did.
var listSessionsAttempt = doListSessionsAttempt

// listSessionsTailscaleIPv4 resolves this host's Tailscale address. Tests
// replace it so the 404 retry does not run the real tailscale binary.
var listSessionsTailscaleIPv4 = tailscaleIPv4Context

func doListSessionsAttempt(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
	u := fmt.Sprintf("http://%s/sessions", hostPort(srv.Host, srv.Port))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+srv.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return data, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

// fetchListSessionsFromService asks the local service for this host's rows.
// Loopback is first. A 404 there is the paste-only listener a
// --bind tailscale service leaves on 127.0.0.1, so that status retries on
// this host's Tailscale address. The usage command uses the same rule.
// A timeout does not retry: the deadline is already spent.
//
// ok is false when no usable answer comes back (no token, unreachable,
// 401, 404 on both, timeout, 5xx, or a body that is not JSON). The caller
// then lists this host without reading cost logs.
func fetchListSessionsFromService() (sessions []Session, usage HostUsage, ok bool) {
	data, _, err := localServiceGetSessions(listSessionsServerTimeout, "", true)
	if err != nil {
		return nil, HostUsage{}, false
	}
	var resp struct {
		HostUsage HostUsage `json:"hostUsage"`
		Sessions  []Session `json:"sessions"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return nil, HostUsage{}, false
	}
	if resp.Sessions == nil {
		resp.Sessions = []Session{}
	}
	return resp.Sessions, resp.HostUsage, true
}
