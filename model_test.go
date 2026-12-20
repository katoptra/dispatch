package main

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/katoptra/dispatch/schedules"
)

// modelRun is one run in the model of GitHub: the time of the run by the clock of GitHub,
// and the slot for which the scheduler dispatched it. A manual run has no slot.
type modelRun struct{ created, slot time.Time }

// model is GitHub and its faults for TestRandomHistories. offset is the difference between
// the clock of GitHub and the clock of the host. GitHub lists a run lag after it made the
// run. faulted tells that a fault occurred in the tick.
type model struct {
	r        *rand.Rand
	dir      string
	jobs     map[string]schedules.Job
	now      time.Time
	offset   time.Duration
	lag      time.Duration
	faults   bool
	faulted  bool
	runs     map[string][]modelRun
	lost     map[string]map[time.Time]bool
	problems []string
}

// refSlot gives the latest slot of j at or before t. It does not use Slot.Latest, and thus
// the model does not get its slots from the code that it examines.
func refSlot(j schedules.Job, t time.Time) time.Time {
	m := t.UTC().Truncate(time.Hour).Add(schedules.Minute * time.Minute)
	for m.After(t) || j.Slots&(1<<m.Hour()) == 0 {
		m = m.Add(-time.Hour)
	}
	return m
}

// covers gives the latest slot that the run counts for: the slot of its dispatch, or the
// slot that is not more than one minute after the time of the run. That minute is the rule
// in CLAUDE.md, not the constant in tick.go.
func covers(j schedules.Job, x modelRun) time.Time {
	if s := refSlot(j, x.created.Add(time.Minute)); s.After(x.slot) {
		return s
	}
	return x.slot
}

func (m *model) fault(oneIn int) bool {
	if m.faults && m.r.Intn(oneIn) == 0 {
		m.faulted = true
		return true
	}
	return false
}

func (m *model) Prepare(context.Context) error {
	if m.fault(15) {
		return errors.New("installation token: 503")
	}
	return nil
}

// LastRun gives the newest run that GitHub lists at the time of the tick.
func (m *model) LastRun(_ context.Context, repo, file string) (time.Time, bool, error) {
	if m.fault(6) {
		return time.Time{}, false, errors.New("503")
	}
	var last time.Time
	for _, x := range m.runs[repo+"/"+file] {
		if !x.created.After(m.now.Add(m.offset-m.lag)) && x.created.After(last) {
			last = x.created
		}
	}
	return last, !last.IsZero(), nil
}

// Dispatch has three results: a run, an error with no run, and an error after GitHub made
// the run.
func (m *model) Dispatch(_ context.Context, repo, file string) error {
	id := repo + "/" + file
	slot := refSlot(m.jobs[id], m.now)
	if s, err := LoadState(m.dir); err != nil || !s[id].Equal(slot) {
		m.problems = append(m.problems, id+": a dispatch for slot "+stamp(slot)+" before the state records that slot")
	}
	for _, x := range m.runs[id] {
		if !x.slot.IsZero() && !x.slot.Before(slot) {
			m.problems = append(m.problems, id+": a dispatch for slot "+stamp(slot)+", which has a run from the scheduler")
		}
	}
	made := modelRun{m.now.Add(m.offset + time.Duration(1+m.r.Intn(25))*time.Second), slot}
	switch {
	case m.fault(8):
		if m.lost[id] == nil {
			m.lost[id] = map[time.Time]bool{}
		}
		m.lost[id][slot] = true
		return errors.New("boom")
	case m.fault(8):
		m.runs[id] = append(m.runs[id], made)
		return errors.New("502 after GitHub accepted the dispatch")
	}
	m.runs[id] = append(m.runs[id], made)
	return nil
}

// memDir gives a directory in memory, if the system has /dev/shm. The histories write the
// state many times, and a disk makes that slow.
func memDir(t *testing.T) string {
	if dir, err := os.MkdirTemp("/dev/shm", "dispatch-test-"); err == nil {
		t.Cleanup(func() { os.RemoveAll(dir) })
		return dir
	}
	return t.TempDir()
}

// TestRandomHistories makes many random histories. Each history has ticks, boots, ticks that
// do not occur, manual runs, faults of GitHub, a difference between the two clocks, and a
// time before GitHub lists a new run. The test examines these rules:
//
//   - The scheduler does not dispatch two times for one slot, and the slots of its runs go
//     forward.
//   - The state records a slot before the dispatch for it.
//   - A run is not for a slot in the future.
//   - After each tick with no fault, the latest slot of each job has a run that counts for
//     it, unless a dispatch for that slot gave an error with no run. That slot is lost by
//     design.
//
// A boot here is always between two ticks. The time of a tick has no limit here: the tests
// in budget_test.go examine that.
func TestRandomHistories(t *testing.T) {
	gnu := schedules.Job{Repo: "katoptra/gnu", File: "sync.yml", Slots: schedules.S3 | schedules.S15}
	jobs := []schedules.Job{ctan, tlnet, gnu}
	log := &Log{Out: io.Discard, Err: io.Discard}
	for seed := int64(1); seed <= 200; seed++ {
		r := rand.New(rand.NewSource(seed))
		dir := memDir(t)
		m := &model{
			r: r, dir: dir, jobs: map[string]schedules.Job{}, runs: map[string][]modelRun{}, lost: map[string]map[time.Time]bool{},
			offset: time.Duration(r.Intn(119)-59) * time.Second,
			lag:    time.Duration(r.Intn(181)) * time.Second,
		}
		for _, j := range jobs {
			m.jobs[j.ID()] = j
		}
		grid := utc("2026-09-21T00:02:00Z")
		const ticks, calm = 700, 60 // five minutes for each tick. The last 60 ticks have no faults.
		for i := 0; i < ticks; i++ {
			grid = grid.Add(5 * time.Minute)
			m.now = grid.Add(time.Duration(r.Intn(50)) * time.Second)
			m.faults, m.faulted = i < ticks-calm, false
			if r.Intn(25) == 0 { // a manual run, not more than four minutes before the tick
				j := jobs[r.Intn(len(jobs))]
				created := m.now.Add(m.offset - time.Duration(r.Intn(240))*time.Second)
				m.runs[j.ID()] = append(m.runs[j.ID()], modelRun{created: created})
			}
			if m.faults {
				switch r.Intn(10) {
				case 0:
					os.Remove(filepath.Join(dir, stateFile)) // a boot
				case 1:
					continue // the host is not on for this tick
				}
			}
			Tick(context.Background(), dir, jobs, m.now, m, false, log)
			for _, j := range jobs {
				want, has := refSlot(j, m.now), m.lost[j.ID()][refSlot(j, m.now)]
				for _, x := range m.runs[j.ID()] {
					has = has || !covers(j, x).Before(want)
				}
				if !m.faulted && !has {
					t.Errorf("seed %d: %s: after the tick at %s with no fault, slot %s has no run", seed, j.ID(), m.now.Format(time.RFC3339), stamp(want))
				}
			}
			if t.Failed() {
				t.FailNow()
			}
		}
		for _, p := range m.problems {
			t.Errorf("seed %d: %s", seed, p)
		}
		for _, j := range jobs {
			var last time.Time
			for _, x := range m.runs[j.ID()] {
				if x.slot.IsZero() {
					continue
				}
				if !x.slot.After(last) {
					t.Errorf("seed %d: %s: slot %s got a run after slot %s got one", seed, j.ID(), stamp(x.slot), stamp(last))
				}
				if x.created.Before(x.slot.Add(-time.Minute)) {
					t.Errorf("seed %d: %s: a run at %s for the later slot %s", seed, j.ID(), x.created, stamp(x.slot))
				}
				last = x.slot
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}
