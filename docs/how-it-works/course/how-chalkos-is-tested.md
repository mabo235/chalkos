---
title: "How chalkos is tested"
description: "A deep dive of the course: the layers of tests, what each one proves and where a change is caught"
---

# How chalkos is tested

A deep dive of [the course](../index.md), to read after chapter 8. It takes about 45 minutes: 15
for this page and 30 for its readings. The homework is optional.

## The problem

Nobody can log in to a node, so nobody can try a change on one by hand. A mistake in the boot path
shows itself as a machine that does not come back. A change therefore has to be proved before an
image boots anywhere.

The proof closest to a real machine is a booted node. It is also the most expensive one: a VM with
firmware and a TPM takes minutes and gigabytes of memory, and it follows one path at a time. An
upgrade can be interrupted at eleven points, and a run of three nodes can meet a fault at every
step. Booting a VM for each case is not possible.

## The picture

chalkos proves each change at the cheapest layer that can prove it. Three ideas order the layers:

- A layer is cheap because it replaces pieces of a node with fakes. It proves what it runs for
  real, and it assumes what it replaces.
- Each fake has a more expensive layer that runs the real piece, so no assumption stays unchecked.
- The end-to-end tests boot nodes to prove what only a booted node shows: the firmware, the boot
  loader, the TPM, and the seams between pieces that cheaper tests proved alone.

Choose a layer in the figure to see what it proves, what it costs and how to run it.

<figure class="course-figure" id="fig-layers">
--8<-- "docs/how-it-works/course/figures/testing-layers.svg"
<figcaption>The layers, the cheapest first. A solid cell is a piece the layer runs for real. A dashed cell is a piece it replaces with a fake. A dotted frame is a tier of CI.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-layers" markdown>

Go unit tests { data-part="unit" }
:   Run one package of Go code inside the test's own process. A fake runner of
    `pkg/tool/tooltest` stands in for programs such as `systemctl`, a server the test starts
    stands in for a node, and a fake clock for time. They prove logic, parsing, error paths and
    what a command prints. Run one package with `go test ./pkg/esp/`. The whole suite,
    `go test ./pkg/... ./cmd/...`, takes about a minute and a half on a laptop.

Disk-image tests { data-part="disk" }
:   Run the install and upgrade code on a disk image file that the real sfdisk and systemd-repart
    partition. Directories and fakes stand in for the mounted ESP, LUKS, the TPM and the
    firmware's variables, and test code selects the entry to boot. They prove partition tables,
    labels, and what the disk boots after an interruption at each change. The same level holds
    tests in a network namespace, such as the check `chrony-dhcp`. They are Go tests, so
    `go test ./pkg/upgrade/` runs them, in about 40 seconds.

Simulations { data-part="sim" }
:   Run the real engine with a descriptor against the simulated nodes of `pkg/sdk/simnode`, in
    virtual time. A scenario scripts hook answers and faults and states what the run must show.
    An exploration runs one scenario over many seeds and checks invariants. They prove the order
    of a run, its pauses, its end, and its resume after a crash. A scenario takes a few hundredths
    of a second, and `go test ./pkg/sdk/sim/...` takes 3 seconds.

Evaluation tests { data-part="eval" }
:   Evaluate images and compare what their modules set with expected values: the default of an
    option, the ordering of a unit, an assertion that must refuse. Nothing is built, so they
    prove nothing about what the built files do. The checks `eval`, `eval-kinds` and
    `release-eval` run them. `nix build -L .#checks.x86_64-linux.eval` takes about a minute,
    nearly all of it evaluation.

Image tests { data-part="image" }
:   Run a config file through the checks chalkd runs for a delivery, with one image's kinds, rules
    and renderers, at build time. They compare the files an output renders with golden files,
    the refusals with those expected, and the effects of a change. An image's simulations of its
    own descriptor run here too. No node boots. The check `image-tests` runs those of the test
    images and of the examples' image.

Build checks { data-part="build" }
:   Build an image and inspect what the build produced: its kernel modules, its size, the
    bootspec, that it holds no shell. They prove properties of files and nothing about a boot.
    Each costs an image build, and CI gives each a job of its own.

End-to-end tests { data-part="e2e" }
:   Boot test images in QEMU with OVMF, Secure Boot and a software TPM, and drive the nodes with
    the real chalkctl. They prove what needs a booted node: the firmware, Secure Boot, the TPM,
    the initrd, an install, an upgrade, several nodes together. A VM gets 2 CPUs and 2048 MiB,
    and a check takes minutes. They need x86-64 Linux with `/dev/kvm`:
    `nix build -L .#checks.x86_64-linux.e2e-upgrade`.

Tier fast { data-part="fast" data-lit="unit disk sim eval" }
:   The checks that build no image and boot no VM. `go-unit` runs every Go test, the disk-image
    tests and the simulator's own tests included, and fails when a test was skipped. The linters,
    the evaluation tests, the generated files and the documentation are here too. One job runs
    them all on every ready pull request.

Tier images { data-part="images" data-lit="image build" }
:   The checks that build images and inspect them, the image tests among them. Each runs in a job
    of its own on every ready pull request.

Tier e2e { data-part="e2e-tier" data-lit="e2e" }
:   Every `e2e-*` check, the build of the examples' image and the Go tests under the race
    detector. They run every night. A pull request runs the ones its labels name, such as
    `e2e:upgrade`.

</div>

The figure leaves out the container test, `nix run .#container-test`. It runs a node of the
container platform in Docker, outside the Nix sandbox, so it is a flake app and a job of its own
in CI.

### One behaviour, five proofs

Chapter 7 describes how a node falls back from an image whose boot never becomes healthy. That
behaviour crosses a module, Go code, the disk, the boot loader and the engine, so no cheap test
proves it whole. chalkos proves each piece at the cheapest layer that runs it for real. Step
through the proofs.

<figure class="course-figure" id="fig-fallback">
--8<-- "docs/how-it-works/course/figures/testing-fallback.svg"
<figcaption>The pieces of a fallback. A piece turns green when a test proves it, and its last line names the layer.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-fallback" markdown>

1. The behaviour has four pieces. A unit starts the health check and holds back the blessing of
   the boot. chalkd decides whether the boot is healthy and whether a reboot helps. The entries on
   the ESP decide what boots after the tries. The engine reports what became of the node.
   { data-lit="unit check entries run f-unit f-check f-entries" }
2. The unit is a few lines of a module, so an evaluation test proves it. `testHealthGate` in
   `test/nix/eval.nix` pins that `boot-complete.target` requires `chalkos-health` and comes after
   it, and that systemd's timeout is 60 seconds longer than the image's own. No Go test reads a
   module, so no Go test can see a mistake here.
   { data-lit="unit" data-set="unit=trusted" data-text="unit-proof='evaluation test'" }
3. The decision is Go code, so a unit test proves it. `TestHealthWaitReboots` in `pkg/chalkd`
   gives the health check an ESP in a temporary directory and a fake runner in place of
   `systemctl` and `journalctl`. It pins that an unhealthy boot reboots only while the boot
   loader counts the boot and another try or image exists.
   { data-lit="check" data-set="check=trusted" data-text="check-proof='Go unit test'" }
4. What boots after the tries depends on the names on the ESP and the labels in the partition
   table. `TestUpgradeAndFallBack` in `pkg/upgrade` installs a test image onto a disk image file
   with the real sfdisk, uses up the tries as systemd-boot would, and checks that the disk boots
   the previous image.
   { data-lit="entries" data-set="entries=trusted" data-text="entries-proof='disk-image test'" }
5. The run needs no disk at all. A simulated node with the fault `fallsBack` comes up on the image
   it ran, and the real engine must fail the run and leave the node held. Chapter 7's homework
   runs that scenario in a fraction of a second.
   { data-lit="run" data-set="run=trusted" data-text="run-proof='simulation'" }
6. Every proof so far assumed a fake: test code that boots like systemd-boot, a runner that
   records `systemctl reboot`. `TestUpgrade` in `test/e2e`, the check `e2e-upgrade`, upgrades a
   booted node to an image whose unit `chalktest-broken.service` fails. The real boot loader
   counts the one try, the node comes back on the previous image, and its status names the failed
   unit. One VM proves the seams. The many cases stay with the cheap layers.
   { data-lit="node f-unit f-check f-entries" data-set="node=trusted" data-text="node-proof='end-to-end test'" }

</div>

The fake of step 4 is short enough to read. This is the boot loader of the disk-image tests:

```go title="pkg/upgrade/lab_test.go"
--8<-- "pkg/upgrade/lab_test.go:loader"
```

A rename of a file on the ESP stands in for a boot. That makes a test of forty interrupted
upgrades cost seconds, and it is the reason one end-to-end test has to boot the real boot loader.

### A golden trail pins a run

Many tests compare what the code produced with a golden file through `pkg/golden`, and
`go test -update` rewrites the file. For a simulation the golden file is the run's trail. The
scenario `ready-pause.yaml` in `pkg/sdk/sim/testdata` gives `acmedb` a ready gate, like the one of
chapter 8's capstone, and keeps `db-1` not ready for three minutes after its boot. Play its trail.

<div class="course-trail" markdown>

```text
--8<-- "pkg/sdk/sim/testdata/ready-pause.golden"
```

</div>

The scenario states three expectations: four lines the trail must hold, the nodes that reboot, and
that the run succeeds. The golden file pins the rest. The run pauses at the ready gate of `db-1`
twice, `db-1` is found healthy only after the gate passes, and `db-3` does not start before that.
A change to the engine that moves one of these lines fails the test with a diff, and a reviewer
reads the change in behaviour from that diff.

## Read

Read these sections in this order. They take about 30 minutes. Each one comes with something to
look for.

1. [Which test to write?](../../contribute/testing.md#which-test-to-write), 2 minutes. Look for
   the rule that orders the table, and for the two kinds of tests that cost an image build.
2. [Go unit tests](../../contribute/testing.md#go-unit-tests), 1 minute, and
   [Test helpers](../../contribute/testing.md#test-helpers), 4 minutes. Look for why a skipped
   test fails the check, and for the helper that stands in for sfdisk.
3. [Wait in tests](../../contribute/testing.md#wait-in-tests), 1 minute. Look for the one case
   in which a test waits in real time.
4. [Tests in a namespace or on a disk image](../../contribute/testing.md#tests-in-a-namespace-or-on-a-disk-image),
   1 minute. Look for what these tests cover that a VM test reaches only one at a time.
5. [Evaluation tests and build checks](../../contribute/testing.md#evaluation-tests-and-build-checks),
   6 minutes. Read the text and skim the table. Look for the kind of evaluation error that fails
   every check at once.
6. [Image tests](../../contribute/testing.md#image-tests), 2 minutes. Look for what to do when a
   golden file differs after a change of a renderer.
7. [Model the hooks once](../../build/test-an-extension.md#model-the-hooks-once) and
   [Explore faults](../../build/test-an-extension.md#explore-faults), 2 minutes. Look for what a
   model answers that a scripted answer cannot.
8. [Exploration](../../reference/simulation.md#exploration) and
   [Invariants](../../reference/simulation.md#invariants), 3 minutes. Look for what a failing
   seed leaves behind, and for the invariants every simulation checks.
9. [End-to-end tests](../../contribute/testing.md#end-to-end-tests), 4 minutes, with
   [When an end-to-end test fails](../../contribute/testing.md#when-an-end-to-end-test-fails),
   1 minute. Look for the four rules that keep the VM tests few, and for what is left of a failed
   test in the Nix sandbox.
10. [Flake checks](../../contribute/testing.md#flake-checks), 2 minutes. Look for the checks of
    a change to a module.
11. [Tiers](../../contribute/ci.md#tiers), 3 minutes. Look for what happens to a check that is in
    no tier, and for the check that gets no retry.

## In the code

The tests live next to what they test, and the checks in `nix/checks`:

| Layer | Code |
| --- | --- |
| Go unit tests and their helpers | `*_test.go` in `pkg/` and `cmd/`, `pkg/golden`, `pkg/testwait`, the packages whose names end in `test` |
| Disk-image tests | `pkg/install/parts_test.go`, `pkg/upgrade/lab_test.go`, `pkg/upgrade/upgradetest` |
| Simulations | `pkg/sdk/sim`, `pkg/sdk/simnode`, the scenarios in `pkg/sdk/sim/testdata` |
| chalksim, the simulator as a command | `pkg/sdk/sim/cmd` |
| Evaluation tests | `test/nix/eval.nix`, `test/nix/kinds.nix`, `test/nix/lib.nix` |
| Image tests | `modules/node/runtime/tests.nix`, `cmd/chalkos-rules` |
| End-to-end tests | `test/e2e`, `pkg/lab`, `pkg/lab/labtest` |

The checks and the tiers:

| Mechanism | Code |
| --- | --- |
| The check of evaluation tests, with the tests that failed | `evalTests` in `nix/checks/lib.nix`, `nix/checks/eval.nix` |
| The script that fails a Go check on a skipped test | `lib/run-tests.nix` |
| `go-unit`, `go-lint`, `go-race` | `nix/checks/repo.nix` |
| The end-to-end checks, and the same for a flavor | `nix/checks/e2e.nix`, `e2eCheck` in `lib/e2e.nix` |
| The tiers and the labels | `nix/checks/tiers.nix`, `.github/workflows/ci.yml` |

## Check yourself

Answer each question before you open it.

??? question "A change makes `chalkos-health` start after `boot-complete.target` instead of before it. Every Go test passes. Which layer fails first, and what would a node do without it?"

    The evaluation test `testHealthGate` fails, in the check `eval`: it expects `before` to name
    `boot-complete.target`. Without the test, systemd would bless a counted boot as soon as the
    target is reached, before the health check has decided. A bad image would become the node's
    image, and the node would never fall back.

??? question "A new systemd-boot sorts two entries in another order than the test code in `pkg/upgrade/lab_test.go` does. Which tests still pass, and which one fails?"

    Every disk-image test still passes, because its boot loader is test code that kept the old
    order. `e2e-upgrade` fails, because its VM boots the real systemd-boot. That is the task of the
    end-to-end tests: each fake of a cheaper layer needs one test that runs the real piece.

??? question "A flavor's descriptor loses its `leader-transfer` action. No scenario of the flavor has an expectation about that hook. Does a simulation still catch the mistake?"

    A scenario with a golden file does: its trail loses the lines of the hook, and the test fails
    with the diff. An exploration with the flavor's model does too. The model of `acmedb` has the
    invariant `leader-not-drained`, and the run breaks it when it drains `db-2`. On a copy of the
    fixture, the exploration reports the break for three of sixteen seeds and shrinks each one to
    no faults, because a run without any fault shows it.

??? question "A new test needs a tool that the `go-unit` check does not provide, so the test skips there. What does CI report?"

    The check fails with `error: a test was skipped`. A test skips when a tool or variable it needs
    is missing, so a check that passed on skipped tests would prove nothing. The fix is to add the
    tool to the check's environment, or to test the code through a fake runner.

??? question "The code under test waits ten minutes between two attempts. How does its test run in milliseconds, and why does the code have no option that shortens the wait?"

    The test runs in `testwait.Bubble`, a `testing/synctest` bubble with a fake clock, where a
    sleep costs no real time. Production code keeps no clock seams and no timing knobs for tests,
    so a test exercises the durations that a node uses.

## Homework

Each exercise stands alone. All three need a checkout of chalkos and Nix, and no virtual machine.

### Observe: count the interruptions

About 15 minutes. `TestInterruptedUpgrade` in `pkg/upgrade/upgrade_test.go` runs an upgrade once
and records each change it makes to the disk. It then runs the upgrade again once for each change,
stops it right before that change, checks what the disk boots, and lets the upgrade finish.

Write down, before you run it: how many changes an upgrade into an empty slot B makes, and after
which of them the disk first boots the new image. Then run the test and keep the lines that list
the changes:

```sh
nix develop --command go test ./pkg/upgrade -run TestInterruptedUpgrade -v 2>&1 | grep 'changes:'
```

??? success "The changes"

    The test starts from three disks, so it prints three lists. The first is the upgrade into an
    empty slot B:

    ```text
    upgrade_test.go:542: changes: ["set the UUID of partition 4" "set the UUID of partition 5" "write the store" "write the hash tree" "write the UKI" "set the UUID of partition 4" "label partition 4" "set the UUID of partition 5" "label partition 5" "name the UKI .staged-chalkos_2.efi" "name the UKI chalkos_2+3.efi"]
    ```

    It makes eleven changes: two retire the slot, three write the image, four give the slot the
    UUIDs and labels of the new store, and two rename the UKI. Only the last one, the rename to
    `chalkos_2+3.efi`, makes the disk boot the new image, because systemd-boot ignores every
    earlier name of the UKI. The other two lists have 14 and 15 changes. The test therefore
    interrupts 40 upgrades on real partition tables, in about 12 seconds. An end-to-end test
    would need a VM for each of them.

Then predict how long an exploration takes that runs 16 seeds twice, each over up to 24 virtual
hours with faults, and run the one of `acmedb`:

```sh
nix develop --command go test ./pkg/sdk/sim/cmd -run TestChalksim -args explore "$PWD/pkg/sdk/sim/testdata/explore.yaml"
```

??? success "The exploration"

    ```text
    ok  	github.com/chalkos-dev/chalkos/pkg/sdk/sim/cmd	0.144s
    ```

    Every seed passed in a fraction of a second, because the engine never waits in real time. With
    `-v` before `-args`, the command lists the seeds.

### Read: the check that refuses a skipped test

About 15 minutes. Read `lib/run-tests.nix`, the check `go-unit` in `nix/checks/repo.nix` and
`TestChalksim` in `pkg/sdk/sim/cmd/chalksim_test.go`, and answer:

1. Which two findings in a test's log fail the check, although every test passed?
2. Why does `go-unit` give `go test` a timeout of 30 minutes?
3. `TestChalksim` gets no arguments when `go test` runs it with the other tests. Why does it pass
   then, and not skip?
4. chalksim is a test binary. What does a simulation need that only a test has?

??? success "Answers"

    1. A line with `--- SKIP`, and no line with `--- PASS`: a skipped test, or no test at all.
    2. The VM checks may build at the same time, and then the tests of one package can take longer
       than the 10 minutes `go test` allows by default.
    3. A skip would fail `go-unit`, as answer 1 says. The test logs that it got no command and
       returns.
    4. A `*testing.T`. A simulation runs in a `testing/synctest` bubble, and a bubble needs one.

### Change: break it and name the test

About 30 minutes. Make two mistakes on purpose, each in another layer's piece of the fallback, and
find out which test notices. Work in a second worktree, so that the checkout stays as it is:

```sh
git worktree add --detach /tmp/course-break
cd /tmp/course-break
```

Make these two changes there:

1. In `pkg/upgrade/boot.go`, the function `RebootHelps` ends with a `return false` for a boot that
   has nothing to fall back to. Make it `return true`.
2. In `modules/node/upgrade.nix`, change `TimeoutStartSec = cfg.healthTimeout + 60;` to
   `cfg.healthTimeout + 30`.

Write down, for each mistake, what a node would do with it, which of the three commands below
fails, and which do not notice. Then run them:

```sh
nix develop --command go test ./pkg/upgrade ./pkg/chalkd -run 'TestRebootHelps|TestHealthWaitReboots|TestHealthStopped'
nix develop --command go test ./pkg/sdk/sim/...
nix build -L .#checks.x86_64-linux.eval
```

Remove the worktree afterwards:

```sh
cd -
git worktree remove --force /tmp/course-break
```

??? note "A hint"

    The simulated nodes of `pkg/sdk/simnode` do not run chalkd's health check, and the Go tests do
    not read a module.

??? success "What the commands show"

    The first command fails on the first mistake, in both packages:

    ```text
    --- FAIL: TestRebootHelps (1.55s)
        --- FAIL: TestRebootHelps/the_last_try_with_a_bad_image_besides (0.26s)
            upgrade_test.go:849: RebootHelps = true (chalkos_2+0-2.efi used up its tries, and there is no image to fall back to), want false
        --- FAIL: TestRebootHelps/the_last_try_alone (0.25s)
            upgrade_test.go:849: RebootHelps = true (chalkos_2+0-2.efi used up its tries, and there is no image to fall back to), want false
        --- FAIL: TestRebootHelps/a_boot_past_its_tries (0.25s)
            upgrade_test.go:849: RebootHelps = true (chalkos_2+0-5.efi used up its tries, and there is no image to fall back to), want false
    FAIL
    FAIL	github.com/chalkos-dev/chalkos/pkg/upgrade	1.554s
    --- FAIL: TestHealthWaitReboots (0.20s)
        --- FAIL: TestHealthWaitReboots/nothing_to_fall_back_to (0.05s)
            health_test.go:166: rebooted: true, want false
    --- FAIL: TestHealthStopped (0.00s)
        --- FAIL: TestHealthStopped/a_check_timed_out_with_nothing_to_fall_back_to (0.00s)
            health_test.go:264: rebooted: true, want false
    FAIL
    FAIL	github.com/chalkos-dev/chalkos/pkg/chalkd	0.220s
    ```

    With that mistake, a node whose only image is unhealthy reboots without end. The cheapest test
    that fails is a subtest of `TestHealthWaitReboots`, a Go unit test of 0.05 seconds with a fake
    runner. `TestRebootHelps` fails as well, on a disk image.

    The second command passes. A simulated node falls back when a fault says so, so the simulator
    cannot see the node's own decision:

    ```text
    ok  	github.com/chalkos-dev/chalkos/pkg/sdk/sim	3.063s
    ok  	github.com/chalkos-dev/chalkos/pkg/sdk/sim/cmd	0.006s
    ```

    The third command fails on the second mistake, after about a minute of evaluation:

    ```text
    > evaluation tests failed:
    > testHealthGate:
    >   expected: {
    >   before = [
    >     "boot-complete.target"
    >   ];
    >   bless = true;
    >   requiredBy = [
    >     "boot-complete.target"
    >   ];
    >   timeout = 90;
    >   wait = true;
    > }
    >   result: {
    >   before = [
    >     "boot-complete.target"
    >   ];
    >   bless = true;
    >   requiredBy = [
    >     "boot-complete.target"
    >   ];
    >   timeout = 60;
    >   wait = true;
    > }
    ```

    With that mistake, the health check keeps half of its margin: 30 seconds instead of 60 between
    the end of its own wait and the moment systemd stops it. In that margin it records the failed
    boot and decides about the reboot. No Go test notices, because none reads the module. The two
    mistakes sit in one behaviour, and each has exactly one layer that fails for it cheaply.

## Next

The pages for contributors take it from here:

- [First change in 10 minutes](../../contribute/development.md#first-change-in-10-minutes) takes a
  small change from a clone to a commit.
- [Common changes](../../contribute/common-changes.md) lists the files and the checks of each kind
  of change.
- [Testing](../../contribute/testing.md) and [CI](../../contribute/ci.md) hold what this page did
  not assign: the race detector, the end-to-end labels, the nightly run and how to reproduce a
  job.

Among the other deep dives, [Secure Boot and TPM sealing](secure-boot-and-tpm-sealing.md) covers
the part of a node that only the end-to-end tests can run for real.
