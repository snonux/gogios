package internal

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// Bounds that keep one run from holding the run lock indefinitely, and make a
// lock that is held anyway visible instead of silently skipping every run.
const (
	// runGrace is the time a run gets after its Timeout to persist, mail
	// and publish before the watchdog ends the process.
	runGrace = 2 * time.Minute
	// lockStaleMargin is added to the longest healthy run (Timeout +
	// runGrace) before a held lock counts as stuck.
	lockStaleMargin = 5 * time.Minute
	// alertInterval rate-limits the stuck-lock mail, which every skipped
	// run (each cron interval) would otherwise send, and the mails about
	// the notification state (see notifyFault).
	alertInterval = time.Hour
	// lockAlertStamp is the file in StateDir whose mtime records the last
	// stuck-lock mail.
	lockAlertStamp = "lockalert.stamp"
)

// startWatchdog calls onExpire once limit has passed, unless the returned
// stop function was called first. Run uses it to end the process (the kernel
// then releases the flock) when a hang that ignores the run's context, e.g.
// a stuck write, would otherwise keep it alive.
func startWatchdog(limit time.Duration, onExpire func()) (stop func()) {
	t := time.AfterFunc(limit, onExpire)
	return func() { t.Stop() }
}

// handleLockedRun deals with a plain run that found the lock taken. Normally
// another run is just busy, and skipping is right. When the lock has been
// held for longer than staleAfter, the holder is stuck and this node is not
// monitoring anything: that is reported on stderr (the returned error), and
// by mail through send at most once per alertInterval.
func handleLockedRun(conf config, now time.Time, staleAfter time.Duration, send func(subject, body string) error) error {
	pid, since, err := runLockHolder(conf.StateDir)
	if err != nil {
		log.Printf("Skipping run: %v (%v)", errRunLocked, err)
		return nil
	}
	held := now.Sub(since).Truncate(time.Second)
	if held <= staleAfter {
		log.Printf("Skipping run: %v (PID %d, held for %v)", errRunLocked, pid, held)
		return nil
	}

	stuck := fmt.Errorf("run lock in %s held by PID %d since %s (%v > %v): every run is skipped, %s is not monitoring",
		conf.StateDir, pid, since.Format(time.RFC3339), held, staleAfter, conf.hostname)
	if alertDue(conf.StateDir, lockAlertStamp, now) {
		subject := fmt.Sprintf("GOGIOS: runs on %s stuck behind the run lock", conf.hostname)
		body := stuck.Error() + "\n\nKill the stuck process (or remove it) to resume monitoring.\n"
		if err := send(subject, body); err != nil {
			log.Println("error: stuck-lock mail:", err)
		} else {
			markAlert(conf.StateDir, lockAlertStamp, now)
		}
	}
	return stuck
}

// alertDue reports whether the last mail recorded by the file stamp in
// stateDir is older than alertInterval (or there was none).
func alertDue(stateDir, stamp string, now time.Time) bool {
	info, err := os.Stat(filepath.Join(stateDir, stamp))
	return err != nil || now.Sub(info.ModTime()) >= alertInterval
}

// markAlert records now as the time of the last mail in the mtime of the file
// stamp in stateDir.
func markAlert(stateDir, stamp string, now time.Time) {
	path := filepath.Join(stateDir, stamp)
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		log.Printf("warning: %s: %v", stamp, err)
		return
	}
	if err := os.Chtimes(path, now, now); err != nil {
		log.Printf("warning: %s: %v", stamp, err)
	}
}

// removeStaleTemps deletes the temporary files writeFileAtomic leaves behind
// when a run dies between creating and renaming them (e.g. ended by the
// watchdog). Call it only while holding the run lock: no other run can be
// writing them then.
func removeStaleTemps(conf config) {
	targets := []string{
		filepath.Join(conf.StateDir, "state.json"),
		filepath.Join(conf.StateDir, "report.txt"),
		filepath.Join(conf.StateDir, notifyStateFile),
		filepath.Join(conf.StateDir, notifySubstituteFile),
	}
	if conf.HTMLStatusFile != "" {
		targets = append(targets, conf.HTMLStatusFile, jsonReportPath(conf.HTMLStatusFile))
	}
	for _, target := range targets {
		matches, err := filepath.Glob(target + ".*.tmp")
		if err != nil {
			continue // only a malformed pattern errors
		}
		for _, tmp := range matches {
			if err := os.Remove(tmp); err != nil {
				log.Println("warning: remove stale temp file:", err)
			} else {
				log.Println("Removed stale temp file", tmp)
			}
		}
	}
}
