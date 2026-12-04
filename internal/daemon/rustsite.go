package daemon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"flock/internal/config"
	"flock/internal/rust"
	"flock/internal/supervisor"
	"flock/internal/web"
)

// rustInstall is the install of Rust and the Laravel CLI that the first Laravel for Rust site
// starts. A failed one isn't retried by itself: `flock rust install` tries again.
type rustInstall struct {
	mu      sync.Mutex
	running bool
	started time.Time
	err     string
}

// laravelCLI is the daemon keeping the Laravel CLI installed and current: it comes with Flock, as
// Composer does, so `laravel new` works before there is a site, and follows the manifest's newest.
type laravelCLI struct {
	mu      sync.Mutex
	running bool
	// failures counts the installs that failed in a row, and retry is the timer of the next try:
	// a download that fails (no network at start) is tried again, at longer and longer intervals.
	failures int
	retry    *time.Timer
}

// laravelRetry is how long after its n-th failure in a row the install is tried again: a minute,
// doubling up to an hour.
func laravelRetry(n int) time.Duration {
	return min(time.Minute<<min(n-1, 6), time.Hour)
}

// ensureLaravelCLI installs the newest Laravel CLI the channel has, unless it is installed. It
// doesn't block on the download. It runs at start, after every manifest fetch that changed
// something, and again a while after an install that failed. The Rust toolchain isn't installed here: it is big, and comes when it is first needed.
func (d *daemon) ensureLaravelCLI() {
	if d.binaries == nil {
		return
	}
	latest, ok := rust.Latest(d.binaries.Manifest(), rust.CLI)
	if !ok || latest.Version == rust.Installed(d.root, rust.CLI) {
		return
	}
	l := &d.laravel
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		return
	}
	if l.retry != nil {
		l.retry.Stop()
		l.retry = nil
	}
	l.running = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_, err := (&rust.Installer{Root: d.root, Catalog: d.binaries}).Install(ctx, rust.CLI)
		l.mu.Lock()
		l.running = false
		if err != nil {
			l.failures++
			l.retry = time.AfterFunc(laravelRetry(l.failures), d.ensureLaravelCLI)
		} else {
			l.failures = 0
		}
		l.mu.Unlock()
		if err == nil {
			// A Rust site waiting for it loses its problem.
			_ = d.reload()
		}
	}()
}

// rustInstalling reports whether the install runs, and for how many seconds.
func (d *daemon) rustInstalling() (seconds int, running bool) {
	r := &d.rust
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.running {
		return 0, false
	}
	return int(time.Since(r.started).Seconds()), true
}

// devSiteProblem is what keeps a site's dev server from starting, found on reload. env is the
// environment the server runs with.
func (d *daemon) devSiteProblem(site config.Site, env []string) string {
	if site.Kind() != config.TypeRust {
		return nodeSiteProblem(site)
	}
	if runningAsRoot() {
		return "Flock runs as root here, and doesn't run a project's dev server with root's rights"
	}
	path := ""
	for _, kv := range env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	// The user's own Rust (rustup) does; the Laravel CLI is Flock's (see package rust).
	var missing []string
	if rust.BinDir(d.root) == "" && rust.UserTool(path, filepath.Join(d.root, "bin"), "cargo") == "" {
		missing = append(missing, rust.Toolchain)
	}
	if rust.Binary(d.root, rust.CLITool) == "" {
		missing = append(missing, rust.CLI)
	}
	if len(missing) > 0 {
		running, failed := d.installRust(missing)
		switch {
		case running:
			return fmt.Sprintf("Flock is installing Rust and the Laravel CLI: %s starts once they are there", site.Name)
		case failed != "":
			return fmt.Sprintf("Rust and the Laravel CLI couldn't be installed (%s): run `flock rust install` to try again", failed)
		}
		return fmt.Sprintf("Rust and the Laravel CLI aren't installed: run `flock rust install`, %s needs them", site.Name)
	}
	if !rust.HasCompiler() {
		return "Rust builds with the system's C compiler, which isn't installed: " + rust.CompilerHint()
	}
	return ""
}

// installRust starts installing the packages a Rust site lacks, unless an install runs or failed.
// It reports whether one runs now, and why the last one failed. A finished install reloads, so
// the sites lose their problem.
func (d *daemon) installRust(packages []string) (running bool, failed string) {
	r := &d.rust
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running || r.err != "" || d.binaries == nil {
		return r.running, r.err
	}
	r.running, r.started = true, time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		installer := &rust.Installer{Root: d.root, Catalog: d.binaries}
		var err error
		for _, pkg := range packages {
			if _, err = installer.Install(ctx, pkg); err != nil {
				break
			}
		}
		r.mu.Lock()
		r.running = false
		if err != nil {
			r.err = err.Error()
		}
		r.mu.Unlock()
		_ = d.reload()
	}()
	return true, ""
}

// devCommand is the command a site's dev server is shown with: what Flock runs, without the build
// Flock puts before a Rust app's (see rustShell).
func devCommand(site config.Site, spec supervisor.Spec) string {
	if site.Kind() == config.TypeRust {
		return rustCommand
	}
	return spec.Shell
}

// The lines rustShell prints into the dev server's log: where a run's build begins, and where its
// laravel dev does.
const (
	rustBuildMarker = "Flock: building the app"
	rustStartMarker = "Flock: starting the dev server"
)

// rustBuildSeen is what a Rust site's build was doing when its log was last read.
type rustBuildSeen struct {
	at            time.Time
	phase, detail string
	count, total  int
	output        string
}

// rustWaking fills in what a starting Rust site waits for: its build, read from the dev server's
// log. The web server asks with every request, so a reading is kept for a second.
func (d *daemon) rustWaking(site string, spec supervisor.Spec, waking *web.Waking) {
	r := &d.node
	r.mu.Lock()
	seen, started := r.builds[site], r.started[site]
	r.mu.Unlock()
	if time.Since(seen.at) > time.Second {
		seen = rustBuildSeen{at: time.Now()}
		var first bool
		seen.phase, seen.detail, seen.count, seen.output, first = rustBuild(logTail(spec.LogFile, 256<<10))
		if first {
			seen.total = lockedCrates(spec.Dir)
		}
		r.mu.Lock()
		r.builds[site] = seen
		r.mu.Unlock()
	}
	waking.Phase, waking.Detail, waking.Count, waking.Total, waking.Output = seen.phase, seen.detail, seen.count, seen.total, seen.output
	if !started.IsZero() {
		waking.Elapsed = int(time.Since(started).Seconds())
	}
}

// logTail is the end of a log file, at most n bytes of it.
func logTail(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > n {
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	return data
}

// lockedCrates is how many crates a project's Cargo.lock lists: about how many a first build
// compiles (some are for other platforms). 0 when there is no Cargo.lock.
func lockedCrates(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "Cargo.lock"))
	if err != nil {
		return 0
	}
	return bytes.Count(data, []byte("[[package]]"))
}

var (
	ansiEscape    = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	cargoCompiles = regexp.MustCompile(`^\s*Compiling (\S+(?: v\S+)?)`)
	cargoFetches  = regexp.MustCompile(`^\s*(Updating|Downloading|Downloaded|Locking|Adding)\b`)
	cargoError    = regexp.MustCompile(`^error(\[E\d+\])?:`)
	cargoDone     = regexp.MustCompile("^\\s*(Finished|Running) `")
)

// rustBuild reads what a Rust site's build is doing from the end of its dev server's log (see
// rustShell): the phase (web.PhaseCompiling, web.PhaseBuildFailed, or "" when the build is done
// and the server is coming up), what is being compiled, how many crates the run's first build
// compiled, the output's last lines, and whether it is that first build, which is measured
// against the crates the project has (a rebuild compiles only what changed).
//
// Flock's own build comes first, its lines as cargo prints them. Then laravel dev's, each line
// with the process it is from: the server's are the ones that count, also when it rebuilds after
// a change to the code.
func rustBuild(log []byte) (phase, detail string, count int, output string, first bool) {
	lines := strings.Split(ansiEscape.ReplaceAllString(strings.ReplaceAll(string(log), "\r", ""), ""), "\n")
	begin, start := -1, -1
	for i, line := range lines {
		switch strings.TrimSpace(line) {
		case rustBuildMarker:
			begin, start = i, -1
		case rustStartMarker:
			start = i
		}
	}

	// Flock's build: from its marker to laravel dev's, or to the end while it runs.
	failed := false
	if begin >= 0 {
		end := len(lines)
		if start >= 0 {
			end = start
		}
		for _, line := range lines[begin+1 : end] {
			switch m := cargoCompiles.FindStringSubmatch(line); {
			case m != nil:
				count, detail = count+1, m[1]
			case cargoFetches.MatchString(line):
				detail = "Downloading crates"
			case strings.Contains(line, "Blocking waiting for file lock"):
				detail = "Waiting for another build"
			case cargoError.MatchString(line):
				failed = true
			}
		}
		if start < 0 {
			return web.PhaseCompiling, detail, count, lastLines(lines[begin+1:], 12), true
		}
	}

	// laravel dev: what its server last said decides. Without Flock's markers in the tail (a
	// server that has run for long), all of it is laravel dev's.
	phase, detail = "", ""
	if failed {
		phase = web.PhaseBuildFailed
	}
	rebuilt := 0
	// What the server's cargo said in its last build: the output to show, without the lines of the
	// queue worker and Vite in between (the worker's build fails with the same errors).
	var said []string
	if begin >= 0 && start >= 0 {
		said = lines[begin+1 : start]
	}
	for _, line := range lines[start+1:] {
		line, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "[server]")
		if !ok {
			continue
		}
		line = strings.TrimPrefix(line, " ")
		if !strings.Contains(line, "[nodemon]") && !strings.Contains(line, "Blocking waiting for file lock") {
			said = append(said, line)
		}
		switch m := cargoCompiles.FindStringSubmatch(line); {
		case m != nil:
			rebuilt++
			phase, detail = web.PhaseCompiling, m[1]
		case strings.Contains(line, "[nodemon] starting") || strings.Contains(line, "[nodemon] restarting"):
			rebuilt, said = 0, nil
			phase, detail = web.PhaseCompiling, ""
		case cargoError.MatchString(strings.TrimSpace(line)) || strings.Contains(line, "[nodemon] app crashed"):
			phase, detail = web.PhaseBuildFailed, ""
		case cargoDone.MatchString(line) || strings.Contains(line, "Server running"):
			phase, detail = "", ""
		}
	}
	switch phase {
	case web.PhaseBuildFailed:
		return phase, "", 0, lastLines(said, 60), false
	case web.PhaseCompiling:
		return phase, detail, rebuilt, lastLines(said, 12), false
	}
	return "", "", 0, "", false
}

// lastLines is the last n lines that say something, none longer than fits the page.
func lastLines(lines []string, n int) string {
	var out []string
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		line := strings.TrimRight(lines[i], " \t")
		if strings.TrimSpace(line) == "" || strings.TrimSpace(line) == rustBuildMarker || strings.TrimSpace(line) == rustStartMarker {
			continue
		}
		if len(line) > 240 {
			line = line[:240] + "…"
		}
		out = append(out, line)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return strings.Join(out, "\n")
}
