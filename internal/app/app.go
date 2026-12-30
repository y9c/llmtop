package app

import (
	"context"
	"errors"
	"os/exec"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"log"

	"github.com/y9c/llmtop/internal/backend"
	"github.com/y9c/llmtop/internal/collector"
	"github.com/y9c/llmtop/internal/config"
	"github.com/y9c/llmtop/internal/fetcher"
	"github.com/y9c/llmtop/internal/metrics"
	"github.com/y9c/llmtop/internal/ui"
)

// rateAvgWindow is the rolling window over which bursty prefill/decode
// rates are smoothed for display.
const rateAvgWindow = 5 * time.Second

// prefillSmoothWindow averages prefill bursts over a longer horizon. SGLang
// incs its prompt counter only when a request finishes, so a single large
// prefill lands as one spike; a long window keeps that from reading as a
// sustained "tok/s" far above what the channel sustains.
const prefillSmoothWindow = 15 * time.Second

var errMetricsOff = errors.New("metrics endpoint is off")

type App struct {
	cfg     *config.Config
	fetcher *fetcher.Fetcher
	gpu     collector.GPUCollector
	program *tea.Program
	model   *ui.Model

	memHist  *metrics.History
	kvHist   *metrics.History
	utilHist *metrics.History
	decHist  *metrics.History
	preHist  *metrics.History

	// Rolling-rate windows used to smooth bursty prefill/decode rates
	decRateHist *metrics.History
	preRateHist *metrics.History

	prevSnap    metrics.Snapshot
	prevSet     bool
	backend     backend.Backend
	startAt     time.Time
	resolvedURL string
	gpuName     string

	// llama.cpp: live token counts from /slots
	slots     backend.SlotTracker
	slotsOnly bool // /metrics is off, /slots answers

	// Last valid instantaneous TTFT/TPOT (held across ticks that have no new data)
	lastInstTTFT float64
	lastInstTPOT float64

	// Cumulative average (only ticks with new activity)
	decCumSum   float64
	decCumCount float64
	preCumSum   float64
	preCumCount float64
}

func New(cfg *config.Config, f *fetcher.Fetcher, gpu collector.GPUCollector, m *ui.Model) *App {
	return &App{
		cfg:         cfg,
		fetcher:     f,
		gpu:         gpu,
		model:       m,
		memHist:     metrics.NewHistory(),
		kvHist:      metrics.NewHistory(),
		utilHist:    metrics.NewHistory(),
		decHist:     metrics.NewHistory(),
		preHist:     metrics.NewHistory(),
		decRateHist: metrics.NewHistory(),
		preRateHist: metrics.NewHistory(),
		startAt:     time.Now(),
	}
}

func (a *App) Run(ctx context.Context) error {
	a.program = tea.NewProgram(a.model, tea.WithAltScreen())

	go func() {
		<-ctx.Done()
		a.program.Quit()
	}()

	go a.tick(ctx)

	_, err := a.program.Run()
	return err
}

func (a *App) tick(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.Rate)
	defer ticker.Stop()

	// Fire first tick immediately
	a.doFetch(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.doFetch(ctx)
		}
	}
}

func (a *App) doFetch(ctx context.Context) {
	gpuCtx, gpuCancel := context.WithTimeout(ctx, 3*time.Second)
	defer gpuCancel()

	gpuList, gpuErr := a.gpu.Fetch(gpuCtx)
	if gpuErr == nil && a.gpuName == "" && len(gpuList) > 0 {
		a.gpuName = gpuList[0].Name
	}

	httpCtx, httpCancel := context.WithTimeout(ctx, 3*time.Second)
	defer httpCancel()

	url := a.cfg.MetricsURL()
	if a.resolvedURL != "" {
		url = a.resolvedURL
	}
	var body string
	httpErr := errMetricsOff
	if !a.slotsOnly {
		body, httpErr = a.fetcher.Fetch(httpCtx, url)
	}

	if a.cfg.Backend != "auto" && a.backend == nil {
		a.backend = backend.ByName(a.cfg.Backend)
	}
	if httpErr != nil && a.resolvedURL == "" && a.cfg.Probeable() {
		if pbody, ok := a.probeAlternates(httpCtx); ok {
			body, httpErr = pbody, nil
			url = a.resolvedURL
		}
	}
	if a.backend == nil && httpErr == nil {
		a.backend = backend.Detect(body)
	}

	var snap metrics.Snapshot
	if httpErr == nil {
		var err error
		snap, err = a.backend.Parse(body)
		if err != nil {
			log.Printf("parse metrics: %v", err)
		}
	}
	if _, ok := a.backend.(*backend.LLamaCPP); ok {
		a.slotsOnly = a.applySlots(httpCtx, url, &snap, httpErr == nil) && httpErr != nil
	}
	snap.Timestamp = time.Now()

	if gpuErr == nil {
		snap.GPUs = gpuList
		if len(gpuList) > 0 {
			var avg metrics.GPU
			for _, g := range gpuList {
				avg.UsedMB += g.UsedMB
				avg.TotalMB += g.TotalMB
				avg.UtilPct += g.UtilPct
				avg.TempC += g.TempC
				avg.PowerW += g.PowerW
				avg.PowerMaxW += g.PowerMaxW
			}
			n := float64(len(gpuList))
			avg.Name = gpuList[0].Name
			avg.UsedMB /= n
			avg.TotalMB /= n
			avg.UtilPct /= n
			avg.TempC /= n
			avg.PowerW /= n
			avg.PowerMaxW /= n
			snap.GPUUsedMB = avg.UsedMB
			snap.GPUMemTotalMB = avg.TotalMB
			snap.GPUUtilPct = avg.UtilPct
			snap.GPUTempC = avg.TempC
			snap.GPUPowerW = avg.PowerW
			snap.GPUPowerMaxW = avg.PowerMaxW
			snap.GPUName = avg.Name
		}
	}

	var delta metrics.Deltas
	if a.prevSet {
		// Use the actual wall time between samples so rates stay correct when
		// a scrape stalls or two ticks land back-to-back.
		dt := snap.Timestamp.Sub(a.prevSnap.Timestamp).Seconds()
		delta = metrics.ComputeDelta(a.prevSnap, snap, dt)

		if !snap.IsEmpty() {
			// Track per-sample TTFT/TPOT from histogram deltas
			if ttftN := snap.TTFTCount - a.prevSnap.TTFTCount; ttftN > 0 {
				a.lastInstTTFT = (snap.TTFTTotalS - a.prevSnap.TTFTTotalS) / ttftN * 1000
			} else if ttftN < 0 {
				a.lastInstTTFT = 0 // server histograms reset
			}
			if tpotN := snap.TPOTCount - a.prevSnap.TPOTCount; tpotN > 0 {
				a.lastInstTPOT = (snap.TPOTTotalS - a.prevSnap.TPOTTotalS) / tpotN * 1000
			} else if tpotN < 0 {
				a.lastInstTPOT = 0
			}
		}
	}
	// Only advance the delta baseline with real data; a failed scrape must not
	// be treated as "counters went to zero" (that would inflate the next sample).
	if !snap.IsEmpty() {
		a.prevSnap = snap
		a.prevSet = true
	}

	// Cumulative averages use the raw instantaneous samples.
	if delta.DecodeTokS > 0 {
		a.decCumSum += delta.DecodeTokS
		a.decCumCount++
	}
	if delta.PrefillTokS > 0 {
		a.preCumSum += delta.PrefillTokS
		a.preCumCount++
	}

	// Smooth bursty rates over a rolling window so prefill/decode bursts
	// don't snap to 0 between requests. Decode is a server-side windowed gauge
	// (gen_throughput) and needs only a short smoothing; prefill counters spike
	// on request completion, so it gets a longer horizon.
	decWindow := int(rateAvgWindow / a.cfg.Rate)
	if decWindow < 1 {
		decWindow = 1
	}
	preWindow := int(prefillSmoothWindow / a.cfg.Rate)
	if preWindow < 1 {
		preWindow = 1
	}
	a.decRateHist.Push(delta.DecodeTokS)
	a.preRateHist.Push(delta.PrefillTokS)
	delta.DecodeTokS = a.decRateHist.RecentAvg(decWindow)
	delta.PrefillTokS = a.preRateHist.RecentAvg(preWindow)

	delta.TTFTMs = a.lastInstTTFT
	delta.TPOTMs = a.lastInstTPOT

	delta.DecCumAvg = 0
	if a.decCumCount > 0 {
		delta.DecCumAvg = a.decCumSum / a.decCumCount
	}
	delta.PreCumAvg = 0
	if a.preCumCount > 0 {
		delta.PreCumAvg = a.preCumSum / a.preCumCount
	}

	if gpuErr == nil && snap.GPUMemTotalMB > 0 {
		a.memHist.Push(snap.GPUUsedMB / snap.GPUMemTotalMB * 100)
	}
	a.kvHist.Push(snap.KVCacheUsagePct * 100)
	a.utilHist.Push(snap.GPUUtilPct)
	a.decHist.Push(delta.DecodeTokS)
	a.preHist.Push(delta.PrefillTokS)

	// Uptime: prefer the server process start (real backend uptime). Order:
	// 1) process_start_time_seconds (vLLM, Prometheus default)
	// 2) local process probe (SGLang doesn't export it; llmtop usually runs on
	//    the same host as the server, so read the launching process directly)
	// 3) fall back to llmtop's own start time (remote)
	uptime := time.Since(a.startAt)
	if snap.StartTimeUnix > 0 {
		uptime = time.Since(time.Unix(int64(snap.StartTimeUnix), 0))
		if uptime < 0 {
			uptime = 0
		}
	} else if t, ok := serverProcessStart(); ok {
		uptime = time.Since(t)
		if uptime < 0 {
			uptime = 0
		}
	}

	backendName := "—"
	if a.backend != nil {
		backendName = a.backend.Name()
	}

	a.program.Send(ui.TickMsg{
		Backend:  backendName,
		GPUName:  a.gpuName,
		Snap:     snap,
		Delta:    delta,
		Uptime:   uptime,
		DecHist:  a.decHist.ValuesInto(),
		PreHist:  a.preHist.ValuesInto(),
		MemHist:  a.memHist.ValuesInto(),
		UtilHist: a.utilHist.ValuesInto(),
		KVHist:   a.kvHist.ValuesInto(),
	})
}

// applySlots adds the requests still running on a llama-server to snap and
// reports whether /slots answered. llama-server serves /slots by default, but
// /metrics only with --metrics.
func (a *App) applySlots(ctx context.Context, metricsURL string, snap *metrics.Snapshot, hasMetrics bool) bool {
	url, ok := backend.SlotsURL(metricsURL)
	if !ok {
		return false
	}
	body, err := a.fetcher.Probe(ctx, url)
	if err != nil {
		return false
	}
	if err := a.slots.Apply(snap, body, hasMetrics); err != nil {
		log.Printf("%v", err)
		return false
	}
	return true
}

// serverProcessStart returns the oldest local host process that serves an LLM
// backend. SGLang does not export process_start_time_seconds, and llmtop is
// usually on the same host as the server, so we read the launching process
// directly. Returns false if no matching process is found (e.g. remote target).
func serverProcessStart() (time.Time, bool) {
	out, err := exec.Command("ps", "-eo", "lstart=,args=").Output()
	if err != nil {
		return time.Time{}, false
	}
	var starts []time.Time
	for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if isServerProcess(ln) {
			if t, ok := parseProcessStart(ln); ok {
				starts = append(starts, t)
			}
		}
	}
	if len(starts) == 0 {
		return time.Time{}, false
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })
	return starts[0], true
}

// isServerProcess reports whether a ps line belongs to a known LLM server
// launch command. Keys are the actual CLI entrypoints (not bare 'vllm', which
// appears in many unrelated paths) so we only match real server processes.
func isServerProcess(line string) bool {
	for _, kw := range []string{"sglang.launch_server", "vllm serve", "llama-server", "llama.cpp/server"} {
		if strings.Contains(line, kw) {
			return true
		}
	}
	return false
}

// parseProcessStart extracts the leading lstart== field from a ps line.
// The lstart field is split on whitespace; taking the first 5 fields up to the
// year (e.g. "Mon Oct 19 08:49:16 2026") gives a parseable timestamp.
func parseProcessStart(line string) (time.Time, bool) {
	// lstart is the first token: "Mon Oct 19 08:49:16 2026". Everything after
	// is args (may contain spaces), so cut at the first occurrence of a year
	// boundary: the date is exactly the first terms. Find index by splitting.
	f := strings.Fields(line)
	if len(f) < 5 {
		return time.Time{}, false
	}
	// Format: Mon Oct 19 08:49:16 2026 args...  (date is 11 chars + year)
	startStr := strings.Join(f[:5], " ")
	// ps lstart is stamped in the host's local timezone; ParseInLocation keeps
	// that zone so time.Since is a wall-clock duration, not an offset artifact.
	t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", startStr, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// probeAlternates scans the candidate ports for a live metrics endpoint and
// records the winner in resolvedURL. It returns the winning body so the
// caller can parse it in the same tick.
func (a *App) probeAlternates(ctx context.Context) (string, bool) {
	for _, u := range a.cfg.ProbeURLs() {
		body, err := a.fetcher.Probe(ctx, u)
		if err != nil {
			continue
		}
		b, ok := backend.KnownDetect(body)
		if !ok {
			continue
		}
		a.resolvedURL = u
		if a.backend == nil {
			a.backend = b
		}
		return body, true
	}
	return "", false
}
