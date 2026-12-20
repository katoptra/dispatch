package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/katoptra/dispatch/schedules"
)

// stateFile contains the last dispatched slot of each job, by job id.
const stateFile = "state.json"

// clockSkew is the maximum difference that Tick accepts between the clock of the host and
// the clock of GitHub. GitHub gives the time of a run from its clock. If that time is not
// more than clockSkew before a slot, the run counts for that slot. Thus, a host clock that
// is ahead of GitHub cannot cause a second run for a slot.
const clockSkew = time.Minute

// tickInterval is the interval of the timer in module.nix.
const tickInterval = 5 * time.Minute

// dispatchTime is the minimum time that a tick must have when it records its slots. The
// token and the questions to GitHub use the same time as the dispatches. A dispatch that
// has no time after the record of its slot loses that slot. Thus, a tick with less time
// dispatches nothing, and the next tick dispatches those slots. dispatchTime is the 30 s of
// one request and a margin. With more, the last retry of the token request has no use.
const dispatchTime = 35 * time.Second

// State is a map from a job id to the last dispatched slot of that job, in UTC. The zero
// time tells that GitHub has no run for the job. A job with no entry is unknown: the
// scheduler does not know its last run, and Tick asks GitHub.
type State map[string]time.Time

// LoadState reads the state file in dir. A missing file is empty state: the first tick
// after a boot, when each job is unknown. A file that it cannot read, or that has an
// incorrect format, is an error, not empty state. This is because the scheduler does not
// continue from a record that it cannot read.
func LoadState(dir string) (State, error) {
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("state file %s is corrupt: %w", filepath.Join(dir, stateFile), err)
	}
	// json.Unmarshal accepts `null`. But a `null` file is not a missing file: LoadState
	// gives an error for it, not empty state.
	if s == nil {
		return nil, fmt.Errorf("state file %s holds no object", filepath.Join(dir, stateFile))
	}
	return s, nil
}

// SaveState replaces the state file in dir in one step. After a crash, dir contains the
// full previous file or the full new file.
func SaveState(dir string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, stateFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after os.Rename
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, stateFile)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Fire is one job to dispatch for one slot.
type Fire struct {
	Job  schedules.Job
	Slot time.Time
}

// Plan gives the jobs to dispatch at now. A job is in the result if its latest slot is
// after its recorded slot. If there are one or more slots after the recorded slot, the job
// is in the result one time, for the latest slot. An unknown job is not in the result.
func Plan(jobs []schedules.Job, s State, now time.Time) (fires []Fire, warnings []string) {
	for _, j := range jobs {
		due, ok := j.Slots.Latest(now)
		last, seen := s[j.ID()]
		switch {
		case !ok || !seen:
		case due.After(last):
			fires = append(fires, Fire{j, due})
		case last.After(due):
			warnings = append(warnings, fmt.Sprintf(
				"%s: state records slot %s, after the latest slot %s; is the clock behind? not firing",
				j.ID(), stamp(last), stamp(due)))
		}
	}
	return fires, warnings
}

// slotOf gives the slot that a run of j counts for. created is the time at which GitHub made
// the run. The result is the latest slot of j that is not more than clockSkew after created.
func slotOf(j schedules.Job, created time.Time) time.Time {
	slot, _ := j.Slots.Latest(created.Add(clockSkew))
	return slot
}

// next is the state to write before Tick dispatches fires. It keeps the entry of each job
// in jobs, and it records the slot of each fire. It does not keep the entry of a job that
// is not in jobs.
func next(jobs []schedules.Job, s State, fires []Fire) State {
	n := State{}
	for _, j := range jobs {
		if t, ok := s[j.ID()]; ok {
			n[j.ID()] = t
		}
	}
	for _, f := range fires {
		n[f.Job.ID()] = f.Slot
	}
	return n
}

// Dispatcher starts workflow runs, and it reads the last run of a workflow. Prepare does the
// steps that start no run (the credentials). Thus, if Prepare gives an error, Tick can stop
// before it records the slots. LastRun gives the time at which GitHub made the last run that
// a dispatch started. found is false if the workflow has no such run. Dispatch starts one
// run.
type Dispatcher interface {
	Prepare(ctx context.Context) error
	LastRun(ctx context.Context, repo, file string) (created time.Time, found bool, err error)
	Dispatch(ctx context.Context, repo, file string) error
}

// Tick is one tick of the timer: lock, load, plan, record, dispatch, and then ask. Each
// error goes to log. The caller reads log.Errors() for the exit code and the ping.
//
// Tick records the slots before it dispatches. Thus, after a crash or an error from
// Dispatch, that slot gets no run. A slot does not get two runs: a maximum of one run for
// each slot. Tick does Prepare before it records the slots. Thus, if GitHub or the network
// is not available before a run can start, the slot gets its run at the next tick, after
// five minutes.
//
// The state is in dir, which is in memory. Thus, a disk that does not complete a write
// cannot make a dispatch late. After a boot, dir is empty and each job is unknown. Tick
// asks GitHub for the last run of each unknown job, and it records the slot of that run.
// Thus, a boot does not start a job again for a slot that has a run. If GitHub does not
// answer for a job, that job stays unknown and does not start at this tick.
//
// Tick first dispatches the jobs that the state has, and then it asks about the unknown
// jobs. Thus, a slow answer about one job cannot make a different job late.
//
// A dry run writes nothing and dispatches nothing. It asks GitHub only if d is not nil.
func Tick(ctx context.Context, dir string, jobs []schedules.Job, now time.Time, d Dispatcher, dryRun bool, log *Log) {
	unlock, err := lock(dir)
	if err != nil {
		log.Error("%v", err)
		return
	}
	defer unlock()

	s, err := LoadState(dir)
	if err != nil {
		log.Error("%v; nothing fired, and nothing will until it is repaired or removed by hand", err)
		return
	}
	if dryRun {
		if d != nil {
			ask(ctx, jobs, s, now, d, log)
		}
		report(jobs, s, now, log)
		return
	}
	s = fire(ctx, dir, jobs, jobs, s, now, d, log)
	learned := ask(ctx, jobs, s, now, d, log)
	if len(learned) == 0 {
		return
	}
	s = next(jobs, s, nil)
	if err := SaveState(dir, s); err != nil {
		log.Error("save state: %v; nothing fired", err)
		return
	}
	fire(ctx, dir, jobs, learned, s, now, d, log)
}

// fire dispatches each job in due that Plan gives for now. It gets the token, makes sure
// that the tick has time, records the slots, and dispatches. It gives the state after the
// record. jobs is the full list, for the state.
func fire(ctx context.Context, dir string, jobs, due []schedules.Job, s State, now time.Time, d Dispatcher, log *Log) State {
	fires, warnings := Plan(due, s, now)
	for _, w := range warnings {
		log.Warn("%s", w)
	}
	if len(fires) == 0 {
		return s
	}
	err := d.Prepare(ctx)
	if dl, ok := ctx.Deadline(); err == nil && ok && time.Until(dl) < dispatchTime {
		err = fmt.Errorf("less than %s of the time of this tick is left", dispatchTime)
	}
	if err != nil {
		log.Error("%v; nothing fired or recorded, the next tick tries again", err)
		return s
	}
	n := next(jobs, s, fires)
	if err := SaveState(dir, n); err != nil {
		log.Error("save state: %v; nothing fired", err)
		return s
	}
	for _, f := range fires {
		if err := d.Dispatch(ctx, f.Job.Repo, f.Job.File); err != nil {
			log.Error("dispatch %s for slot %s: %v; that slot is lost", f.Job.ID(), stamp(f.Slot), err)
			continue
		}
		log.Info("fired %s for slot %s", f.Job.ID(), stamp(f.Slot))
	}
	return n
}

// ask asks GitHub for the last run of each unknown job, and it puts the slot of that run in
// s. It gives the jobs for which GitHub gave an answer. A job with no answer stays unknown.
//
// GitHub gets one request for each job, with no retry: the next tick asks again. The first
// job is a different one at each tick. Thus, a job with no answer cannot stop the question
// about each job after it.
func ask(ctx context.Context, jobs []schedules.Job, s State, now time.Time, d Dispatcher, log *Log) (learned []schedules.Job) {
	var unknown []schedules.Job
	for _, j := range jobs {
		if _, ok := s[j.ID()]; !ok {
			unknown = append(unknown, j)
		}
	}
	if len(unknown) == 0 || ctx.Err() != nil {
		return nil
	}
	if err := d.Prepare(ctx); err != nil {
		log.Error("%v; GitHub got no question about %d unknown jobs, the next tick tries again", err, len(unknown))
		return nil
	}
	first := int(now.Unix()/int64(tickInterval/time.Second)) % len(unknown)
	for i := range unknown {
		j := unknown[(first+i)%len(unknown)]
		if ctx.Err() != nil {
			break
		}
		created, found, err := d.LastRun(ctx, j.Repo, j.File)
		if err != nil {
			log.Error("last run of %s: %v; it does not start at this tick, and the next tick asks again", j.ID(), err)
			continue
		}
		s[j.ID()] = time.Time{}
		if found {
			s[j.ID()] = slotOf(j, created)
		}
		learned = append(learned, j)
		log.Info("asked GitHub for %s: last fired %s", j.ID(), lastFired(s, j))
	}
	return learned
}

// report prints the result of a dry run: each job that is due, and each unknown job.
func report(jobs []schedules.Job, s State, now time.Time, log *Log) {
	fires, warnings := Plan(jobs, s, now)
	for _, w := range warnings {
		log.Warn("%s", w)
	}
	for _, f := range fires {
		log.Info("due %s for slot %s (last fired %s)", f.Job.ID(), stamp(f.Slot), lastFired(s, f.Job))
	}
	unknown := 0
	for _, j := range jobs {
		if _, ok := s[j.ID()]; !ok {
			unknown++
			log.Info("unknown %s: no recorded slot, a tick asks GitHub for its last run", j.ID())
		}
	}
	if len(fires) == 0 && unknown == 0 {
		log.Info("nothing due")
	}
}

// lock gets an exclusive flock on the directory dir, not on a file in it. systemd does not
// start a oneshot unit while that unit operates. The flock also prevents two ticks at the
// same time when you start the binary manually.
func lock(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state directory: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: another tick holds it: %w", dir, err)
	}
	return func() { f.Close() }, nil
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04Z") }

func lastFired(s State, j schedules.Job) string {
	if t, ok := s[j.ID()]; ok && !t.IsZero() {
		return stamp(t)
	}
	return "never"
}

// Log writes to the journal through stdout and stderr. It keeps the errors for the ping.
// When systemd starts the binary (JOURNAL_STREAM is set), the warning and error lines have
// the sd-daemon priority prefix. Thus, `journalctl -p err` finds the errors.
type Log struct {
	Out, Err io.Writer
	Journal  bool
	errs     []string
}

func (l *Log) Info(format string, a ...any) { fmt.Fprintf(l.Out, format+"\n", a...) }

func (l *Log) Warn(format string, a ...any) { l.write(l.Err, "<4>", format, a...) }

func (l *Log) Error(format string, a ...any) {
	l.errs = append(l.errs, fmt.Sprintf(format, a...))
	l.write(l.Err, "<3>", format, a...)
}

func (l *Log) write(w io.Writer, prio, format string, a ...any) {
	if !l.Journal {
		prio = ""
	}
	fmt.Fprintf(w, prio+format+"\n", a...)
}

// Errors gives each error that Error recorded before this call.
func (l *Log) Errors() []string { return l.errs }
