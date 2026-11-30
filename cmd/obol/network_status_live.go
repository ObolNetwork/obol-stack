package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/network"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"golang.org/x/term"
)

const (
	// spinnerTick is how often a live frame redraws its spinner.
	spinnerTick = 100 * time.Millisecond
	// staleSizeWait is how long a one-shot on a terminal waits for a new
	// size measurement when an older one is known; past it the stale size
	// is shown and a detached refresh updates the cache for next time.
	staleSizeWait = 3 * time.Second
	// exitInterrupted is the conventional exit status after Ctrl-C.
	exitInterrupted = 130
)

func terminalHeight() int {
	if _, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && h > 0 {
		return h
	}

	return 0
}

// canDrawLive reports whether one-shot human output may redraw in place:
// a real, sized, color-capable terminal. Everything else (JSON, pipes,
// NO_COLOR, TERM=dumb, --quiet) waits for the whole report and prints it
// once.
func canDrawLive(u *ui.UI) bool {
	t := os.Getenv("TERM")

	return u.IsTTY() && !u.IsJSON() && !u.IsQuiet() && !ui.ColorDisabled() &&
		t != "" && t != "dumb" && terminalHeight() > 0 && terminalWidth() > 0
}

// liveFrame redraws a frame in place: cursor up over the previous frame,
// clear to the end of the screen, print. A frame taller than the
// terminal can't be redrawn (rows that scrolled off are out of reach), so
// once one doesn't fit the last frame is erased, one static notice line
// is shown, and nothing more is drawn until finish replaces the notice
// with the final frame.
type liveFrame struct {
	out    io.Writer
	width  func() int
	height func() int // nil or 0: no limit (--watch)

	drawn    int
	overflow bool
}

func (l *liveFrame) fits(lines int) bool {
	if l.height == nil {
		return true
	}

	h := l.height()

	return h <= 0 || lines < h
}

func (l *liveFrame) erase() {
	if l.drawn > 0 {
		fmt.Fprintf(l.out, "\x1b[%dA\r\x1b[J", l.drawn)
		l.drawn = 0
	}
}

// overflowNotice stands in for a frame too tall to redraw, so the screen
// isn't blank until the final frame (which erases it).
const overflowNotice = "Checking network status (measuring data sizes)…"

func (l *liveFrame) draw(frame string) {
	if l.overflow {
		return
	}

	lines := physicalLines(frame, l.width())
	if !l.fits(lines) {
		l.erase()
		l.overflow = true

		if w := l.width(); w <= 0 || len([]rune(overflowNotice)) < w {
			fmt.Fprintln(l.out, ui.Paint("dim", overflowNotice))
			l.drawn = 1
		}

		return
	}

	l.erase()
	fmt.Fprint(l.out, frame)
	l.drawn = lines
}

// finish replaces the live frame with the final one (or prints it once
// after an overflow).
func (l *liveFrame) finish(frame string) {
	if !l.overflow {
		l.draw(frame)
	}

	if l.overflow {
		l.erase() // the notice
		fmt.Fprint(l.out, frame)
	}
}

// gatherLive runs gather, drawing a frame for every progressive update and
// every spinner tick, until gather returns (ok) or ctx ends (interrupted;
// the last frame is left on screen). Gather's OnUpdate runs under its lock,
// so it only hands the latest snapshot over; this goroutine does all the
// drawing.
func gatherLive(ctx context.Context, gather func(onUpdate func(network.StatusReport)) network.StatusReport,
	render func(r network.StatusReport, spinner string) string, lf *liveFrame, tick time.Duration,
) (network.StatusReport, bool) {
	updates := make(chan network.StatusReport, 1)
	onUpdate := func(r network.StatusReport) {
		select { // latest wins; calls are serialized, so this can't block
		case <-updates:
		default:
		}
		updates <- r
	}

	done := make(chan network.StatusReport, 1)

	go func() { done <- gather(onUpdate) }()

	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	var (
		latest network.StatusReport
		have   bool
		frame  int
	)

	for {
		select {
		case r := <-updates:
			latest, have = r, true
			lf.draw(render(latest, ui.SpinnerFrame(frame)))
		case <-ticker.C:
			frame++
			if have {
				lf.draw(render(latest, ui.SpinnerFrame(frame)))
			}
		case r := <-done:
			return r, true
		case <-ctx.Done():
			return latest, false
		}
	}
}

// liveStatus is a one-shot `network status` on a terminal: the first frame
// as soon as anything is known, redrawn as probes report and the spinner
// turns, then a static final frame. Ctrl-C restores the cursor and returns
// interrupted=true. refresh starts a detached refresh of stale data sizes
// (nil: none).
func liveStatus(ctx context.Context, prober *network.NodeProber, deployments []network.Deployment, opts network.StatusOptions,
	ro renderOptions, out io.Writer, width, height func() int, refresh func() bool,
) (report network.StatusReport, interrupted bool) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprint(out, "\x1b[?25l") // hide the cursor while redrawing
	defer fmt.Fprint(out, "\x1b[?25h")

	lf := &liveFrame{out: out, width: width, height: height}

	render := func(r network.StatusReport, spinner string) string {
		o := ro
		o.Spinner = spinner

		return renderStatus(r, o)
	}

	report, ok := gatherLive(ctx, func(onUpdate func(network.StatusReport)) network.StatusReport {
		probeCtx, cancel := context.WithTimeout(ctx, statusBudget)
		defer cancel()

		o := opts
		o.OnUpdate = onUpdate

		return prober.Gather(probeCtx, deployments, o)
	}, render, lf, spinnerTick)
	if !ok {
		return report, true // the last frame stays; the deferred write restores the cursor
	}

	fillUpstreamCounts(&report)

	if refresh != nil && hasStaleSizes(report) {
		ro.BackgroundRefresh = refresh()
	}

	lf.finish(render(report, ""))

	return report, false
}

func hasStaleSizes(r network.StatusReport) bool {
	for _, n := range r.Nodes {
		if n.Storage != nil && n.Storage.Stale {
			return true
		}
	}

	return false
}

// startSizeRefresh re-measures data sizes in a detached
// `obol network status --refresh-sizes [<arg>]` so the cache is current
// next time, without making this command wait for a slow du. One refresh
// at a time per state dir (TryLockRefresh); the child removes the lock.
// Reports whether a refresh was started.
var startSizeRefresh = func(cfg *config.Config, arg string) bool {
	cache := network.NewSizeCache(cfg.StateDir)

	release, ok := cache.TryLockRefresh(time.Now())
	if !ok {
		return false
	}

	exe, err := os.Executable()
	if err != nil {
		release()
		return false
	}

	args := []string{"-q", "network", statusCommandName, "--refresh-sizes"} //nolint:goconst // argv of the child
	if arg != "" {
		args = append(args, arg)
	}

	cmd := exec.Command(exe, args...)                    //nolint:noctx // detached on purpose: must outlive this process
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // survives Ctrl-C and the terminal closing
	// Stdin/Stdout/Stderr nil: /dev/null.
	if err := cmd.Start(); err != nil {
		release()
		return false
	}

	_ = cmd.Process.Release()

	return true
}

// refreshSizes is the detached child behind startSizeRefresh: measure,
// write the cache, release the lock. Bounded (SizeRefreshBound) so it
// can't linger, but long enough for du over a large node's data.
func refreshSizes(ctx context.Context, cfg *config.Config, deployments []network.Deployment) {
	cache := network.NewSizeCache(cfg.StateDir)
	defer cache.UnlockRefresh()

	ctx, cancel := context.WithTimeout(ctx, network.SizeRefreshBound)
	defer cancel()

	network.NewKubectlNodeProber(cfg).MeasureSizes(ctx, deployments)
}
