package agent

import (
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Lines as the DSGB10 engine writes them (rank 0, pico-dgx-ds4 f2117916).
const (
	dsgb10Header   = "model: 16 session slots, 4 of 1048576 positions and 12 of 131072 (44 units)\n"
	dsgb10OldTurn  = "serve: req 1 session 0006af88e3800000: prompt 11, reused 0 (cold), prefill 139.8 ms (79 tok/s), 29 tokens in 443.0 ms (63.2 tok/s), stop; store 0.0 MiB; session 40 positions, 0.0 MiB, 0 window snapshots\n"
	dsgb10Drafts2  = "serve: req 2 drafts: 372 verify steps, 2.65 drafts verified and 2.05 accepted per step, steps verifying 0..5: 26 114 57 41 36 98; gate 0.320 (0.159-0.514)\n"
	dsgb10Session2 = "serve: req 2 session 0006af8a97e00000: prompt 14044, reused 14028 (live), prefill 2000.0 ms (8 tok/s), 1000 tokens in 8000.0 ms (125.0 tok/s), stop; store 30.9 MiB; session 15044 positions, 30.9 MiB, 11 window snapshots\n"
)

func TestDSGB10ReaderSpreadsFinishedRequestsOverTheirWindows(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(home, "logs", "rank.0.log")
	// A summary already in the log when the reader starts has no known time.
	if err := os.WriteFile(logPath, []byte(dsgb10Header+dsgb10OldTurn), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newDSGB10Reader([]string{"DSGB10_HOME=" + home})
	r.dial = func(string) (net.Conn, error) {
		server, client := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 64)
			_, _ = server.Read(buf)
			_, _ = server.Write([]byte("held 0 in_flight 1 waiting 2 idle_s 0 engine 1 held_s 0 passed 7 refused 0\n"))
		}()
		return client, nil
	}

	start := time.Unix(1_800_000_000, 0)
	first := r.poll(start)
	if len(first) != 1 || *first[start.Unix()].GenerationTPS != 0 {
		t.Fatalf("the earlier summary was counted: %+v", first)
	}

	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(dsgb10Drafts2 + dsgb10Session2); err != nil {
		t.Fatal(err)
	}
	file.Close()
	finished := start.Add(30 * time.Second)
	windows := r.poll(finished)

	// The request ran 10 s (2 s prefill, 8 s decode) before it was seen:
	// every window it touched is revised, and its tokens are all accounted.
	var generated, prefilled float64
	for _, w := range windows {
		generated += *w.GenerationTPS * servingWindow.Seconds()
		prefilled += *w.PrefillTPS * servingWindow.Seconds()
	}
	if math.Abs(generated-1000) > 1e-6 || math.Abs(prefilled-16) > 1e-6 {
		t.Fatalf("generated %.3f, prefilled %.3f tokens, want 1000 and 16", generated, prefilled)
	}
	if _, ok := windows[windowStart(finished.Add(-10*time.Second))]; !ok {
		t.Fatalf("the window where the request began was not revised: %v", windows)
	}
	last := windows[windowStart(finished)]
	if last.PrefixCacheHitRatio == nil || math.Abs(*last.PrefixCacheHitRatio-14028.0/14044.0) > 1e-9 {
		t.Fatalf("prefix reuse = %v", last.PrefixCacheHitRatio)
	}
	if last.SpecAcceptanceRatio == nil || math.Abs(*last.SpecAcceptanceRatio-2.05/2.65) > 1e-9 {
		t.Fatalf("draft acceptance = %v", last.SpecAcceptanceRatio)
	}
	if last.TTFTP95Seconds == nil || *last.TTFTP95Seconds != 2 || last.ITLP95Seconds == nil || *last.ITLP95Seconds != 0.008 {
		t.Fatalf("latencies ttft=%v itl=%v", last.TTFTP95Seconds, last.ITLP95Seconds)
	}
	if last.RequestsRunning != 1 || last.RequestsWaiting == nil || *last.RequestsWaiting != 2 || last.SlotsTotal != 16 || last.ContextLength != 1048576 {
		t.Fatalf("gauges = %+v", last)
	}
}

// With LMW's counter edit, dsfront reports the tokens it streamed, and the
// generation rate shows while a request runs, before the engine logs it.
func TestDSGB10ReaderShowsLiveGenerationFromCounter(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "logs", "rank.0.log"), []byte(dsgb10Header), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newDSGB10Reader([]string{"DSGB10_HOME=" + home})
	generated := 1000
	r.dial = func(string) (net.Conn, error) {
		server, client := net.Pipe()
		reply := fmt.Sprintf("held 0 in_flight 1 waiting 0 idle_s 0 engine 1 held_s 0 passed 0 refused 0 generated %d\n", generated)
		go func() {
			defer server.Close()
			buf := make([]byte, 64)
			_, _ = server.Read(buf)
			_, _ = server.Write([]byte(reply))
		}()
		return client, nil
	}
	start := time.Unix(1_800_000_000, 0)
	r.poll(start)
	var last servingPayload
	for second := 1; second <= 4; second++ {
		generated += 90
		last = r.poll(start.Add(time.Duration(second) * time.Second))[start.Unix()]
	}
	// 360 tokens streamed in the 4 s of the window so far, with no request
	// finished: the in-progress window reports the current 90 tok/s, not 360/5.
	if last.GenerationTPS == nil || *last.GenerationTPS != 90 {
		t.Fatalf("live generation = %v, want 90", last.GenerationTPS)
	}
	generated = 50 // dsfront restarted
	next := r.poll(start.Add(5 * time.Second))[start.Unix()+5]
	// A window just begun divides by at least one second.
	if next.GenerationTPS == nil || *next.GenerationTPS != 50 {
		t.Fatalf("after a dsfront restart = %v, want 50", next.GenerationTPS)
	}
	// The closed window is final at the full five seconds.
	if closed := r.window(start.Unix(), start.Add(5*time.Second)); closed.GenerationTPS == nil || *closed.GenerationTPS != 360/servingWindow.Seconds() {
		t.Fatalf("closed window = %v, want %v", closed.GenerationTPS, 360/servingWindow.Seconds())
	}
}

func TestDSGB10ReaderCountsRequestsBeyondSlotsAsWaiting(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "logs", "rank.0.log"), []byte(dsgb10Header), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newDSGB10Reader([]string{"DSGB10_HOME=" + home})
	// 18 requests past the gate with no time slicing: the engine's 16 slots
	// decode, the other 2 wait for one, beside the 3 held at the gate.
	r.dial = func(string) (net.Conn, error) {
		server, client := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 64)
			_, _ = server.Read(buf)
			_, _ = server.Write([]byte("held 0 in_flight 18 waiting 3 idle_s 0 engine 1 held_s 0 passed 30 refused 0 generated 9\n"))
		}()
		return client, nil
	}
	start := time.Unix(1_800_000_000, 0)
	p := r.poll(start)[start.Unix()]
	if p.SlotsTotal != 16 || p.SlotsActive != 16 || p.RequestsRunning != 16 || p.RequestsWaiting == nil || *p.RequestsWaiting != 5 {
		t.Fatalf("gauges = %+v, want 16 active of 16 and 5 waiting", p)
	}
}

func TestDSGB10HomeFollowsServiceScript(t *testing.T) {
	fleet := filepath.Join(t.TempDir(), "fleet.conf")
	if err := os.WriteFile(fleet, []byte("# comment\nBIN_DIR=~/dsgb10/bin\nSERVICE_DIR=~/dsgb10/service   # here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := dsgb10Home([]string{"FLEET=" + fleet}); err != nil || got != filepath.Join(userHome, "dsgb10/service") {
		t.Fatalf("fleet SERVICE_DIR = %q, %v", got, err)
	}
	if got, err := dsgb10Home([]string{"FLEET=" + fleet, "DSGB10_HOME=/srv/dsgb10"}); err != nil || got != "/srv/dsgb10" {
		t.Fatalf("DSGB10_HOME = %q, %v", got, err)
	}
}
