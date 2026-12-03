package txload

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cuihairu/chame/tools/txload/devchain"
)

// selfHosted builds one mock chain with two HTTP endpoints and wires
// the driver's fault injectors, exactly as the command does.
func selfHosted(t *testing.T, faults devchain.Faults) *Driver {
	t.Helper()
	chain := devchain.NewChain(1337, 15*time.Millisecond)
	t.Cleanup(chain.Stop)
	cfg := Config{
		Endpoints:      []string{"http://ep-a", "http://ep-b"},
		KeyHex:         "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80",
		TPS:            30,
		Duration:       2 * time.Second,
		Concurrency:    4,
		TxTimeout:      3 * time.Second,
		RequestTimeout: 2 * time.Second,
	}
	d, err := NewDriver(cfg)
	if err != nil {
		t.Fatalf("driver: %v", err)
	}
	for i, f := range []devchain.Faults{faults, faults} {
		node := chain.NewNode(f)
		srv := &http.Server{Handler: node}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })
		url := "http://" + ln.Addr().String()
		d.cfg.Endpoints[i] = url
		d.AttachNode(url, node)
	}
	return d
}

func TestDriverRunsWithFaultsAndAccountsEveryTx(t *testing.T) {
	// Dial clean, then inject (the same order TestPoolFailoverCounter
	// uses): faulting the pool before Run dials it makes the very first
	// chain-id probe fail on both endpoints ~4% of the time, which
	// tests startup luck instead of the driver. RevertRate 0.5 keeps
	// "at least one revert" robust on loaded machines that mine only a
	// handful of transactions (0.15 gave 0.85^k, which bit under load).
	d := selfHosted(t, devchain.Faults{})
	runDone := make(chan struct{})
	var res *Result
	var runErr error
	go func() {
		defer close(runDone)
		res, runErr = d.Run(context.Background())
	}()
	// The adapter appears only once the pool has been dialed; bring the
	// faults up from there so every sent transaction runs under them.
	dialWait := time.NewTimer(5 * time.Second)
	defer dialWait.Stop()
	for d.Adapter() == nil {
		select {
		case <-runDone:
			t.Fatalf("run finished without dialing: %v", runErr)
		case <-dialWait.C:
			t.Fatal("driver never dialed the endpoint pool")
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	faults := devchain.Faults{ErrorRate: 0.2, DropRate: 0.15, RevertRate: 0.5}
	for _, url := range d.Config().Endpoints {
		if err := d.faultNode(url).SetFaults(faults); err != nil {
			t.Fatalf("faults: %v", err)
		}
	}
	<-runDone
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if res.Sent == 0 {
		t.Fatal("no transactions were sent")
	}
	if res.Submitted == 0 {
		t.Fatal("no transactions reached submission")
	}
	if res.Succeeded == 0 {
		t.Fatal("no transactions reached inclusion")
	}
	// Every sent transaction is accounted for exactly once: included,
	// reverted, failed, timed out, submit-failed, or still open.
	resolved := res.Succeeded + res.Reverted + res.Failed + res.TimedOut + res.SubmitFails
	if resolved > res.Sent {
		t.Errorf("resolved %d > sent %d", resolved, res.Sent)
	}
	if res.InflightEnd != res.Sent-resolved {
		t.Errorf("inflight = %d, want %d", res.InflightEnd, res.Sent-resolved)
	}
	// The failure injections must have bitten.
	if res.Reverted == 0 {
		t.Error("revert injection produced no reverted transactions")
	}
	if res.TimedOut == 0 && res.InflightEnd == 0 {
		t.Error("drop injection left no undecided transactions")
	}
	// Phase counts cover every tracked record exactly once.
	total := int64(0)
	for _, n := range res.PhaseCounts {
		total += n
	}
	if total != res.Sent {
		t.Errorf("phase counts sum %d != sent %d: %+v", total, res.Sent, res.PhaseCounts)
	}
	if _, ok := res.PhaseCounts["included"]; !ok {
		t.Errorf("no included phase in distribution: %+v", res.PhaseCounts)
	}
	// The recovery worker's transitions are counted.
	if len(res.Transitions) == 0 {
		t.Error("no state-machine transitions recorded")
	}
	// Endpoint health was probed for every endpoint.
	if len(res.EndpointHealth) != len(d.Config().Endpoints) {
		t.Errorf("endpoint health = %v, want an entry per endpoint", res.EndpointHealth)
	}
	// Metrics were published into the collector.
	if d.Metrics() == nil {
		t.Fatal("no metrics collector")
	}
}

func TestDriverRunCleanProducesOnlySuccess(t *testing.T) {
	d := selfHosted(t, devchain.Faults{})
	res, err := d.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.SubmitFails != 0 || res.TimedOut != 0 || res.Reverted != 0 || res.Failed != 0 {
		t.Errorf("clean chain produced failures: %+v", res)
	}
	if res.Succeeded != res.Submitted {
		t.Errorf("succeeded %d != submitted %d on a clean chain", res.Succeeded, res.Submitted)
	}
	p50, p90, p99 := res.E2E.Percentiles()
	if p50 <= 0 || p90 < p50 || p99 < p90 {
		t.Errorf("percentiles not monotonic: %v/%v/%v", p50, p90, p99)
	}
}

func TestDriverConfigValidation(t *testing.T) {
	if _, err := NewDriver(Config{TPS: 1}); err == nil {
		t.Error("empty endpoint pool accepted")
	}
	if _, err := NewDriver(Config{Endpoints: []string{"http://x"}}); err == nil {
		t.Error("zero tps accepted")
	}
}

func TestHandlerServesDashboardAndMetrics(t *testing.T) {
	d := selfHosted(t, devchain.Faults{})
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_, _ = d.Run(context.Background())
	}()
	srv := &http.Server{Handler: d.Handler()}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	// The collector exists only once Run has started; poll until the
	// metrics surface answers.
	waitOK := func(path string, tries int) *http.Response {
		t.Helper()
		for i := 0; i < tries; i++ {
			resp, err := http.Get(base + path)
			if err == nil && resp.StatusCode == 200 {
				return resp
			}
			if resp != nil {
				_ = resp.Body.Close()
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s never answered 200", path)
		return nil
	}

	dash := waitOK("/", 100)
	_ = dash.Body.Close()

	resp := waitOK("/metrics", 100)
	defer func() { _ = resp.Body.Close() }()

	state := waitOK("/api/state", 100)
	_ = state.Body.Close()
	<-runDone
}

// TestHandlerFaultsBodyLimit pins that /api/faults refuses oversized
// bodies instead of reading them unbounded: an unauthenticated control
// endpoint must not let one request pin process memory (audit finding,
// tools/txload/http.go:60).
func TestHandlerFaultsBodyLimit(t *testing.T) {
	d := selfHosted(t, devchain.Faults{})
	srv := httptest.NewServer(d.Handler())
	t.Cleanup(srv.Close)

	good := []byte(`{"endpoint":"` + d.cfg.Endpoints[0] + `","latency_ms":5}`)
	resp, err := srv.Client().Post(srv.URL+"/api/faults", "application/json", bytes.NewReader(good))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("small body: status = %d, want 200", resp.StatusCode)
	}

	// Valid JSON that is still over the limit: before the bound this
	// body was read whole and answered 200, since unknown keys are
	// ignored by Unmarshal.
	big := []byte(`{"endpoint":"` + d.cfg.Endpoints[0] + `","pad":"` +
		strings.Repeat("a", maxFaultBody+1) + `"}`)
	resp, err = srv.Client().Post(srv.URL+"/api/faults", "application/json", bytes.NewReader(big))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status = %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
}

// TestHandlerHealthzBeforeRun ensures /healthz never panics when the
// HTTP server is up before Run has published the adapter (or Run fails
// before dialing the endpoints): it answers 503 instead of dereferencing
// a nil adapter (audit finding, tools/txload/http.go:95).
func TestHandlerHealthzBeforeRun(t *testing.T) {
	cfg := Config{
		Endpoints:      []string{"http://127.0.0.1:1"}, // unroutable: Start fails
		KeyHex:         "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80",
		TPS:            1,
		Duration:       time.Second,
		Concurrency:    1,
		TxTimeout:      time.Second,
		RequestTimeout: 200 * time.Millisecond,
	}
	d, err := NewDriver(cfg)
	if err != nil {
		t.Fatalf("driver: %v", err)
	}
	srv := &http.Server{Handler: d.Handler()}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	runErr := make(chan error, 1)
	go func() {
		_, err := d.Run(context.Background())
		runErr <- err
	}()
	// The server is live before Run publishes the adapter; the request
	// must not panic but answer 503.
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatalf("healthz error: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("healthz status %d, want 503", resp.StatusCode)
	}
	<-runErr
}

// TestHandlerHealthzDuringRunStart exercises /healthz concurrently with
// Run publishing the adapter: the mutex-guarded accessor must keep the
// race detector quiet (audit finding, tools/txload/http.go:95).
func TestHandlerHealthzDuringRunStart(t *testing.T) {
	d := selfHosted(t, devchain.Faults{})
	srv := &http.Server{Handler: d.Handler()}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if resp, err := http.Get(base + "/healthz"); err == nil {
					_ = resp.Body.Close()
				}
			}
		}()
	}
	if _, err := d.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	close(stop)
	wg.Wait()
}
