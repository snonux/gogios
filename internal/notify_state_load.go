package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// notifySubstituteFile is the file in StateDir that takes the place of
// notifyStateFile while that cannot be read (see loadNotifyState).
const notifySubstituteFile = "notify_state.substitute.json"

// Stamp files in StateDir that rate-limit the mails about a notification
// state that cannot be loaded or saved, which can happen in every run.
const (
	notifyLoadStamp = "notifyload.stamp"
	notifySaveStamp = "notifysave.stamp"
)

// errCorruptNotifyState is returned for a file that was read, but does not
// hold a notification state.
var errCorruptNotifyState = errors.New("corrupt notification state")

// notifyFault is a problem with the notification state files. With a stamp,
// it is mailed at most once per alertInterval.
type notifyFault struct {
	err   error
	stamp string
}

// mailNotifyFaults reports faults by mail. Run it after the report was
// mailed: each mail can take up to smtpTimeout, and the watchdog must not end
// the run before the report is out. Only a delivered mail counts for the rate
// limit, which does not work while the stamp cannot be written (e.g. the disk
// is full): the mail is then repeated in every run.
func mailNotifyFaults(conf config, faults []notifyFault) {
	for _, fault := range faults {
		log.Println("error:", fault.err)
		now := time.Now()
		if fault.stamp != "" && !alertDue(conf.StateDir, fault.stamp, now) {
			continue
		}
		subject := fmt.Sprintf("GOGIOS: An error occured: %v", fault.err)
		if err := notify(conf, subject, fault.err.Error()); err != nil {
			log.Println("error:", err)
		} else if fault.stamp != "" {
			markAlert(conf.StateDir, fault.stamp, now)
		}
	}
}

// loadNotifyState loads the notification state for a run, and returns what
// went wrong. A file that cannot be read may hold pending changes, so it is
// never overwritten. Meanwhile the runs load and save the substitute instead,
// which starts empty. The first run that can read the file again merges the
// substitute into it. If the substitute cannot be read either, nothing can be
// saved (see notifyState.blocked), and this is like a failed save in
// every run.
func loadNotifyState(conf config) (notifyState, []notifyFault) {
	ns, faults, err := openNotifyState(filepath.Join(conf.StateDir, notifyStateFile))
	sub, subFaults, subErr := openNotifyState(filepath.Join(conf.StateDir, notifySubstituteFile))
	faults = append(faults, subFaults...)
	switch {
	case subErr != nil:
		ns.blocked = subErr
	case err != nil:
		ns = sub
	case sub.found:
		// Until the merge is complete, the substitute is the newer state.
		if err = ns.absorb(sub); err != nil {
			ns = sub
		}
	}
	if err := errors.Join(err, subErr); err != nil {
		faults = append(faults, notifyFault{
			err:   fmt.Errorf("load notification state, trying again in every run: %w", err),
			stamp: notifyLoadStamp,
		})
	}
	return ns, faults
}

// openNotifyState reads the notification state in path. A corrupt file will
// never be readable again, so it is set aside for inspection, reported as a
// fault, and replaced by an empty state. The error means that path is still
// there and cannot be read.
func openNotifyState(path string) (notifyState, []notifyFault, error) {
	ns, err := readNotifyState(path)
	if !errors.Is(err, errCorruptNotifyState) {
		return ns, nil, err
	}
	aside, asideErr := setAside(path)
	if asideErr != nil {
		return ns, nil, errors.Join(err, asideErr)
	}
	fault := notifyFault{err: fmt.Errorf("%w; moved to %s, its pending changes will not be mailed", err, aside)}
	return ns, []notifyFault{fault}, nil
}

// readNotifyState reads the notification state in path. It returns an empty
// state if there is no such file (first run) and with every error. A file
// written before Pending and Handled existed loads with both empty.
func readNotifyState(path string) (notifyState, error) {
	empty := func() notifyState {
		return notifyState{
			stateFile:   path,
			CheckStates: make(map[string]int),
			Pending:     make(map[string][]pendingChange),
			Handled:     make(map[string]handledStatus),
		}
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return empty(), nil
	}
	if err != nil {
		return empty(), err
	}
	loaded := notifyState{stateFile: path, found: true}
	if err := json.Unmarshal(data, &loaded); err != nil {
		return empty(), fmt.Errorf("%w in %s: %w", errCorruptNotifyState, path, err)
	}
	loaded.makeMaps()
	return loaded, nil
}

// makeMaps creates the maps that the file did not have (or had as null), so
// they can be written to.
func (ns *notifyState) makeMaps() {
	if ns.CheckStates == nil {
		ns.CheckStates = make(map[string]int)
	}
	if ns.Pending == nil {
		ns.Pending = make(map[string][]pendingChange)
	}
	if ns.Handled == nil {
		ns.Handled = make(map[string]handledStatus)
	}
}

// setAside renames path to a new, unique name next to it and returns that.
// The name is reserved with an empty file first, since a rename would
// overwrite the file of an earlier call.
func setAside(path string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".corrupt.*")
	if err != nil {
		return "", fmt.Errorf("set aside %s: %w", path, err)
	}
	aside := f.Name()
	if err = f.Close(); err == nil {
		err = os.Rename(path, aside)
	}
	if err != nil {
		_ = os.Remove(aside) // still the empty file
		return "", fmt.Errorf("set aside %s: %w", path, err)
	}
	return aside, nil
}

// absorb merges the substitute sub, which is newer, into ns, saves ns and
// removes sub's file. If the run dies in between, the next one merges sub
// again. That changes nothing, as changes already in Pending are skipped.
func (ns *notifyState) absorb(sub notifyState) error {
	for name, changes := range sub.Pending {
		for _, change := range changes {
			if !slices.Contains(ns.Pending[name], change) {
				ns.Pending[name] = append(ns.Pending[name], change)
			}
		}
	}
	ns.Handled = sub.Handled
	if sub.LastNotifyEpoch > ns.LastNotifyEpoch {
		ns.LastNotifyEpoch, ns.CheckStates = sub.LastNotifyEpoch, sub.CheckStates
	}
	if err := ns.persist(); err != nil {
		return err
	}
	return os.Remove(sub.stateFile)
}
