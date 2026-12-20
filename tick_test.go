package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/katoptra/dispatch/schedules"
)

var (
	ctan  = schedules.Job{Repo: "katoptra/ctan", File: "sync.yml", Slots: schedules.Hourly}
	tlnet = schedules.Job{Repo: "katoptra/tlnet", File: "sync.yml", Slots: schedules.Evening}
)

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// fake is GitHub for a tick. It records each job that Dispatch gets, and reads the state
// file as it is at that time. It gives an error for each job in fail. Prepare gives prepErr.
// LastRun gives the time in runs, or an error for each job in lookFail. A dispatch with no
// error adds a run, three seconds after now.
type fake struct {
	dir      string
	now      time.Time
	fail     map[string]bool
	lookFail map[string]bool
	prepErr  error
	prepared int
	calls    []string
	looked   []string
	seen     []State
	runs     map[string]time.Time
}

func (f *fake) Prepare(context.Context) error {
	f.prepared++
	return f.prepErr
}

func (f *fake) LastRun(_ context.Context, repo, file string) (time.Time, bool, error) {
	id := repo + "/" + file
	f.looked = append(f.looked, id)
	if f.lookFail[id] {
		return time.Time{}, false, errors.New("503")
	}
	t, ok := f.runs[id]
	return t, ok, nil
}

func (f *fake) Dispatch(_ context.Context, repo, file string) error {
	id := repo + "/" + file
	f.calls = append(f.calls, id)
	s, err := LoadState(f.dir)
	if err != nil {
		return err
	}
	f.seen = append(f.seen, s)
	if f.fail[id] {
		return errors.New("boom")
	}
	if f.runs == nil {
		f.runs = map[string]time.Time{}
	}
	f.runs[id] = f.now.Add(3 * time.Second)
	return nil
}

func tick(t *testing.T, dir string, jobs []schedules.Job, now string, d Dispatcher, dry bool) (*Log, string) {
	t.Helper()
	var out bytes.Buffer
	log := &Log{Out: &out, Err: &out}
	if f, ok := d.(*fake); ok {
		f.now = utc(now)
	}
	Tick(context.Background(), dir, jobs, utc(now), d, dry, log)
	return log, out.String()
}

// boot removes the state, as a boot of the host does: the state directory is in memory.
func boot(t *testing.T, dir string) {
	t.Helper()
	must(t, os.Remove(filepath.Join(dir, stateFile)))
}

func TestBootDoesNotStartASlotThatHasARun(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{ctan}
	f := &fake{dir: dir, runs: map[string]time.Time{ctan.ID(): utc("2026-09-21T12:42:14Z")}}
	log, _ := tick(t, dir, jobs, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 {
		t.Fatalf("calls %v, errors %v; GitHub has a run for slot 12:42, so nothing is due", f.calls, log.Errors())
	}
	if s, _ := LoadState(dir); !s[ctan.ID()].Equal(utc("2026-09-21T12:42:00Z")) {
		t.Errorf("state %v; want the slot of the run, 12:42", s)
	}
	tick(t, dir, jobs, "2026-09-21T12:57:00Z", f, false)
	if len(f.looked) != 1 {
		t.Errorf("asked %v; a job with a recorded slot must not ask GitHub again", f.looked)
	}
	tick(t, dir, jobs, "2026-09-21T13:42:10Z", f, false)
	if len(f.calls) != 1 {
		t.Fatalf("calls %v; want one dispatch for slot 13:42", f.calls)
	}
	boot(t, dir)
	tick(t, dir, jobs, "2026-09-21T13:47:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; a boot after the dispatch started slot 13:42 again", f.calls)
	}
}

func TestBootStartsASlotThatHasNoRun(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, runs: map[string]time.Time{ctan.ID(): utc("2026-09-21T11:42:10Z")}}
	tick(t, dir, []schedules.Job{ctan, tlnet}, "2026-09-21T12:50:00Z", f, false)
	sort.Strings(f.calls)
	if strings.Join(f.calls, " ") != ctan.ID()+" "+tlnet.ID() {
		t.Fatalf("calls %v; want ctan for slot 12:42, and tlnet, which has no run", f.calls)
	}
	s, _ := LoadState(dir)
	if !s[ctan.ID()].Equal(utc("2026-09-21T12:42:00Z")) || !s[tlnet.ID()].Equal(utc("2026-09-21T05:42:00Z")) {
		t.Errorf("state %v; want the two dispatched slots", s)
	}
}

func TestJobWithNoAnswerFromGitHubStaysUnknown(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{ctan, tlnet}
	f := &fake{dir: dir, lookFail: map[string]bool{ctan.ID(): true}}
	log, _ := tick(t, dir, jobs, "2026-09-21T12:50:00Z", f, false)
	if strings.Join(f.calls, " ") != tlnet.ID() {
		t.Fatalf("calls %v; want only tlnet, because GitHub gave no answer for ctan", f.calls)
	}
	if errs := log.Errors(); len(errs) != 1 || !strings.Contains(errs[0], ctan.ID()) {
		t.Errorf("errors %v; want one that names %s", errs, ctan.ID())
	}
	if s, _ := LoadState(dir); len(s) != 1 || s[tlnet.ID()].IsZero() {
		t.Errorf("state %v; want an entry for tlnet and no entry for ctan", s)
	}
	// The next tick asks again. GitHub has a run for the slot. Thus, ctan does not start.
	f.lookFail = nil
	f.runs[ctan.ID()] = utc("2026-09-21T12:42:09Z")
	tick(t, dir, jobs, "2026-09-21T12:55:00Z", f, false)
	if len(f.calls) != 1 || len(f.looked) != 3 || f.looked[2] != ctan.ID() {
		t.Errorf("calls %v, asked %v; want no new dispatch and one more question, for ctan", f.calls, f.looked)
	}
}

func TestRunCloseBeforeASlotCountsForThatSlot(t *testing.T) {
	for _, c := range []struct {
		created string
		calls   int
	}{
		{"2026-09-21T12:41:30Z", 0}, // 30 seconds before the slot: the two clocks can differ
		{"2026-09-21T12:40:30Z", 1}, // 90 seconds before the slot: a run for slot 11:42
	} {
		dir := t.TempDir()
		f := &fake{dir: dir, runs: map[string]time.Time{ctan.ID(): utc(c.created)}}
		tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:42:10Z", f, false)
		if len(f.calls) != c.calls {
			t.Errorf("last run at %s: calls %v, want %d", c.created, f.calls, c.calls)
		}
	}
}

func TestRunFromTheFutureStartsNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, runs: map[string]time.Time{ctan.ID(): utc("2026-09-21T14:42:10Z")}}
	log, out := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 || !strings.Contains(out, "clock") {
		t.Errorf("calls %v, errors %v, output %q; want a clock warning and nothing else", f.calls, log.Errors(), out)
	}
}

func TestCatchUpFiresOnceForTheLatestSlot(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{ctan.ID(): utc("2026-09-21T02:42:00Z")}))
	f := &fake{dir: dir}
	log, _ := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:50:00Z", f, false)
	if len(log.Errors()) != 0 || len(f.calls) != 1 {
		t.Fatalf("ten missed slots: calls %v, errors %v; want one call, no errors", f.calls, log.Errors())
	}
	s, _ := LoadState(dir)
	if !s[ctan.ID()].Equal(utc("2026-09-21T12:42:00Z")) {
		t.Errorf("recorded %v, want the latest slot 12:42", s[ctan.ID()])
	}
}

func TestSameSlotNeverFiresTwice(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir}
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:42:30Z", f, false)
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:57:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; want one dispatch for slot 12:42", f.calls)
	}
}

func TestSlotIsRecordedBeforeTheDispatch(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, fail: map[string]bool{ctan.ID(): true}}
	log, _ := tick(t, dir, []schedules.Job{ctan, tlnet}, "2026-09-21T12:45:00Z", f, false)
	if len(f.seen) != 2 {
		t.Fatalf("calls %v; want both jobs dispatched though the first failed", f.calls)
	}
	for _, s := range f.seen {
		if !s[ctan.ID()].Equal(utc("2026-09-21T12:42:00Z")) || !s[tlnet.ID()].Equal(utc("2026-09-21T05:42:00Z")) {
			t.Errorf("state during dispatch %v; want both slots already recorded", s)
		}
	}
	if errs := log.Errors(); len(errs) != 1 || !strings.Contains(errs[0], ctan.ID()) {
		t.Errorf("errors %v; want one naming %s", errs, ctan.ID())
	}
	f.fail = nil
	tick(t, dir, []schedules.Job{ctan, tlnet}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 2 {
		t.Errorf("calls %v; a failed dispatch's slot must not be retried", f.calls)
	}
}

func TestPrepareFailureRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, prepErr: errors.New("installation token: 503")}
	log, _ := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 1 {
		t.Errorf("calls %v, errors %v; want no dispatch and one error", f.calls, log.Errors())
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a failed prepare recorded the slot")
	}
	f.prepErr = nil
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; the next tick must fire the slot the failed prepare left", f.calls)
	}
}

// A job of the state is due, and GitHub gives no token. The tick must not record the slot:
// the next tick dispatches it.
func TestPrepareFailureKeepsTheSlotOfAJobOfTheState(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{ctan.ID(): utc("2026-09-21T11:42:00Z")}))
	f := &fake{dir: dir, prepErr: errors.New("installation token: 503")}
	log, _ := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, false)
	if s, _ := LoadState(dir); len(f.calls) != 0 || len(log.Errors()) != 1 || !s[ctan.ID()].Equal(utc("2026-09-21T11:42:00Z")) {
		t.Fatalf("calls %v, errors %v, state %v; want no dispatch, one error, and slot 11:42 in the state", f.calls, log.Errors(), s)
	}
	f.prepErr = nil
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; the next tick must dispatch slot 12:42", f.calls)
	}
}

func TestNothingDuePreparesNothing(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{ctan.ID(): utc("2026-09-21T12:42:00Z")}))
	f := &fake{dir: dir}
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:50:00Z", f, false)
	if f.prepared != 0 {
		t.Error("a tick with nothing due minted a token")
	}
}

func TestCorruptStateFiresNothing(t *testing.T) {
	for _, bad := range []string{"{not json", "null", ""} {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, stateFile), []byte(bad), 0o600))
		f := &fake{dir: dir}
		log, _ := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, false)
		if len(f.calls) != 0 || len(log.Errors()) != 1 {
			t.Errorf("state %q: calls %v, errors %v; want no calls and one error", bad, f.calls, log.Errors())
		}
		b, _ := os.ReadFile(filepath.Join(dir, stateFile))
		if string(b) != bad {
			t.Errorf("state %q: a corrupt state file must be left as it was", bad)
		}
	}
}

func TestClockBehindStateWarnsAndSkips(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{ctan.ID(): utc("2026-09-21T14:42:00Z")}))
	f := &fake{dir: dir}
	log, out := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 || !strings.Contains(out, "clock") {
		t.Errorf("calls %v, errors %v, output %q; want a clock warning and nothing else", f.calls, log.Errors(), out)
	}
}

func TestRemovedJobIsDroppedFromState(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{"katoptra/gone/sync.yml": utc("2026-09-01T00:42:00Z")}))
	tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", &fake{dir: dir}, false)
	s, _ := LoadState(dir)
	if _, ok := s["katoptra/gone/sync.yml"]; ok || len(s) != 1 {
		t.Errorf("state %v; want only %s", s, ctan.ID())
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir}
	_, out := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, true)
	if len(f.calls) != 0 || !strings.Contains(out, ctan.ID()) {
		t.Errorf("calls %v, output %q; want the due job printed and nothing dispatched", f.calls, out)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a dry run wrote the state file")
	}
	// With no credentials, main.go gives a dry run no Dispatcher. Then the job is unknown.
	if _, out := tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", nil, true); !strings.Contains(out, "unknown "+ctan.ID()) {
		t.Errorf("output %q; want the unknown job", out)
	}
	// With a Dispatcher, a dry run asks GitHub. A run for the slot means that nothing is due.
	f.runs = map[string]time.Time{ctan.ID(): utc("2026-09-21T12:42:05Z")}
	_, out = tick(t, dir, []schedules.Job{ctan}, "2026-09-21T12:45:00Z", f, true)
	if len(f.calls) != 0 || !strings.Contains(out, "nothing due") {
		t.Errorf("calls %v, output %q; want nothing due and nothing dispatched", f.calls, out)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a dry run recorded what GitHub answered")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
