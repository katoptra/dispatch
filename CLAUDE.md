# dispatch

This repository is the scheduler. It starts the workflows of the katoptra mirrors at UTC
slots. A systemd timer on a NixOS host starts it. `README.md` is for users. This file is
the design.

## The files

- `schedules/`: `Slot` (a bitmask of UTC hours, each at `HH:42`), the slot names (`Hourly`,
  `Evening`, `Overnight`, `Morning`, `Afternoon`), `Latest`, `Job`, and one file for each
  katoptra repository. Each of these files adds the jobs of its repository. A usual change
  is only in this directory.
- `tick.go`: the state file, `Plan`, and `Tick`. `Tick` does these steps in this sequence:
  1. It locks the state directory.
  2. It loads the state.
  3. It uses `Plan` to find the jobs to dispatch.
  4. It gets the installation token (`Dispatcher.Prepare`).
  5. It records the slots in `state.json`, before the first POST.
  6. It dispatches the workflows.
  7. It asks GitHub for the last run of each unknown job (`Dispatcher.LastRun`), and it
     records the answers. Then it does steps 3 to 6 for those jobs.
- `github.go`: the App JWT, the installation of the App on the organization, the
  installation token, the last run of a workflow, `workflow_dispatch`, and the retries. It
  uses no SDK.
- `main.go`: the flags, the credentials from `$CREDENTIALS_DIRECTORY`, the healthcheck ping,
  and the exit code.
- `module.nix`: the timer, and the oneshot service with its systemd protections.
- `flake.nix`: the package, the module, and the checks.
- `Taskfile.yml` and `Dockerfile`: each Go command operates in the toolbox image.

## Constraints

- The scheduler only dispatches. It does not do the work of a run, and it does not monitor
  the result of a run. Each mirror sends pings to its healthcheck.
- It dispatches workflows only in katoptra repositories. The App is installed only on the
  `katoptra` organization.
- It uses only the Go standard library (`vendorHash = null`).
- It uses Go 1.26, the same version as the `buildGoModule` of nixos-26.05. The toolbox image
  also uses Go 1.26: its `FROM` line contains that version and a digest.
- All times are in UTC. No part of the code adjusts a time for DST.
- The repository, the Nix store and the state file contain no secrets. The module gets file
  paths, not secrets.
- Writing: obey ASD-STE100 and the rules in the
  [Writing section of the org CONTRIBUTING](https://github.com/katoptra/.github/blob/main/CONTRIBUTING.md#writing).
  Read that section before you write.

## Must knows

- **At-most-once, because `Tick` records the slots first.** Before the first POST, `Tick`
  records in `state.json` the slot of each job that it will dispatch. After a crash or an
  error in a workflow start, that slot gets no run. The scheduler does not try that slot
  again: the next slot is the retry. The one exception is a boot: after a boot, the
  scheduler asks GitHub, and it starts the job for that slot if GitHub has no run for it.
  Do not put the code that records the slots after the POST. A slot can then get two runs (at-least-once), and
  `TestSlotIsRecordedBeforeTheDispatch` finds that error.
- **`Tick` gets the token before it records a slot.** `Dispatcher.Prepare` gets the
  installation token. `Tick` can do this step first because a token request starts no run.
  If GitHub or the network is not available at that step, `Tick` records no slot, and the
  next tick tries again. Thus, a daily mirror gets its run for that day.
  `TestPrepareFailureRecordsNothing` makes sure that this sequence does not change.
- **The state is in memory.** `state.json` is in `$RUNTIME_DIRECTORY`, which systemd makes
  in `/run` and keeps between ticks. The scheduler does not write to the disk. A write to
  a disk can stop for minutes, and a tick that waits for the disk dispatches late.
  `PrivateTmp = "disconnected"` in `module.nix` has the same cause: with `true`, systemd
  makes two directories on the disk at each tick.
- **After a boot, the scheduler gets the state from GitHub.** The state directory is empty
  after a boot, and each job is unknown. For each unknown job, `Tick` asks GitHub for the
  last run that a `workflow_dispatch` started, and it records the slot of that run. Thus, a
  boot, a new host, or a deleted `state.json` does not start a job again for a slot that
  has a run. `TestBootDoesNotStartASlotThatHasARun` makes sure of this.
- **An unknown job does not start.** `Plan` gives no dispatch for a job with no entry in
  the state. If GitHub gives no answer for a job, that job stays unknown, and the next tick
  asks again. The zero time in the state tells that GitHub has no run for the job, and that
  job starts at once. `TestJobWithNoAnswerFromGitHubStaysUnknown` makes sure that the
  scheduler does not read an error as a job with no run.
- **A job with no answer does not make a job of the state late.** `Tick` dispatches the
  jobs of the state before it asks about the unknown jobs. An unknown job that GitHub
  answers for can wait for the questions about the other unknown jobs, 30 seconds for each
  question with no answer. `LastRun` sends one request and does
  not try again, and the first job is a different one at each tick. Thus, a request with no
  answer cannot use the time of each tick. `TestJobOfTheStateStartsBeforeTheQuestions`,
  `TestJobWithNoAnswerDoesNotStopADifferentJob` and
  `TestQuestionsStartAtADifferentJobAtEachTick` make sure of this.
- **A tick with little time records no slot.** The token and the questions use the same two
  minutes as the workflow starts. A workflow start that has no time after the record of its
  slot loses that slot. If less than 35 seconds are left (`dispatchTime`), the tick dispatches
  nothing, and the next tick dispatches those slots. `TestTickWithLittleTimeRecordsNoSlot`
  makes sure of this.
- **`LastRun` accepts only a full answer.** A full answer has the count of the runs, the
  list of the runs, a count that agrees with the list, and a time for each run. Each other
  answer is an error. If `LastRun` reads such an answer as a workflow with no runs, each
  job starts again after a boot. `TestLastRunRejectsAnAnswerWithNoList` makes sure of this.
- **`LastRun` takes the newest run of the first five.** GitHub sends the newest run first.
  The documentation of GitHub does not give that sequence.
- **A run counts for a slot if its time is not more than one minute before that slot**
  (`clockSkew`). GitHub gives the time of a run from its clock, and `Tick` finds the slot
  with the clock of the host. Thus, a host clock that is ahead of GitHub cannot cause a
  second run. A manual run in the minute before a slot also counts for that slot.
- **After a boot, a manual run is the same as a run from the scheduler.** GitHub records
  the two as `workflow_dispatch` runs. Thus, a manual run after the latest slot stops the
  run of the scheduler for that slot. A manual run on a branch other than `main` also
  counts.
- **A boot can give a slot a second run.** GitHub lists a new run some time after the
  dispatch. If the first tick after a boot comes before GitHub lists the run, that tick does
  not find the run, and the job starts again for that slot. The same occurs if a person
  deletes the run on GitHub, or changes the slots of the job, before a boot.
- **`TestRandomHistories` examines the rules of a dispatch in random histories.** Each
  history has boots, manual runs, faults of GitHub, a difference between the two clocks,
  and a time before GitHub lists a run. The model has its own slot arithmetic. The tests in
  `budget_test.go` examine the time of a tick with the real client.
- **`Plan`, not systemd, finds the slots that had no run.** The timer has no
  `Persistent=`. Each tick compares the latest slot of each job with the slot that the
  state records for it. Thus, a job that had no run for one or more slots gets one run. If
  each slot has its timer with `Persistent=true`, systemd starts a run for each slot that
  had no run.
- **A corrupted `state.json` stops all jobs.** `LoadState` gives an error for it, not empty
  state: the scheduler does not continue from a record that it cannot read. The error gives
  the path of the file. Repair or delete the file manually. If you delete it, the next tick
  asks GitHub for the last run of each job.
- **A new job is unknown at the next tick**, because the state has no entry for it. The
  tick asks GitHub. If GitHub has no run for the latest slot of the job, the job starts at
  that tick.
- **The timer is `*:02/5 UTC`.** The timer starts at :02. Thus, `:42` is a tick. The
  calendar has `UTC` because the time zone of the jgrid.net hosts is `America/Los_Angeles`.
  If you change `schedules.Minute`, also change the timer.
- **The scheduler dispatches on `ref: main`, with empty inputs.** If the default branch of
  a repository is not `main`, GitHub sends a 404. The scheduler does not try again, and
  that slot gets no run.
- **A retry (after 10 s, 20 s, 40 s) occurs only when a second request cannot cause a
  second run.**
  - A 4xx other than 408 and 429 gets no retry.
  - The two token requests try again after a 5xx, 408, 429, or network error.
  - A workflow start tries again only after a 408, a 429, or a connection that did not
    open. A 5xx or a timeout can follow a workflow start that GitHub accepted, and a retry
    then starts a second run.
- **GitHub gets two minutes in each tick** (`githubBudget`), with the retries included. If
  a retry cannot start in the two minutes, the scheduler does not make it. The other two
  minutes of `TimeoutStartSec=4min` are for the ping. Thus, a tick with errors can send its
  ping to `/fail`.
- **`postInstall` changes the name of the binary.** `buildGoModule` gives the binary the
  name of the last part of the module path: `dispatch`. The unit starts
  `katoptra-dispatch`. If `ExecStart` is not an executable, the `module` check stops with
  an error.
- **`Log` writes the journal priorities** (`<3>`, `<4>`) only when `JOURNAL_STREAM` is set.
  Thus, a manual start of the binary prints its lines without these prefixes.

## Verifying a change

CI uses `task check`: gofmt, go vet and go test, in the toolbox image.

`nix flake check` builds the package and makes the two units from a small NixOS system
that has the module. The tests of the package operate in `checkPhase`. If the laptop does
not have nix, use this command:

    container run --rm --memory 4G -v "$PWD":/work -w /work nixos/nix sh -c \
      'git config --global --add safe.directory /work &&
       NIX_CONFIG="experimental-features = nix-command flakes" nix flake check'

The flake uses only the files in the git index. Use `git add` on each new file first.

Only the host can show that the GitHub App contract is correct. A dry run with the
credentials asks GitHub for the last run of each job, and it starts no run. On the host,
with the paths of the two credential files, use this command:

    bin=$(systemctl show katoptra-dispatch.service -p ExecStart --value |
      sed -n 's/.*path=\([^ ;]*\).*/\1/p')
    sudo systemd-run --wait --pipe --collect -p DynamicUser=yes \
      -p RuntimeDirectory=katoptra-dispatch-check \
      -p LoadCredential=app-id:/run/secrets/dispatch-app-id \
      -p LoadCredential=private-key:/run/secrets/dispatch-private-key \
      "$bin" --dry-run

For a tick that can start a run, use `sudo systemctl start katoptra-dispatch`. Then read the
journal.
