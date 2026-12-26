---
title: "Upgrades, rollback and runs"
description: "Chapter 7 of the course: how a node takes a new image and falls back from a bad one, and how a run upgrades a cluster"
---

# Upgrades, rollback and runs

Chapter 7 of [the course](../index.md). It takes about 50 minutes: 15 for this page and 35 for
its readings. The homework is optional.

## The problem

Nobody can log in to a node. When a new image does not boot, or boots and cannot serve, nobody can
repair it by hand either. An upgrade therefore has to leave the node on a working image at every
point, whether the power fails, the image is bad or the operator's laptop closes halfway. A cluster
adds a second question: which node may go down now, and who decides.

## The picture

A node keeps the image it runs and the image it is trying apart, on the disk and in its config.
Four ideas carry the whole mechanism:

- The disk holds two slots for the store. An upgrade writes the inactive slot and never the running
  one.
- A UKI on the ESP makes a slot bootable, and its file name is the node's whole upgrade state. A
  name that systemd-boot ignores means staged. A name with a counter means on trial. A name without
  one means blessed.
- STATE keeps one config slot for each image, so the image a node falls back to finds the config
  it ran.
- chalkd decides whether a counted boot is healthy. systemd-boot counts the tries and falls back on
  its own, before anything of chalkos runs.

<figure class="course-figure" id="fig-disk">
--8<-- "docs/how-it-works/course/figures/disk.svg"
<figcaption>The system disk of a node that runs the image v1. The steps below upgrade it to v2.</figcaption>
</figure>

Step through one upgrade. Before each step, ask which image the node boots if it loses power
there.

<div class="course-steps" data-figure="fig-disk" markdown>

1. `chalkctl upgrade` names v2 for the node. The node runs v1 from slot A, and slot B is the
   inactive slot.
   { data-lit="slot-a entry-1 slot-b" }
2. chalkd retires slot B. It removes what an earlier upgrade left on the ESP and gives the slot's
   partitions random UUIDs and the label `_empty`, so nothing can boot them.
   { data-set="slot-b=empty" data-text="slot-b-note='retired; nothing can boot it'" }
3. chalkd writes the store and its hash tree into slot B. It checks their SHA-256 sums and
   verifies the store, read back from the disk, against the root hash.
   { data-set="slot-b=written" data-text="slot-b='store of v2' slot-b-note='written and verified'" }
4. chalkd writes v2's UKI to the ESP under a temporary name, which systemd-boot ignores, and
   checks it.
   { data-set="entry-2=written" data-text="entry-2='.chalkos-3fa9c1e2….efi' entry-2-note='boots v2; a temporary name'" }
5. v2 checks the node's config itself. chalkd runs v2's own `chalkd check` from the written store,
   in a sandbox, and then keeps the config as v2's config slot on STATE.
   { data-set="config-2=written" }
6. chalkd stages the image. Slot B gets the partition UUIDs that derive from the root hash, and
   the UKI gets the name `.staged-chalkos_2.efi`. systemd-boot ignores that name too.
   { data-set="slot-b=staged entry-2=staged" data-text="entry-2=.staged-chalkos_2.efi entry-2-note='boots v2; systemd-boot ignores it' slot-b-note='staged'" }
7. chalkctl activates the image, and chalkd renames the UKI to `chalkos_2+3.efi`. The rename is
   the only change. The entry has the highest generation and 3 tries, so it boots next.
   { data-set="entry-2=trial" data-text="entry-2=chalkos_2+3.efi entry-2-note='boots v2; 3 tries left; boots next'" }
8. The node reboots. systemd-boot renames the entry to count the try and boots it. v2 runs from
   slot B with its own config slot, and `chalkos-health.service` starts to decide.
   { data-set="slot-b=active slot-a=inactive config-2=active config-1=inactive" data-text="entry-2=chalkos_2+2-1.efi entry-2-note='boots v2; booted; 2 tries left' entry-1-note='boots v1' slot-b-note='running; not found healthy yet' slot-a-note='the image before; never written' config-2-note='applied at this boot' config-1-note='kept for v1'" }
9. The health check passes, and `systemd-bless-boot` renames the entry to `chalkos_2.efi`. The
   node keeps v2. Slot A still holds v1, which a rollback boots on request.
   { data-set="entry-2=blessed" data-text="entry-2=chalkos_2.efi entry-2-note='boots v2; booted' slot-b-note='running; read-only on dm-verity' slot-a-note='kept; a rollback boots it'" }

</div>

Up to step 6 the disk boots v1, whatever happens. After step 7 it boots v2 with all its tries. No
step leaves a state in between.

### Decide how the boots end

Step 9 assumed a healthy boot. In the simulator you decide how each boot of v2 ends, and the disk
and the first lines of `chalkctl status` follow. Its states come from the code a node runs:
`pkg/esp` names the UKIs and says which entry boots next, and `pkg/statusview` writes the status
lines.

<figure class="course-figure" id="fig-slots">
--8<-- "docs/how-it-works/course/figures/disk.svg"
<figcaption>The same disk, driven by the simulator below.</figcaption>
</figure>

<div class="course-sim" data-figure="fig-slots">
<p>The simulator needs JavaScript. The steps above follow the same upgrade to a healthy boot, and
Boot, health and rollback describes each way a boot can end.</p>
<script type="application/json">
--8<-- "docs/how-it-works/course/figures/slots.json"
</script>
</div>

Try three unhealthy boots, then three boots that hang. Both end on v1, but only one leaves a
record of why.

### A run takes a cluster through it

One node's upgrade is the same on every node. What differs between distributions is which node may
go down when. An image's flavor says so in its orchestration descriptor, and chalkctl's engine
follows it. This is the descriptor of `acmedb`, the example database that chalkos's tests use:

```json title="pkg/sdk/sim/testdata/acmedb/orchestration.json"
--8<-- "pkg/sdk/sim/testdata/acmedb/orchestration.json"
```

`order` makes the waves: the voters that do not lead go first, one at a time, and the leader goes
last. Before a node reboots, the gate `quorum` asks another voter whether the cluster can spare it,
and the actions move the lead away and drain the node. After the reboot, `uncordon` releases it.
Between waves, the cluster's `health` hook must answer `OK` for the `settle` time.

The trail below is a run of that descriptor on three voters, recorded from the real engine against
simulated nodes. Play it. `db-2` leads, its `leader-transfer` answers `RETRY` once, and the
cluster's health is degraded once after `db-3`.

<div class="course-trail" markdown>

```text
--8<-- "pkg/sdk/sim/testdata/upgrade.golden"
```

</div>

Each node's lines are the ensure steps of one node's upgrade: staged, held by its flavor,
activated, rebooted, found healthy, released. A step reads the node before it acts and does nothing
when the node already reports the result. That is why a run that stops can be run again.

## Read

Read these sections in this order. They take about 35 minutes. Each one comes with something to
look for.

1. [chalkd stages the image in five steps and activates it in a sixth](../node/upgrades.md#chalkd-stages-the-image-in-five-steps-and-activates-it-in-a-sixth),
   6 minutes. Look for the step that first makes the new image bootable, and for what a refused
   config leaves behind.
2. [A new image's entry boots a fixed number of times](../node/boot-and-rollback.md#a-new-images-entry-boots-a-fixed-number-of-times),
   3 minutes. Look for the image that sets the number of tries: the running one or the new one.
3. [The health check decides whether a counted boot is good](../node/boot-and-rollback.md#the-health-check-decides-whether-a-counted-boot-is-good),
   3 minutes. Look for the first thing every check asks, and why a node without it must fall
   back.
4. [Each kind of failure leaves the node in a known state](../node/boot-and-rollback.md#each-kind-of-failure-leaves-the-node-in-a-known-state),
   7 minutes. Look for the three places a boot can fail, and for the case where chalkd does not
   reboot an unhealthy node.
5. [The node boots the new image on trial](../node/upgrades.md#the-node-boots-the-new-image-on-trial)
   and the two sections after it, 6 minutes. Look for how chalkctl tells the new boot from the
   old one, and for what a rerun skips.
6. [Runs and ensure steps](../node/upgrades.md#runs-and-ensure-steps), 6 minutes. Look for what
   the record holds and when it is saved.
7. [What are fencing tokens?](../../operate/runs.md#what-are-fencing-tokens), 4 minutes. Look for
   what stops Alice's run, and for which of the two runs releases the nodes.

## In the code

The node's side is small, because the ESP and the partition table hold the state:

| Mechanism | Code |
| --- | --- |
| The names of UKIs, their generations and counters, the entry that boots next | `pkg/esp`, above all `entries.go` and `stage.go` |
| Writing the inactive slot, staging, activating, the image a rollback boots | `pkg/upgrade` |
| The calls `Upgrade` and `ActivateImage`, and the image's own checker | `pkg/chalkd/staged.go`, `pkg/chalkd/imagecheck.go` |
| The health check, the record of a failed boot, the reboot that leads on | `pkg/chalkd/health.go` |
| What status says of a boot | `pkg/chalkd/boot.go`, `pkg/statusview` |

The cluster's side is the engine and its clients:

| Mechanism | Code |
| --- | --- |
| Plans, waves, ensure steps, records, resumes | `pkg/sdk/engine` |
| `chalkctl upgrade` and its flags, fencing tokens | `pkg/chalkctl/upgrade.go`, `pkg/chalkctl/fence.go` |
| Simulated nodes and scenarios | `pkg/sdk/simnode`, `pkg/sdk/sim` |

[Staging, activation and trials in code](../../contribute/internals/staging.md) follows the node's
side call by call, and [Packages and programs](../../contribute/packages.md) describes each
package.

## Check yourself

Answer each question before you open it.

??? question "A node loses power after chalkd wrote the store of v2 and before it staged the image. What does it boot?"

    It boots v1. Slot B still has random partition UUIDs and the label `_empty`, and v2's UKI has
    a temporary name that systemd-boot ignores, so nothing on the disk leads to the new store.
    The node keeps no upgrade state of its own. Running `chalkctl upgrade` again retires the slot
    and starts over.

??? question "v2 was blessed yesterday. Today its main service fails at every boot. Does the node roll back?"

    No. The health check runs only on a boot that systemd-boot counts, and a blessed entry has no
    counter. The node stays on v2 and its status lists the failed units.
    `chalkctl upgrade --rollback` boots v1 again on request, while slot A still holds it.

??? question "The first boot of v2 hangs at the console, at the prompt for the disk's second key. An hour passes. How many tries are used?"

    One. The health check runs late in the boot, so it never decides a boot that hangs before it,
    and nothing reboots the node. The node stays in that boot until someone resets it. Only then
    does systemd-boot take the next try.

??? question "In the trail, why does the gate before db-1's reboot run on db-2?"

    The descriptor's `quorum` gate runs on any voter other than the target. It asks whether the
    cluster keeps its quorum without the node that is about to go down, which the node itself is
    the wrong one to answer. In the last wave the leader `db-2` is the target, so the gate runs
    on `db-1`.

??? question "Alice's laptop sleeps in the middle of her run. Bob starts the upgrade again from his machine. What happens when Alice's laptop wakes?"

    Her run's next call is refused. Bob's run took a newer fencing token and raised every node to
    it, and a node refuses a call with an older token, with the reason `STALE_FENCE`. Her command
    ends with exit status 75 and her record ends `Fenced`. Her run releases no node, because the
    newer run owns them.

## Homework

Each exercise stands alone. The first two need a checkout of chalkos and Nix, and no virtual
machine.

### Observe: block an upgrade

About 20 minutes. The scenario `blocked.yaml` runs the same upgrade, but the gate `quorum`
answers `DENIED` for `db-1`:

```yaml title="pkg/sdk/sim/testdata/blocked.yaml"
--8<-- "pkg/sdk/sim/testdata/blocked.yaml"
```

Write down, before you run it: which hooks run, which nodes hold the new image at the end, which
nodes reboot, and how the run ends. Then copy the scenario, ask for its trail in a golden file and
run it:

```sh
mkdir /tmp/course
cp -r pkg/sdk/sim/testdata/acmedb pkg/sdk/sim/testdata/db.yaml pkg/sdk/sim/testdata/blocked.yaml /tmp/course/
echo 'golden: blocked.golden' >> /tmp/course/blocked.yaml
nix develop --command go test ./pkg/sdk/sim/cmd -run TestChalksim -update -args run /tmp/course/blocked.yaml
cat /tmp/course/blocked.golden
```

??? success "The trail"

    ```text
    wave 1: db-1
    wave 2: db-3
    wave 3: db-2
    cluster: health OK
    cluster: settle 1m: OK
    db-1: installing acmedb-2, which it pulls from registry.test/acmedb-2
    db-1: installed acmedb-2, staged as chalkos_2.efi
    db-1: beforeReboot gate quorum on db-2: DENIED acmedb/NO_QUORUM "cannot spare a voter"
    run Failed: db-2: quorum on db-2 denied it: acmedb/NO_QUORUM: cannot spare a voter
    ```

    The image is staged on `db-1` before the gate runs, because staging changes nothing that
    boots. The gate denies, so nothing is drained, activated or rebooted. `db-1` keeps the staged
    image, and the next run finds it there.

### Read: the entry that boots next

About 30 minutes. Read `StagedEntry` in `pkg/esp/entries.go` and its callers, and answer:

1. An ESP holds `chalkos_6+3.efi` and `chalkos_06+3.efi`. What does `StagedEntry` return, and why?
2. After a fallback, the ESP holds `chalkos_1.efi` and `chalkos_2+0-3.efi`. Which condition makes
   `StagedEntry` return false?
3. Which two callers in `pkg/chalkd` must agree on what `StagedEntry` says, and what would an
   operator see if they did not?

??? success "Answers"

    1. False. Both names give generation 6, and systemd-boot's order does not say which of two
       such entries boots next, so chalkos reports none.
    2. `highest.Bad()`: the entry with the highest generation has no tries left, so the running
       image boots next.
    3. `bootStatus` in `boot.go`, which reports the image that boots next in the node's status,
       and `stagedEntry` in `staged.go`, which activation, deliveries and trials use to find the
       image in the inactive slot and its config slot. If they differed, status would name an
       image as booting next while a delivery left that image's config slot unwritten.

### Change: a node that falls back

About 45 minutes. Write a scenario of your own in `/tmp/course`, next to the copy from the first
exercise. Start from the clusters, images and runs of `blocked.yaml`, drop its `hooks` and
`expect`, and make `db-3` fall back from the new image with a fault. [Simulation
files](../../reference/simulation.md#faults) lists the faults. Predict the trail, then run the
scenario with a golden file as before.

Then add the expectations that pin what you saw: the nodes that rebooted, the state the run ended
in, and that `db-2` was never touched. The exercise is done when the run passes without `-update`.

??? note "A hint for the fault"

    ```yaml
    faults:
      - {do: fallsBack, node: db-3}
    ```

??? success "What the run shows"

    `db-1` upgrades as before. `db-3` is drained, activated and rebooted, and comes up on the image
    it ran. The run fails there:

    ```text
    run Failed: db-3: waiting for acmedb-2 to be found healthy: it runs 010101010101; it stays held by its flavor; run the command again to wait for it and release it
    ```

    `db-2` has no line in the trail: a run stops at the first node that fails, so the leader keeps
    the old image and the cluster keeps its quorum. `db-3` stays drained, because the run never
    reached its `afterReboot` actions.

## Next

[Extension points and flavors](extension-points-and-flavors.md) is chapter 8. It starts from the
descriptor above: how an image's modules declare hooks, kinds and outputs, and how a flavor uses
them.

To go deeper from here:

- [A rollback boots the image before again](../node/upgrades.md#a-rollback-boots-the-image-before-again)
  covers `chalkctl upgrade --rollback`.
- [Runs, fencing and resuming](../../operate/runs.md) covers records, `--resume` and a paused run.
- [Test orchestration](../../build/test-an-extension.md#test-orchestration) covers scenarios,
  models and explorations.
