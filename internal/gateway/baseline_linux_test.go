package gateway

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"para/internal/operator"
)

// TestP0Baseline is opt-in. Run direct and gateway in separate test processes
// so each has an independent peak RSS and a fresh SQLite database.
func TestP0Baseline(t *testing.T) {
	phase := os.Getenv("PARA_P0_PHASE")
	if phase == "" {
		t.Skip("set PARA_P0_PHASE to direct or gateway")
	}
	if phase != "direct" && phase != "gateway" {
		t.Fatal("PARA_P0_PHASE must be direct or gateway")
	}
	duration := 5 * time.Minute
	if value := os.Getenv("PARA_P0_DURATION"); value != "" {
		var err error
		duration, err = time.ParseDuration(value)
		if err != nil || duration <= 0 {
			t.Fatal("PARA_P0_DURATION must be a positive duration")
		}
	}
	first := groq
	first.models = []string{"alpha"}
	for i := 1; i < 50; i++ {
		first.models = append(first.models, fmt.Sprintf("model-%02d", i))
	}
	state, err := operator.Open(filepath.Join(t.TempDir(), "quota.db.operator.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	f := newGatewayFixture(t, []testProvider{first}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		if c.model != "alpha" {
			t.Errorf("unexpected mock model %q", c.model)
		}
		if string(c.fields["stream"]) != "true" {
			writeMockJSON(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		w.(http.Flusher).Flush()
		io.WriteString(w, finish+usage+done)
	}, state, false, func(text string) string {
		return strings.Replace(text, "{rpm: 60, rpd: 500, tpm: 12000}", "{rpm: 1000000000, rpd: 1000000000, tpm: 1000000000}", 1)
	})
	const workers = 32
	paths := map[string]struct{ url, model, key, route, tokenLimit string }{
		"direct":  {f.upstreamAddr + "/openai/v1/chat/completions", "alpha", "groq-secret", "", `,"max_completion_tokens":8`},
		"gateway": {f.addr + "/v1/chat/completions", "free/auto", routerKey, "groq/alpha", `,"max_tokens":8`},
	}
	target := paths[phase]
	transport := f.client.Transport.(*http.Transport)
	transport.MaxIdleConnsPerHost = workers
	request := func(stream bool) (time.Duration, error) {
		extra := target.tokenLimit
		if stream {
			extra += `,"stream":true,"stream_options":{"include_usage":true}`
		}
		req, err := http.NewRequest(http.MethodPost, target.url, strings.NewReader(chatBody(target.model, extra)))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+target.key)
		start := time.Now()
		resp, err := f.client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get(routeHeader) != target.route {
			return 0, fmt.Errorf("HTTP %d, route %q", resp.StatusCode, resp.Header.Get(routeHeader))
		}
		if stream {
			reader := bufio.NewReader(resp.Body)
			line, err := reader.ReadString('\n')
			blank, blankErr := reader.ReadString('\n')
			latency := time.Since(start)
			if err != nil || blankErr != nil || line+blank != chunk {
				return 0, fmt.Errorf("invalid first SSE event: %v, %v", err, blankErr)
			}
			body, err := io.ReadAll(reader)
			if err != nil || string(body) != finish+usage+done {
				return 0, fmt.Errorf("invalid SSE termination: %v", err)
			}
			return latency, nil
		}
		body, err := io.ReadAll(resp.Body)
		latency := time.Since(start)
		if err != nil || string(body) != response {
			return 0, fmt.Errorf("invalid JSON response: %v", err)
		}
		return latency, nil
	}
	type histogram map[time.Duration]int
	const bucket = 250 * time.Microsecond
	run := func(forTime time.Duration, measured bool) [2]histogram {
		results := make(chan [2]histogram, workers)
		deadline := time.Now().Add(forTime)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				counts := [2]histogram{{}, {}}
				for i := 0; time.Now().Before(deadline); i++ {
					mode := i % 2
					latency, err := request(mode == 1)
					if err != nil {
						t.Error(err)
						break
					}
					if measured {
						counts[mode][(latency+bucket-1)/bucket*bucket]++
					}
				}
				results <- counts
			})
		}
		wg.Wait()
		close(results)
		totals := [2]histogram{{}, {}}
		for counts := range results {
			for mode, hist := range counts {
				for upper, n := range hist {
					totals[mode][upper] += n
				}
			}
		}
		return totals
	}
	run(5*time.Second, false)
	if t.Failed() {
		t.FailNow()
	}
	var before, after syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &before); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	totals := run(duration, true)
	elapsed := time.Since(start)
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &after); err != nil {
		t.Fatal(err)
	}
	cpu := after.Utime.Nano() + after.Stime.Nano() - before.Utime.Nano() - before.Stime.Nano()
	t.Logf("%s: %d candidates, %d workers, measured %s, process CPU %.1f%% of one CPU, peak RSS %.1f MiB",
		phase, len(first.models), workers, elapsed.Round(time.Millisecond), 100*float64(cpu)/float64(elapsed), float64(after.Maxrss)/1024)
	for mode, name := range []string{"JSON completion", "SSE first event"} {
		total := 0
		for _, n := range totals[mode] {
			total += n
		}
		if total == 0 {
			t.Fatalf("no measured %s requests", name)
		}
		count := 0
		for upper := bucket; ; upper += bucket {
			count += totals[mode][upper]
			if count >= (95*total+99)/100 {
				t.Logf("%s: n=%d, p95 <= %s (bucket width %s)", name, total, upper, bucket)
				break
			}
		}
	}
}
