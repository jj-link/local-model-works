package agent

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The DSGB10 engine logs one summary per finished request on rank 0, with no
// timestamps, and dsfront answers "status" on its admin socket with the gate's
// in-flight and waiting counts. The reader timestamps each summary when it
// appears (polled every second) and spreads its prefill and decode over the
// windows those phases covered, revising earlier windows as requests finish.
// A dsfront with LMW's reviewed counter edit also reports "generated N", the
// tokens streamed since it started; the generation rate then comes from that
// count as it grows, live, instead of from finished requests.
var (
	dsgb10Session   = regexp.MustCompile(`^serve: req (\d+) session \S+: prompt (\d+), reused (\d+) \([^)]*\), prefill ([0-9.]+) ms \([^)]*\), (\d+) tokens in ([0-9.]+) ms`)
	dsgb10Drafts    = regexp.MustCompile(`^serve: req (\d+) drafts: (\d+) verify steps, ([0-9.]+) drafts verified and ([0-9.]+) accepted per step`)
	dsgb10Model     = regexp.MustCompile(`^model: (\d+) session slots, \d+ of (\d+) positions`)
	dsgb10Gate      = regexp.MustCompile(`\bin_flight (\d+) waiting (\d+)\b`)
	dsgb10Generated = regexp.MustCompile(`\bgenerated (\d+)\b`)
)

type dsgb10Request struct {
	end                time.Time
	prompt, reused     int
	prefill, decode    time.Duration
	tokens             int
	verified, accepted float64 // totals over the request's verify steps
}

func (r dsgb10Request) start() time.Time { return r.end.Add(-r.decode - r.prefill) }

type dsgb10Gauge struct {
	running, waiting int32
	// generated is dsfront's streamed-token count; hasGenerated is false
	// without LMW's counter edit.
	generated    uint64
	hasGenerated bool
}

type dsgb10Reader struct {
	env []string

	logPath, adminPath string
	resolveErr         error

	file   *os.File
	ino    uint64
	primed bool // the first file seen: its earlier summaries have no time
	rest   []byte

	slots, context int32
	drafts         map[string][2]float64
	requests       []dsgb10Request
	gauges         map[int64]dsgb10Gauge
	dial           func(path string) (net.Conn, error)

	// Live generation from dsfront's counter: the last count read, tokens
	// counted per window, and the first window the counter covers.
	lastGenerated *uint64
	generatedIn   map[int64]float64
	counterFrom   int64
}

func newDSGB10Reader(env []string) *dsgb10Reader {
	r := &dsgb10Reader{env: env, drafts: map[string][2]float64{}, gauges: map[int64]dsgb10Gauge{}, generatedIn: map[int64]float64{},
		dial: func(path string) (net.Conn, error) { return net.DialTimeout("unix", path, time.Second) }}
	home, err := dsgb10Home(env)
	r.resolveErr = err
	if err == nil {
		r.logPath = filepath.Join(home, "logs", "rank.0.log")
		r.adminPath = filepath.Join(home, "run", "front.admin")
	}
	return r
}

// dsgb10Home mirrors service.sh: DSGB10_HOME, else the fleet file's
// SERVICE_DIR with a leading ~/ as the home directory.
func dsgb10Home(env []string) (string, error) {
	values := map[string]string{}
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok {
			values[key] = value
		}
	}
	if home := values["DSGB10_HOME"]; home != "" {
		return home, nil
	}
	fleet := values["FLEET"]
	if fleet == "" {
		return "", errNoFleet
	}
	data, err := os.ReadFile(fleet)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		value, ok := strings.CutPrefix(line, "SERVICE_DIR=")
		if !ok {
			continue
		}
		if comment := strings.IndexAny(value, " \t"); comment >= 0 {
			value = value[:comment]
		}
		if value == "~" || strings.HasPrefix(value, "~/") {
			userHome, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			value = filepath.Join(userHome, strings.TrimPrefix(value, "~"))
		}
		return value, nil
	}
	return "", errNoServiceDir
}

type dsgb10Error string

func (e dsgb10Error) Error() string { return string(e) }

const (
	errNoFleet      = dsgb10Error("the installation sets neither DSGB10_HOME nor FLEET")
	errNoServiceDir = dsgb10Error("the fleet file has no SERVICE_DIR")
)

func (r *dsgb10Reader) poll(now time.Time) map[int64]servingPayload {
	current := windowStart(now)
	if r.resolveErr != nil {
		return map[int64]servingPayload{current: unavailable("telemetry.source_unresolved", r.resolveErr.Error())}
	}
	earliest, err := r.readLog(now)
	if err != nil {
		return map[int64]servingPayload{current: unavailable("telemetry.log_unreadable", err.Error())}
	}
	if gauge, ok := r.readGate(); ok {
		r.gauges[current] = gauge
		if gauge.hasGenerated {
			if r.lastGenerated == nil {
				r.counterFrom = current
			} else {
				// A smaller count means dsfront restarted from zero.
				delta := gauge.generated
				if gauge.generated >= *r.lastGenerated {
					delta = gauge.generated - *r.lastGenerated
				}
				r.generatedIn[current] += float64(delta)
			}
			r.lastGenerated = new(gauge.generated)
		}
	}
	horizon := now.Add(-servingHorizon)
	r.requests = slices.DeleteFunc(r.requests, func(q dsgb10Request) bool { return q.end.Before(horizon) })
	for ts := range r.gauges {
		if ts < horizon.Unix() {
			delete(r.gauges, ts)
		}
	}
	for ts := range r.generatedIn {
		if ts < horizon.Unix() {
			delete(r.generatedIn, ts)
		}
	}
	from := current
	if !earliest.IsZero() {
		from = max(windowStart(earliest), windowStart(horizon))
	}
	out := map[int64]servingPayload{}
	for ts := from; ts <= current; ts += int64(servingWindow / time.Second) {
		out[ts] = r.window(ts, now)
	}
	return out
}

func unavailable(code, message string) servingPayload {
	return servingPayload{Backend: "dsgb10", ErrorCode: &code, Error: &message}
}

// readLog consumes complete new lines. It returns the earliest start of a
// request that finished in them, zero when none did.
func (r *dsgb10Reader) readLog(now time.Time) (time.Time, error) {
	info, err := os.Stat(r.logPath)
	if err != nil {
		return time.Time{}, err
	}
	ino := uint64(0)
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	if r.file == nil || ino != r.ino {
		// service.sh rotates the log at every engine start: a new file is read
		// from its start, and its summaries are new.
		if r.file != nil {
			r.file.Close()
			r.primed = true
		}
		file, err := os.Open(r.logPath)
		if err != nil {
			return time.Time{}, err
		}
		r.file, r.ino, r.rest = file, ino, nil
		clear(r.drafts)
	}
	var earliest time.Time
	reader := bufio.NewReaderSize(r.file, 64<<10)
	for {
		chunk, err := reader.ReadBytes('\n')
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] != '\n' {
				r.rest = append(r.rest, chunk...)
			} else {
				line := string(bytes.TrimRight(append(r.rest, chunk...), "\r\n"))
				r.rest = nil
				if q, ok := r.parse(line, now); ok && r.primed {
					r.requests = append(r.requests, q)
					if earliest.IsZero() || q.start().Before(earliest) {
						earliest = q.start()
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return earliest, err
		}
	}
	r.primed = true
	return earliest, nil
}

func (r *dsgb10Reader) parse(line string, now time.Time) (dsgb10Request, bool) {
	if m := dsgb10Model.FindStringSubmatch(line); m != nil {
		r.slots, r.context = atoi32(m[1]), atoi32(m[2])
		return dsgb10Request{}, false
	}
	if m := dsgb10Drafts.FindStringSubmatch(line); m != nil {
		steps := atof(m[2])
		r.drafts[m[1]] = [2]float64{steps * atof(m[3]), steps * atof(m[4])}
		return dsgb10Request{}, false
	}
	m := dsgb10Session.FindStringSubmatch(line)
	if m == nil {
		return dsgb10Request{}, false
	}
	q := dsgb10Request{
		end: now, prompt: atoi(m[2]), reused: atoi(m[3]),
		prefill: milliseconds(m[4]), tokens: atoi(m[5]), decode: milliseconds(m[6]),
	}
	if d, ok := r.drafts[m[1]]; ok {
		q.verified, q.accepted = d[0], d[1]
		delete(r.drafts, m[1])
	}
	return q, true
}

func (r *dsgb10Reader) readGate() (dsgb10Gauge, bool) {
	conn, err := r.dial(r.adminPath)
	if err != nil {
		return dsgb10Gauge{}, false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(conn, "status\n"); err != nil {
		return dsgb10Gauge{}, false
	}
	reply, err := io.ReadAll(io.LimitReader(conn, 1024))
	if err != nil && len(reply) == 0 {
		return dsgb10Gauge{}, false
	}
	m := dsgb10Gate.FindSubmatch(reply)
	if m == nil {
		return dsgb10Gauge{}, false
	}
	gauge := dsgb10Gauge{running: atoi32(string(m[1])), waiting: atoi32(string(m[2]))}
	if g := dsgb10Generated.FindSubmatch(reply); g != nil {
		if count, err := strconv.ParseUint(string(g[1]), 10, 64); err == nil {
			gauge.generated, gauge.hasGenerated = count, true
		}
	}
	return gauge, true
}

// window computes one 5-second window: token rates from the share of each
// request's prefill and decode that fell inside it, or for generation the
// live counter's growth in the window once it is read; ratios and latencies
// from the requests that finished in it. A window still in progress at now
// divides by the time elapsed in it (at least a second), not the full five,
// so its rate is the current one rather than a fraction of it.
func (r *dsgb10Reader) window(ts int64, now time.Time) servingPayload {
	from := time.Unix(ts, 0)
	to := from.Add(servingWindow)
	counted := r.lastGenerated != nil && ts >= r.counterFrom
	var generated, prefilled, prompt, reused, verified, accepted float64
	var ttft, e2e, itl []float64
	if counted {
		generated = r.generatedIn[ts]
	}
	for _, q := range r.requests {
		decodeStart := q.end.Add(-q.decode)
		if !counted {
			generated += spread(float64(q.tokens), decodeStart, q.end, from, to)
		}
		prefilled += spread(float64(q.prompt-q.reused), q.start(), decodeStart, from, to)
		if q.end.Before(from) || !q.end.Before(to) {
			continue
		}
		prompt += float64(q.prompt)
		reused += float64(q.reused)
		verified += q.verified
		accepted += q.accepted
		ttft = append(ttft, q.prefill.Seconds())
		e2e = append(e2e, (q.prefill + q.decode).Seconds())
		if q.tokens > 0 {
			itl = append(itl, q.decode.Seconds()/float64(q.tokens))
		}
	}
	seconds := servingWindow.Seconds()
	if now.Before(to) {
		seconds = max(now.Sub(from).Seconds(), 1)
	}
	p := servingPayload{
		Available: true, Backend: "dsgb10",
		GenerationTPS: new(generated / seconds), PrefillTPS: new(prefilled / seconds),
		SlotsTotal: r.slots, ContextLength: r.context,
		TTFTP95Seconds: p95Of(ttft), E2EP95Seconds: p95Of(e2e), ITLP95Seconds: p95Of(itl),
	}
	if gauge, ok := r.gauges[ts]; ok {
		// in_flight counts every request past dsfront's gate; with no time
		// slicing the engine decodes at most its slots and queues the rest,
		// so those are waiting for a slot, not decoding in one.
		running, waiting := gauge.running, gauge.waiting
		if r.slots > 0 && running > r.slots {
			waiting += running - r.slots
			running = r.slots
		}
		p.RequestsRunning, p.SlotsActive = running, running
		p.RequestsWaiting = &waiting
	}
	if prompt > 0 {
		p.PrefixCacheHitRatio = new(reused / prompt)
	}
	if verified > 0 {
		p.SpecAcceptanceRatio = new(accepted / verified)
	}
	return p
}

// spread returns the part of amount produced in [from, to) when it was
// produced evenly over [start, end]; an instant phase counts where it ended.
func spread(amount float64, start, end, from, to time.Time) float64 {
	if amount <= 0 {
		return 0
	}
	if !end.After(start) {
		if !end.Before(from) && end.Before(to) {
			return amount
		}
		return 0
	}
	lo, hi := start, end
	if from.After(lo) {
		lo = from
	}
	if to.Before(hi) {
		hi = to
	}
	if !hi.After(lo) {
		return 0
	}
	return amount * hi.Sub(lo).Seconds() / end.Sub(start).Seconds()
}

func p95Of(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	index := int(0.95*float64(len(values)-1) + 0.5)
	return new(values[index])
}

func atoi(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}

func atoi32(s string) int32 { return int32(atoi(s)) }

func atof(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func milliseconds(s string) time.Duration { return time.Duration(atof(s) * float64(time.Millisecond)) }
