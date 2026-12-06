package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func serverConfigForURL(t *testing.T, rawURL, token string) ServerConfig {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	host, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return ServerConfig{Host: host, Port: port, Token: token}
}

func TestCollectClientLocalPrefersServerAndFallsBack(t *testing.T) {
	serverRows := []Session{{PID: 1, SessionID: "server", Disabled: true}}
	directRows := []Session{{PID: 2, SessionID: "direct"}}

	got, err := collectClientLocalWith(
		func() ([]Session, error) { return serverRows, nil },
		func() ([]Session, error) {
			t.Fatal("direct collector called after server success")
			return nil, nil
		},
	)
	if err != nil || len(got) != 1 || got[0].SessionID != "server" || !got[0].Disabled {
		t.Fatalf("server result = (%#v, %v)", got, err)
	}

	got, err = collectClientLocalWith(
		func() ([]Session, error) { return nil, errors.New("server down") },
		func() ([]Session, error) { return directRows, nil },
	)
	if err != nil || len(got) != 1 || got[0].SessionID != "direct" || got[0].Disabled {
		t.Fatalf("fallback result = (%#v, %v)", got, err)
	}

	directErr := errors.New("direct collection failed")
	got, err = collectClientLocalWith(
		func() ([]Session, error) { return nil, errors.New("server down") },
		func() ([]Session, error) { return nil, directErr },
	)
	if got != nil || !errors.Is(err, directErr) {
		t.Fatalf("double failure = (%#v, %v), want direct collector error", got, err)
	}
}

func TestSessionServerConfigUsesLocalAndRemoteEndpoints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	local, err := sessionServerConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if local.Host != "127.0.0.1" || local.Port != 8765 || local.Token == "" {
		t.Fatalf("local config = %#v", local)
	}
	if localServerTimeout != 750*time.Millisecond {
		t.Fatalf("local timeout = %s, want 750ms", localServerTimeout)
	}

	writeServerYAML(t, home, "orca", "10.0.0.8", "9876", "remote-secret")
	remote, err := sessionServerConfig("orca")
	if err != nil {
		t.Fatal(err)
	}
	if remote.Name != "orca" || remote.Host != "10.0.0.8" ||
		remote.Port != 9876 || remote.Token != "remote-secret" {
		t.Fatalf("remote config = %#v", remote)
	}
	if _, err := sessionServerConfig("missing"); err == nil ||
		!strings.Contains(err.Error(), "unknown server: missing") {
		t.Fatalf("missing remote error = %v", err)
	}
}

func TestFetchSessionsFromServerHonorsBoundedTimeout(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer backend.Close()

	started := time.Now()
	_, err := fetchSessionsFromServer(
		serverConfigForURL(t, backend.URL, "secret"),
		25*time.Millisecond,
	)
	if err == nil {
		t.Fatal("slow server request unexpectedly succeeded")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("bounded request took %s", elapsed)
	}
}

func stubLocalServerFallback(
	t *testing.T,
	request func(context.Context, ServerConfig, string, string, []byte) ([]byte, bool, error),
	resolve func(context.Context) string,
) {
	t.Helper()
	previousRequest := localServerRequestAttempt
	previousResolve := localTailscaleIPv4
	localServerRequestAttempt = request
	localTailscaleIPv4 = resolve
	t.Cleanup(func() {
		localServerRequestAttempt = previousRequest
		localTailscaleIPv4 = previousResolve
	})
}

func TestLocalServerRequestLoopbackSuccessSkipsTailscale(t *testing.T) {
	var attempts []ServerConfig
	stubLocalServerFallback(t,
		func(_ context.Context, srv ServerConfig, path, method string, body []byte) ([]byte, bool, error) {
			attempts = append(attempts, srv)
			if path != "/sessions" || method != http.MethodGet || body != nil {
				t.Fatalf("request = (%q, %q, %q)", path, method, body)
			}
			return []byte(`{"sessions":[]}`), true, nil
		},
		func(context.Context) string {
			t.Fatal("Tailscale resolved after loopback success")
			return ""
		},
	)

	srv := ServerConfig{Host: localServerHost, Port: localServerPort, Token: "secret"}
	got, err := localServerRequestWithTimeout(srv, "/sessions", http.MethodGet, nil, localServerTimeout)
	if err != nil || string(got) != `{"sessions":[]}` {
		t.Fatalf("request = (%q, %v)", got, err)
	}
	if len(attempts) != 1 || attempts[0] != srv {
		t.Fatalf("attempts = %#v, want only loopback %#v", attempts, srv)
	}
}

func TestLocalServerRequestRetriesTailscaleAfterResponseLessFailure(t *testing.T) {
	loopbackErr := errors.New("connection refused")
	srv := ServerConfig{Host: localServerHost, Port: localServerPort, Token: "secret"}
	var deadlines []time.Time
	var resolvedDeadline time.Time
	var attempts []ServerConfig
	stubLocalServerFallback(t,
		func(ctx context.Context, attempt ServerConfig, path, method string, body []byte) ([]byte, bool, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("request context has no deadline")
			}
			deadlines = append(deadlines, deadline)
			attempts = append(attempts, attempt)
			if attempt.Host == localServerHost {
				return nil, false, loopbackErr
			}
			if attempt.Host != "100.64.0.5" || attempt.Port != localServerPort || attempt.Token != srv.Token ||
				path != "/sessions/42/kill" || method != http.MethodPost || string(body) != `{"y":true}` {
				t.Fatalf("fallback request = (%#v, %q, %q, %q)", attempt, path, method, body)
			}
			return []byte(`{"ok":true}`), true, nil
		},
		func(ctx context.Context) string {
			var ok bool
			resolvedDeadline, ok = ctx.Deadline()
			if !ok {
				t.Fatal("resolver context has no deadline")
			}
			return "100.64.0.5"
		},
	)

	got, err := localServerRequestWithTimeout(srv, "/sessions/42/kill", http.MethodPost, []byte(`{"y":true}`), localServerTimeout)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("request = (%q, %v)", got, err)
	}
	if len(attempts) != 2 || attempts[0].Host != localServerHost || attempts[1].Host != "100.64.0.5" {
		t.Fatalf("attempts = %#v", attempts)
	}
	if len(deadlines) != 2 || !deadlines[0].Equal(resolvedDeadline) || !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("deadlines = %#v resolver=%s; want one shared operation deadline", deadlines, resolvedDeadline)
	}
}

func TestLocalServerRequestDoesNotRetryAfterResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "HTTP status error", err: errors.New("HTTP 404: session ended")},
		{name: "body read error", err: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubLocalServerFallback(t,
				func(context.Context, ServerConfig, string, string, []byte) ([]byte, bool, error) {
					return nil, true, tc.err
				},
				func(context.Context) string {
					t.Fatal("Tailscale resolved after HTTP response")
					return ""
				},
			)

			_, err := localServerRequestWithTimeout(
				ServerConfig{Host: localServerHost, Port: localServerPort},
				"/sessions",
				http.MethodGet,
				nil,
				localServerTimeout,
			)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
		})
	}
}

func TestFetchLocalServerSessionsFallsBackToDirectCollectionAfterBothEndpointsFail(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	resetLocalSessionsHost(t)
	listSessionsTailscaleIPv4 = func(context.Context) string { return "100.64.0.5" }
	attempts := 0
	listSessionsAttempt = func(context.Context, ServerConfig) ([]byte, int, error) {
		attempts++
		return nil, 0, errors.New("unreachable")
	}

	directRows := []Session{{PID: 1, SessionID: "direct"}}
	got, err := collectClientLocalWith(fetchLocalServerSessions, func() ([]Session, error) {
		return directRows, nil
	})
	if err != nil || len(got) != 1 || got[0].SessionID != "direct" {
		t.Fatalf("result = (%#v, %v)", got, err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want loopback and Tailscale", attempts)
	}
}

func resetLocalSessionsHost(t *testing.T) {
	t.Helper()
	reset := func() {
		localSessionsHost.Lock()
		localSessionsHost.host = ""
		localSessionsHost.tailscaleSkipUntil = time.Time{}
		localSessionsHost.Unlock()
	}
	reset()
	prevNow := localSessionsNow
	t.Cleanup(func() {
		reset()
		localSessionsNow = prevNow
	})
}

// With no service on this host (loopback refuses), the Tailscale retry can
// hang until the deadline: macOS drops a SYN to its own Tailscale address on a
// closed port instead of refusing it. The TUI runs this fetch on its input
// loop every refresh, so each miss froze the keys for the whole 750ms budget.
// After a fresh Tailscale retry fails, later refreshes try loopback only
// until the backoff ends, then try Tailscale again.
func TestFetchLocalServerSessionsBacksOffTailscaleAfterFailure(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	resetLocalSessionsHost(t)
	now := time.Unix(1_000_000, 0)
	localSessionsNow = func() time.Time { return now }
	lookups := 0
	listSessionsTailscaleIPv4 = func(context.Context) string { lookups++; return "100.64.0.5" }
	var hosts []string
	listSessionsAttempt = func(_ context.Context, srv ServerConfig) ([]byte, int, error) {
		hosts = append(hosts, srv.Host)
		if srv.Host == "127.0.0.1" {
			return nil, 0, errors.New("connection refused")
		}
		return nil, 0, context.DeadlineExceeded
	}

	for i := 0; i < 3; i++ {
		if _, err := fetchLocalServerSessions(); err == nil {
			t.Fatalf("call %d succeeded with no service", i)
		}
		now = now.Add(2 * time.Second)
	}
	if want := []string{"127.0.0.1", "100.64.0.5", "127.0.0.1", "127.0.0.1"}; fmt.Sprint(hosts) != fmt.Sprint(want) {
		t.Fatalf("hosts = %v, want %v (Tailscale skipped while backing off)", hosts, want)
	}
	if lookups != 1 {
		t.Fatalf("tailscale lookups = %d, want 1", lookups)
	}

	now = now.Add(localTailscaleBackoff)
	hosts = nil
	_, _ = fetchLocalServerSessions()
	if want := []string{"127.0.0.1", "100.64.0.5"}; fmt.Sprint(hosts) != fmt.Sprint(want) {
		t.Fatalf("hosts after backoff = %v, want %v", hosts, want)
	}
}

// A --bind tailscale service answers loopback 404 for /sessions. The TUI must
// retry on the Tailscale address (not fall back to a cold in-process collect),
// then remember that address so later refreshes skip the loopback miss and the
// tailscale exec. A failure forgets it and the next refresh starts at loopback.
func TestFetchLocalServerSessionsRetriesTailscaleAndRemembersHost(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	resetLocalSessionsHost(t)
	lookups := 0
	listSessionsTailscaleIPv4 = func(context.Context) string { lookups++; return "100.80.11.125" }
	var hosts []string
	down := false
	listSessionsAttempt = func(_ context.Context, srv ServerConfig) ([]byte, int, error) {
		hosts = append(hosts, srv.Host)
		if srv.Host == "127.0.0.1" {
			return []byte("missing"), http.StatusNotFound, fmt.Errorf("HTTP %d", http.StatusNotFound)
		}
		if down {
			return nil, 0, errors.New("connection refused")
		}
		return []byte(`{"sessions":[{"pid":7,"sessionId":"svc"}]}`), http.StatusOK, nil
	}

	for i := 0; i < 2; i++ {
		got, err := collectClientLocalWith(fetchLocalServerSessions, func() ([]Session, error) {
			t.Fatal("direct collect ran although the service answered on Tailscale")
			return nil, nil
		})
		if err != nil || len(got) != 1 || got[0].SessionID != "svc" {
			t.Fatalf("call %d result = (%#v, %v)", i, got, err)
		}
	}
	if want := []string{"127.0.0.1", "100.80.11.125", "100.80.11.125"}; fmt.Sprint(hosts) != fmt.Sprint(want) {
		t.Fatalf("hosts = %v, want %v", hosts, want)
	}
	if lookups != 1 {
		t.Fatalf("tailscale lookups = %d, want 1 (second refresh reuses the host)", lookups)
	}

	down = true
	hosts = nil
	if _, err := fetchLocalServerSessions(); err == nil {
		t.Fatal("fetch succeeded with the service down")
	}
	down = false
	hosts = nil
	if _, err := fetchLocalServerSessions(); err != nil {
		t.Fatalf("fetch after recovery: %v", err)
	}
	if len(hosts) == 0 || hosts[0] != "127.0.0.1" {
		t.Fatalf("hosts after a failure = %v, want a fresh start at loopback", hosts)
	}
}

func TestServerRequestAttemptReportsBodyReadAsResponseReceived(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nx")
		if err := rw.Flush(); err != nil {
			t.Fatal(err)
		}
	}))
	defer backend.Close()

	_, responseReceived, err := serverRequestAttempt(
		context.Background(),
		serverConfigForURL(t, backend.URL, "secret"),
		"/sessions",
		http.MethodGet,
		nil,
	)
	if !responseReceived {
		t.Fatal("responseReceived = false after HTTP headers")
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want unexpected EOF", err)
	}
}

// withListSessionsSeams restores the list-sessions fetch seams. A test that
// leaves one swapped would send the next test at the live service.
func withListSessionsSeams(t *testing.T) {
	t.Helper()
	prevCfg := listSessionsServiceConfig
	prevTS := listSessionsTailscaleIPv4
	prevAttempt := listSessionsAttempt
	t.Cleanup(func() {
		listSessionsServiceConfig = prevCfg
		listSessionsTailscaleIPv4 = prevTS
		listSessionsAttempt = prevAttempt
	})
}

func stubListSessionsLoopback(t *testing.T) {
	t.Helper()
	listSessionsServiceConfig = func() (ServerConfig, error) {
		return ServerConfig{Host: "127.0.0.1", Port: 8765, Token: "t"}, nil
	}
	listSessionsTailscaleIPv4 = func(context.Context) string {
		t.Fatal("tailscale lookup was not expected")
		return ""
	}
}

func TestFetchListSessionsRetriesTailscaleAfterLoopback404(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	var hosts []string
	listSessionsTailscaleIPv4 = func(context.Context) string { return "100.80.11.125" }
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		hosts = append(hosts, srv.Host)
		if srv.Host == "127.0.0.1" {
			return []byte("missing"), http.StatusNotFound, fmt.Errorf("HTTP %d", http.StatusNotFound)
		}
		body := `{"sessions":[{"pid":7,"sessionId":"svc","costUsd":1.5}],"hostUsage":{"numCPU":4}}`
		return []byte(body), http.StatusOK, nil
	}

	sessions, usage, ok := fetchListSessionsFromService()
	if !ok {
		t.Fatal("ok = false, want a Tailscale answer")
	}
	if len(sessions) != 1 || sessions[0].SessionID != "svc" || sessions[0].CostUSD != 1.5 {
		t.Fatalf("sessions = %+v, want svc at cost 1.5", sessions)
	}
	if usage.NumCPU != 4 {
		t.Fatalf("numCPU = %d, want 4", usage.NumCPU)
	}
	if len(hosts) != 2 || hosts[0] != "127.0.0.1" || hosts[1] != "100.80.11.125" {
		t.Fatalf("hosts = %v, want loopback then Tailscale", hosts)
	}
}

func TestFetchListSessionsDoesNotRetryOn401(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	attempts := 0
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		attempts++
		return []byte("no"), http.StatusUnauthorized, fmt.Errorf("HTTP %d", http.StatusUnauthorized)
	}

	_, _, ok := fetchListSessionsFromService()
	if ok {
		t.Fatal("ok = true on 401")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestFetchListSessionsRetriesTailscaleAfterConnectionError(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	var hosts []string
	listSessionsTailscaleIPv4 = func(context.Context) string { return "100.80.11.125" }
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		hosts = append(hosts, srv.Host)
		if srv.Host == "127.0.0.1" {
			return nil, 0, fmt.Errorf("connection refused")
		}
		return []byte(`{"sessions":[{"pid":7,"sessionId":"svc"}]}`), http.StatusOK, nil
	}

	sessions, _, ok := fetchListSessionsFromService()
	if !ok || len(sessions) != 1 || sessions[0].SessionID != "svc" {
		t.Fatalf("result = (%+v, %v), want svc", sessions, ok)
	}
	if len(hosts) != 2 || hosts[0] != "127.0.0.1" || hosts[1] != "100.80.11.125" {
		t.Fatalf("hosts = %v, want loopback then Tailscale", hosts)
	}
}

func TestFetchListSessionsDoesNotRetryOnTimeout(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	attempts := 0
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		attempts++
		return nil, 0, context.DeadlineExceeded
	}

	_, _, ok := fetchListSessionsFromService()
	if ok {
		t.Fatal("ok = true on timeout")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestFetchListSessionsRejectsBadJSON(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		return []byte("{"), http.StatusOK, nil
	}

	_, _, ok := fetchListSessionsFromService()
	if ok {
		t.Fatal("ok = true on a body that is not JSON")
	}
}

func TestFetchListSessionsEmptySessionsIsSlice(t *testing.T) {
	withListSessionsSeams(t)
	stubListSessionsLoopback(t)
	listSessionsAttempt = func(ctx context.Context, srv ServerConfig) ([]byte, int, error) {
		return []byte(`{"hostUsage":{"numCPU":2}}`), http.StatusOK, nil
	}

	sessions, usage, ok := fetchListSessionsFromService()
	if !ok {
		t.Fatal("ok = false")
	}
	if sessions == nil || len(sessions) != 0 {
		t.Fatalf("sessions = %#v, want an empty slice", sessions)
	}
	if usage.NumCPU != 2 {
		t.Fatalf("numCPU = %d, want 2", usage.NumCPU)
	}
}

// Nothing listening at the Tailscale address: no HTTP attempt there, and the
// error is errNoLocalService, not a timeout (usage numbers read a timeout as
// "service busy, serve disk only").
func TestTryLocalServiceSkipsTailscaleWhenNothingListens(t *testing.T) {
	prev := localServiceDial
	t.Cleanup(func() { localServiceDial = prev })
	var dialed string
	localServiceDial = func(_ context.Context, addr string) error {
		dialed = addr
		return context.DeadlineExceeded
	}
	var tried []string
	srv, status, err := tryLocalService(context.Background(),
		ServerConfig{Host: "127.0.0.1", Port: 8765},
		func(context.Context) string { return "100.64.0.1" },
		func(_ context.Context, s ServerConfig) (int, error) {
			tried = append(tried, s.Host)
			return 0, errors.New("refused")
		})
	if fmt.Sprint(tried) != "[127.0.0.1]" {
		t.Fatalf("hosts tried = %v, want loopback only", tried)
	}
	if dialed != "100.64.0.1:8765" {
		t.Fatalf("dialed %q", dialed)
	}
	if srv.Host != "100.64.0.1" || status != 0 || !errors.Is(err, errNoLocalService) || isTimeoutErr(err) {
		t.Fatalf("got (%q, %d, %v)", srv.Host, status, err)
	}
}

// The real connect check against a closed port on loopback fails, and against
// a listener succeeds.
func TestLocalServiceDialReal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	dial := localServiceDialReal
	if err := dial(context.Background(), addr); err != nil {
		t.Fatalf("dial listener: %v", err)
	}
	ln.Close()
	if err := dial(context.Background(), addr); err == nil {
		t.Fatal("dial closed port succeeded")
	}
}

func TestTryLocalService(t *testing.T) {
	timeoutErr := fmt.Errorf("dial: %w", context.DeadlineExceeded)
	cases := []struct {
		name      string
		status    int
		err       error
		tailscale string
		want      []string
	}{
		{"200", 200, nil, "100.64.0.1", []string{"127.0.0.1"}},
		{"no response", 0, errors.New("refused"), "100.64.0.1", []string{"127.0.0.1", "100.64.0.1"}},
		{"404", 404, errors.New("HTTP 404"), "100.64.0.1", []string{"127.0.0.1", "100.64.0.1"}},
		{"401", 401, errors.New("HTTP 401"), "100.64.0.1", []string{"127.0.0.1"}},
		{"500", 500, errors.New("HTTP 500"), "100.64.0.1", []string{"127.0.0.1"}},
		{"timeout", 0, timeoutErr, "100.64.0.1", []string{"127.0.0.1"}},
		{"no tailscale address", 0, errors.New("refused"), "", []string{"127.0.0.1"}},
		{"tailscale is loopback", 0, errors.New("refused"), "127.0.0.1", []string{"127.0.0.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			srv, status, err := tryLocalService(context.Background(),
				ServerConfig{Host: "127.0.0.1", Port: 8765},
				func(context.Context) string { return tc.tailscale },
				func(_ context.Context, s ServerConfig) (int, error) {
					tried = append(tried, s.Host)
					if s.Host == "127.0.0.1" {
						return tc.status, tc.err
					}
					return 200, nil
				})
			if !reflect.DeepEqual(tried, tc.want) {
				t.Errorf("hosts tried = %v, want %v", tried, tc.want)
			}
			if srv.Host != tc.want[len(tc.want)-1] {
				t.Errorf("returned host = %q, want %q", srv.Host, tc.want[len(tc.want)-1])
			}
			if len(tc.want) == 2 && (status != 200 || err != nil) {
				t.Errorf("status, err = %d, %v; want the retry's 200, nil", status, err)
			}
			if len(tc.want) == 1 && (status != tc.status || err != tc.err) {
				t.Errorf("status, err = %d, %v; want %d, %v", status, err, tc.status, tc.err)
			}
		})
	}
}
