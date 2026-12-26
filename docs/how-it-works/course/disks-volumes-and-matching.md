---
title: "Disks, volumes and matching"
description: "A deep dive of the course: how a node finds its disks, pins them and lays out VAR and volumes"
---

# Disks, volumes and matching

A deep dive of [the course](../index.md), to read after chapter 3. It takes about 40 minutes: 20
for this page and 20 for its readings. The homework is optional.

## The problem

A node partitions its own disks at every boot, with nobody watching. Its config names those disks
before the node has seen them, by a path or by a model and a size. Between two boots the kernel
may number the disks in another order, a second disk of the same model may arrive, and a disk
may fail. A node that follows its config to the letter then puts a volume on the wrong disk, or
formats a disk that holds data.

The image cannot fix the layout, because disks differ between the machines that share it.
Chapter 3 showed the initrd unlock STATE and VAR. This page shows where VAR and the volumes come
from, and what keeps each on its disk.

## The picture

Five ideas carry the mechanism:

- The image fixes the system region, and the node's documents declare the rest. One `SystemDisk`
  names the system disk and sizes VAR, which follows STATE. Each `Volume` adds a partition behind
  VAR or takes a disk of its own.
- The documents become a storage section. For each disk it holds a reference, a seed and
  systemd-repart definitions, and for each volume how to open and mount it. chalkctl and chalkd
  render it with the same code, and STATE records the section the node has applied.
- A reference is resolved once. The node pins the disk it finds by what identifies the hardware:
  its WWN, its serial or its port. Every later boot looks for the pinned disk and does not read
  the reference.
- systemd-repart creates and grows the partitions, in one run per disk. It assigns an existing
  partition to a definition by a GPT type that derives from the volume's label, so a run on an
  unchanged disk changes nothing.
- One set-up serves the install, every boot and a change on a running node. Only a problem with
  the system disk stops a boot.

### A document beside its definition

`node1` boots from an NVMe disk and has a SATA SSD beside it. Each tab sets one of its three
storage documents beside the definition it renders, from a run of the renderer in `pkg/config`.

=== "SystemDisk"

    ```yaml
    apiVersion: storage.chalkos.dev/v1alpha1
    kind: SystemDisk
    metadata:
      name: system
    spec:
      disk:
        path: /dev/disk/by-id/nvme-Samsung_SSD_990_PRO_2TB_S7KHNJ0W100002
      var:
        size: 200G
    ```

    ```text title="/state/storage/disks/system/50-var.conf"
    [Partition]
    Encrypt=tpm2
    Format=ext4
    Label=var
    SizeMaxBytes=200G
    SizeMinBytes=200G
    TPM2PCRs=7
    Type=65f335d7-a1f7-f6df-b954-a97d9a5db9e6
    ```

    The definition of VAR lies with the disk `system`.

=== "Volume scratch"

    ```yaml
    apiVersion: storage.chalkos.dev/v1alpha1
    kind: Volume
    metadata:
      name: scratch
    spec:
      size: 100G
      mountPoint: /var/lib/scratch
    ```

    ```text title="/state/storage/disks/system/60-scratch.conf"
    [Partition]
    Encrypt=tpm2
    Format=ext4
    Label=scratch
    SizeMaxBytes=100G
    SizeMinBytes=100G
    TPM2PCRs=7
    Type=5360e0d2-eb74-a2c7-02e7-690e7fcc150b
    ```

    The volume names no disk, so its definition joins those of the disk `system`.

=== "Volume data"

    ```yaml
    apiVersion: storage.chalkos.dev/v1alpha1
    kind: Volume
    metadata:
      name: data
    spec:
      disk:
        model: "Samsung SSD 870*"
        type: ssd
      format: xfs
      mountPoint: /var/lib/data
    ```

    ```text title="/state/storage/disks/data/10-data.conf"
    [Partition]
    Encrypt=tpm2
    Format=xfs
    Label=data
    TPM2PCRs=7
    Type=63dd1eb4-1dd2-0d0b-0c1e-27c204214ec8
    ```

    The volume's disk takes the volume's name. The disk `data` has the seed
    `55ba5219-d29b-f473-1116-90a2a5c4c903`.

Four values never come from the operator:

- `Type` is a hash of the label, so each volume has a GPT type of its own.
- The file names order the system disk: `50-var.conf` comes before every `60-<volume>.conf`.
- `Encrypt` and `TPM2PCRs` follow the encryption mode. A volume takes the mode of the
  `SystemDisk` unless it sets its own, and so does VAR.
- The seed is a hash of the node's name and the disk's.

No definition names a device. Its directory names a disk, and the node decides at each boot
which device that is. A definition without size keys fills what its disk has left.

### From documents to partitions

Step through the install of `node1` and one later boot. The machine boots the image from its NVMe
disk, as in chapter 3, and its SSD is blank. Before each step, ask which file on STATE the node
reads next.

<figure class="course-figure" id="fig-path">
--8<-- "docs/how-it-works/course/figures/storage-layout.svg"
<figcaption>What STATE holds about a node's storage, the program that sets the disks up from it, and the disks.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-path" markdown>

1. `chalkctl install` sends the config of `node1`. chalkd translates the three documents into a
   storage section, with an entry for the disk `system` and one for the disk `data`. The section
   exists in the request alone: STATE records none, and the node has pinned no disk.
   { data-lit="doc-system doc-scratch doc-data f-render sec-system sec-data" data-set="sec-system=staged sec-data=staged pin-system=empty pin-data=empty var=absent scratch=absent data=absent other=absent" data-text="sec-head='storage section, in the request' pin-system-note='not pinned yet' pin-system-parts='no partitions yet' pin-data-note='not pinned yet' pin-data-parts='no partitions yet' actor='chalkd, at the install' actor-note='translates the documents into the section' d-data-note='blank; now /dev/sda'" }
2. chalkd writes each disk's definitions below `/state/storage/disks/`. The system disk needs no
   search. It is the disk the node booted from, which udev links as `/dev/disk/chalk-boot-disk`,
   and the install has already checked that the path in the `SystemDisk` leads to it. chalkd pins
   it by the identifiers that udev reports.
   { data-lit="sec-system actor f-pins pin-system region" data-set="pin-system=written" data-text="actor-note='writes the definitions, then finds the disks' pin-system-note='its WWN, serial, port and size'" }
3. No pin exists for the disk `data`, so chalkd waits until udev has processed every disk and
   resolves the selector. Exactly one disk may match. chalkd checks that no other name holds the
   disk, that udev reports a WWN, a serial or a port to recognise it by, and that blkid finds
   nothing on it. Then it pins the disk and writes `disks.json`.
   { data-lit="sec-data actor f-pins pin-data f-data" data-set="pin-data=written" data-text="pin-data-note='its WWN, serial, port and size'" }
4. chalkd runs systemd-repart on the system disk, with the directory of its definitions and its
   seed. No partition has the type of `var` or of `scratch`, so repart creates both behind STATE,
   in the order of the file names. Each is a LUKS2 volume with a key that the TPM seals to PCR 7.
   { data-lit="sec-system f-defs actor f-sys var scratch" data-set="var=written scratch=written" data-text="actor-note='runs systemd-repart, once per disk' var-note='created; locked' scratch-note='created; locked'" }
5. The second run is for the disk `data`, with its own directory and seed. It adds
   `--empty=allow`, which lets repart start a partition table on a blank disk. repart creates the
   one partition, which fills the disk. chalkd records in the pins the PARTUUID that repart
   reports for each volume.
   { data-lit="sec-data f-defs actor f-data data f-pins pin-data pin-system" data-set="data=written" data-text="d-data-note='now /dev/sda' data-note='xfs; created' pin-system-parts='PARTUUIDs of var and scratch' pin-data-parts='PARTUUID of data'" }
6. chalkd gives each new volume the recovery key as a second keyslot. Only then does it record
   the section in `/state/storage/storage.json`, so STATE never records a volume that is not on
   the disks. The install goes on to write the config slot.
   { data-lit="sec-system sec-data var scratch data" data-set="sec-system=written sec-data=written" data-text="sec-head='storage section, in storage.json' actor-note='enrols the recovery key, then records the section'" }
7. The node reboots. In the initrd, `chalkos-storage.service` reads the recorded section, writes
   the definitions again and reads the pins. It compares the disk it booted from with the
   identity pinned as `system`. A boot from any other disk stops here, before a command runs.
   { data-lit="sec-system sec-data pin-system f-pins actor region" data-set="sec-system=active sec-data=active pin-system=active pin-data=none var=none scratch=none data=none" data-text="actor='chalkos-storage, in the initrd' actor-note='compares the boot disk with its pin' var-note=locked scratch-note=locked data-note='xfs; locked'" }
8. It looks for the disk pinned as `data` by its identity and does not read the selector. At
   this boot the kernel calls the disk `/dev/sdb`, and a second SSD of the same model sits in the
   machine. Neither matters, because the pinned WWN names one disk. The node checks that disk
   once more before it changes it: every partition on it must have a type from the disk's own
   definitions.
   { data-lit="pin-data f-pins actor data f-data other" data-set="pin-data=active other=empty" data-text="d-data-note='now /dev/sdb' actor-note='finds the pinned disk; resolves no reference'" }
9. systemd-repart runs on both disks again, with the same definitions and seeds. Each partition
   has the type of its definition and the size it asks for, so repart changes nothing. A
   definition without a partition would get one now, and a partition smaller than its definition
   would grow.
   { data-lit="sec-system sec-data f-defs actor f-sys f-data var scratch data" data-text="actor-note='runs systemd-repart, once per disk'" }
10. `chalkos-storage` unlocks VAR through the link `/dev/disk/chalk-boot/var`, checks its file
    system, mounts it and grows it to the size of the partition. In the booted system, a
    generator writes the units of the other volumes from the same two files. They open `scratch`
    through the boot disk's link for its label, and `data` by the PARTUUID in the pins.
    { data-lit="var scratch data pin-system pin-data" data-set="var=active scratch=active data=active" data-text="actor-note='mounts VAR; a generator mounts the rest' var-note='mounted at /var' scratch-note=mounted data-note='xfs; mounted'" }

</div>

Two orders in these steps protect the node. The pins are written before systemd-repart runs, so
a partition never exists on a disk that the node could not find again. The section is recorded
after the volumes exist, so a boot never sets up a volume that an install or a change left half
made.

### What the node does when something changes

The same parts decide every later case. Choose a case to see its parts and what the node does.

<figure class="course-figure" id="fig-cases">
--8<-- "docs/how-it-works/course/figures/storage-layout.svg"
<figcaption>The installed node1, with a second SSD of the same model as its disk data.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-cases" markdown>

A disk is missing { data-part="data" data-lit="pin-data f-pins actor" }
:   The boot goes on without it. `chalkos-storage` records `pinned disk ... is missing` in
    `/run/chalkos/storage-status.json`, runs no systemd-repart for the disk, and `chalkctl status`
    shows the line `disk data: ...`. The units of the disk's volumes are wanted with `nofail`, so
    they fail alone. The pin stays, and the next boot looks again. Until the disk is back, the
    node refuses a config that changes one of its volumes. The system disk is the exception: a
    boot from another disk with the same image stops in the initrd with `VAR lives on the disk
    ..., which is missing`.

A disk is replaced { data-part="pin-data" data-lit="data other f-pins" }
:   The new disk has another WWN and serial, so it is not the pinned disk, and the old one counts
    as missing. The node never moves a volume by itself. A reference changed to select the new
    disk is refused too: the rule finds that it `resolves to` another disk than the one `the
    volume lives on`, and names a reinstall. One kind of disk is weaker. A disk that reports no
    WWN and no serial is pinned by its port, size and model, and a replacement that agrees in all
    three passes for it. The node still checks a pinned disk at every boot, and refuses one that
    `now holds data chalkos did not create`.

A second disk matches { data-part="other" data-lit="sec-data pin-data data" }
:   After the pin, nothing happens. The selector of `data` is not read again, so the new disk
    stays untouched. Before the pin, the node refuses to choose, with `2 disks match model
    "Samsung SSD 870*", type "ssd", refusing to choose:` and both disks. That fails an install,
    which must create every volume it records. A config that adds the volume to a running node is
    refused the same way. A narrower selector, such as the serial, settles it.

Device names change { data-part="pin-system" data-lit="region pin-data data" }
:   No file on STATE depends on a kernel name such as `/dev/sda`. The pins hold identities. The
    system disk is the one the node booted from, and its partitions are opened through
    `/dev/disk/chalk-boot/<label>`. The volumes of other disks are opened by PARTUUID. A reference
    such as `path: /dev/sdb` is read once, for the pin. A pin also gains identifiers: when udev
    reports a WWN that it lacked at the first boot, the node adds it to the pin.

A volume is added { data-part="sec-data" data-lit="doc-data f-render f-defs actor f-data data pin-data" }
:   A new `Volume` is an additive change, so a running node applies it without a reboot.
    chalkd renders the section again and finds and pins a new disk. systemd-repart must succeed
    on the disks the change touches. A new encrypted volume gets the node's fallback keyslot, so
    the config comes with the fallback secret, and chalkd first checks that the secret opens a
    keyslot the node already has. Then it records the section, reloads systemd and starts the
    volume's units. Each volume has its own LUKS2 header and its own sealed key.

A volume grows { data-part="scratch" data-lit="doc-scratch f-render sec-system f-defs actor f-sys" }
:   `size: 200G` in place of `100G` is additive as well. The definition of `scratch` now asks for
    `SizeMinBytes=200G`. systemd-repart finds the partition by its type and enlarges it where it
    lies, and chalkctl prints `volume scratch: larger: 200G instead of 100G`. A smaller size goes
    the other way: the rules refuse the whole config and name `chalkctl storage reset`.

A volume is reset { data-part="doc-scratch" data-lit="scratch sec-system pin-system actor f-sys" }
:   A change that cannot keep the data, such as `format: xfs`, takes `chalkctl storage reset
    node1 scratch`. chalkd first checks that the partition lies on the volume's pinned disk and
    has the PARTUUID recorded for the volume. It stops the volume's units, wipes the partition,
    deletes it from the partition table and drops its PARTUUID from the pins. From there the
    volume is a new one: systemd-repart creates it from its definition, it gets its fallback
    keyslot, and its units start. VAR cannot be reset, because the running node lives on it.

</div>

## Read

Read these sections in this order. They take about 20 minutes. Each one comes with something to
look for.

1. [The system region comes first and VAR fills the rest](../node/storage.md#the-system-region-comes-first-and-var-fills-the-rest)
   and the section after it, 2 minutes. Look for how many partitions of one disk may leave their
   size unset.
2. [A disk is found once and then pinned](../node/storage.md#a-disk-is-found-once-and-then-pinned),
   2 minutes. Look for the two conditions under which the node takes a disk it has not pinned.
3. [Additive changes apply while the node runs](../node/storage.md#additive-changes-apply-while-the-node-runs),
   3 minutes. Look for the one change that is neither applied nor refused.
4. [A missing disk stops the boot only when it is the system disk](../node/storage.md#a-missing-disk-stops-the-boot-only-when-it-is-the-system-disk)
   and [Limits](../node/storage.md#limits), 1 minute. Look for what a workload needs when it
   writes below a volume's mount point.
5. [pkg/config renders the definitions](../../contribute/internals/storage-matching.md#pkgconfig-renders-the-definitions)
   and the section after it, 2 minutes. Look for why a `Volume` may not pass `CopyFiles` through.
6. [Find the disks](../../operate/storage-volumes.md#find-the-disks), 1 minute. Look for the
   columns of `chalkctl disks` that are also keys of a selector.
7. [Apply the change](../../operate/storage-volumes.md#apply-the-change) and the three sections
   after it, 4 minutes. Look for the four states of a volume in `chalkctl status`.
8. [Volume](../../reference/kinds.md#volume) and the kind's
   [change rules](../../reference/builtins.md#rules-volume), 4 minutes. Look for what each rule
   takes: a reset, a reinstall or a refusal.

## In the code

One function decides whether two descriptions are of the same disk. Every pin is compared with
it, at every boot:

```go title="pkg/storage/disks.go"
--8<-- "pkg/storage/disks.go:same"
```

The rest of the mechanism is spread over a renderer, a package of types and the code that runs
on the node:

| Mechanism | Code |
| --- | --- |
| The kinds `SystemDisk` and `Volume`, and their change rules | `modules/node/kinds/builtin/storage.nix` |
| The storage section and its definitions, from the documents | `pkg/config/storage.go` |
| The section, the pins, identities, selectors and the derived UUIDs | `pkg/storage` |
| Finding and pinning the disks, the runs of systemd-repart, opening VAR | `pkg/storage/node/storage.go` |
| A change on a running node, and the deletion a reset starts with | `pkg/storage/node/change.go`, `pkg/chalkd/volume.go` |
| The units of the other volumes, and what the rules learn about the disks | `pkg/storage/node/units.go`, `pkg/storage/node/facts.go` |
| The initrd's two units and the generator | `modules/node/base/storage.nix`, `cmd/chalkos-storage` |
| The system region's definitions and udev's links for the boot disk | `modules/node/base/disk.nix` |

## Check yourself

Answer each question before you open it.

??? question "An operator renames the volume scratch to cache in the node's file and applies the config. What does the node do?"

    It refuses the whole config and changes nothing. A volume's name is its partition label, and
    its GPT type derives from the label. To the rules, `scratch` is a volume that the config
    removes, which takes a reinstall, and `cache` is a new one. Without the rule, systemd-repart
    would find no partition of the type of `cache` and create an empty one beside `scratch`. A
    new name never carries data over.

??? question "At the first boot, udev reported a serial and no WWN for the disk data. After a firmware update of the disk it reports both. Does the node still find the disk?"

    Yes. `Same` compares the strongest identifier that both sides have. The pin has no WWN, so
    the serial and the model decide, and they agree. The node then adds the WWN to the pin, and
    later boots compare by it. A pin that held another WWN would not match, whatever the serial
    says.

??? question "The cable of the disk data came loose, and the node booted without the disk. The operator applies a config that raises scratch to 200G. Is it applied?"

    Yes. The rule about a missing disk refuses a volume on that disk when the config creates or
    changes it, and this config leaves `data` as it was. chalkd then needs systemd-repart to
    succeed on the disks that the change touches, which is the system disk alone. `data` stays
    in the status as a disk with a problem until a boot finds it again.

??? question "Someone copies the system disk of node1, block by block, onto a larger disk, and boots the machine from the copy alone. How far does the boot get?"

    To `chalkos-storage.service`, which stops it. STATE unlocks, because its header came over
    with the copy and the TPM is the same. The pin of `system` on that STATE still describes the
    old disk. The copy has another WWN and serial, and another size where the old disk was
    pinned by its port, so `Same` says no. The unit fails with `VAR lives on the disk ..., which
    is missing` before it runs a command on the copy. A node moves to a larger system disk by a
    reinstall and not by a copy.

??? question "At the install, the selector of data finds the right SSD, but the SSD still carries an old ext4 file system. What state is the machine in afterwards?"

    Not installed, with a system disk that already holds VAR and `scratch`. chalkd finds the
    disks first and refuses the SSD because it `carries data (ext4)`. It writes nothing to it
    and does not pin it. systemd-repart still runs on the system disk. The install then fails,
    because an install must create every volume, so nothing records the section and no marker
    is written. The operator wipes the SSD and runs the install again. This time repart finds
    VAR and `scratch` by their types and changes nothing on the system disk.

## Homework

Each exercise stands alone. The first needs a shell with `sha256sum`, and the others a checkout
of chalkos and Nix. None needs a node.

### Observe: a type and a seed by hand

About 10 minutes. `storage.UUIDOf` writes the first 16 bytes of a SHA-256 hash as a UUID. A
partition's type is the `UUIDOf` of `chalkos-partition-type:` and its label. A disk's seed is the
`UUIDOf` of `chalkos-seed:`, the node's name, a slash and the disk's name.

`node1` and `node2` each hold the `Volume` named `data` from the tabs above. Write down which
value the two nodes share: the type of the partition, or the seed of the disk. Then hash four
inputs, and compare the first 32 digits with the tabs and with the `50-state.conf` of chapter 3:

```sh
printf '%s' chalkos-partition-type:state | sha256sum
printf '%s' chalkos-partition-type:data | sha256sum
printf '%s' chalkos-seed:node1/data | sha256sum
printf '%s' chalkos-seed:node2/data | sha256sum
```

??? success "The four hashes"

    ```text
    480b784212361abb0339e5503b43122a76fb9a31b81732bc12e169ba9a8a0c10  -
    63dd1eb41dd20d0b0c1e27c204214ec8a68991d24093583cc61ed2b8ac560a38  -
    55ba5219d29bf473111690a2a5c4c903853d5fe23a6610e7ec92329708f87d96  -
    8c1f2109f66978457588a8c5822e27dd5fd3bfbf503146cca2ed4aab8fd3b60e  -
    ```

    The first hash starts with the `Type` of STATE, which the image's Nix code derives from the
    same input. The second starts with the `Type` in `10-data.conf`. The label is its only
    input, so every node with a volume `data` has it. The seeds differ with the node's name.
    systemd-repart derives the UUID of a new partition from the seed, so the same definition
    gives one node the same PARTUUID on every run, and two nodes different ones.

### Observe: documents of your own

About 15 minutes. The renderer is the function `storage` in `pkg/config/storage.go`. No command
prints its result, so a test does. Save this file as `pkg/config/own_test.go`:

```go
package config

import (
	"maps"
	"os"
	"slices"
	"testing"
)

// TestOwnStorage prints the repart definitions of the documents in the file DOCS.
func TestOwnStorage(t *testing.T) {
	text, err := os.ReadFile(os.Getenv("DOCS"))
	if err != nil {
		t.Fatal(err)
	}
	set, err := parseSet(t, string(text))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := set.storage("node1")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sec.DiskNames() {
		disk := sec.Disks[name]
		t.Logf("disk %s: found by %s, seed %s", name, disk.Ref, disk.Seed)
		for _, file := range slices.Sorted(maps.Keys(disk.Repart)) {
			t.Logf("%s\n%s", file, disk.Repart[file])
		}
	}
}
```

Write the three documents of the tabs above into `/tmp/own.yaml`, with `---` between them, and
run the test:

```sh
DOCS=/tmp/own.yaml nix develop --command go test ./pkg/config -run TestOwnStorage -v
```

It prints the definitions of the tabs. Then make two changes, and predict the output of each
before you run the test again:

1. Add `encryption: {mode: none}` to the spec of the `SystemDisk`, and `encryption: {mode: tpm2}`
   to the spec of `scratch`.
2. Undo the first change, and remove the size of VAR and the size of `scratch`.

Delete the test file afterwards.

??? success "What the renderer prints"

    After the first change, only `scratch` is encrypted. VAR and `data` take the mode of the
    `SystemDisk`, and STATE does too:

    ```text
    === RUN   TestOwnStorage
        own_test.go:26: disk system: found by /dev/disk/by-id/nvme-Samsung_SSD_990_PRO_2TB_S7KHNJ0W100002, seed 77e03e81-d2db-a214-8bf6-67138e5e0291
        own_test.go:28: 50-var.conf
            [Partition]
            Format=ext4
            Label=var
            SizeMaxBytes=200G
            SizeMinBytes=200G
            Type=65f335d7-a1f7-f6df-b954-a97d9a5db9e6
        own_test.go:28: 60-scratch.conf
            [Partition]
            Encrypt=tpm2
            Format=ext4
            Label=scratch
            SizeMaxBytes=100G
            SizeMinBytes=100G
            TPM2PCRs=7
            Type=5360e0d2-eb74-a2c7-02e7-690e7fcc150b
        own_test.go:26: disk data: found by model "Samsung SSD 870*", type "ssd", seed 55ba5219-d29b-f473-1116-90a2a5c4c903
        own_test.go:28: 10-data.conf
            [Partition]
            Format=xfs
            Label=data
            Type=63dd1eb4-1dd2-0d0b-0c1e-27c204214ec8
    --- PASS: TestOwnStorage (0.00s)
    ```

    After the second, the renderer refuses the set, because two partitions would each fill what
    the system disk has left:

    ```text
    === RUN   TestOwnStorage
        own_test.go:22: invalid storage:
            - at most one volume per disk may have size = null; on the system disk these do: var, scratch
    --- FAIL: TestOwnStorage (0.00s)
    ```

    `chalkctl validate` prints the same message, because it runs the same renderer.

### Read: how a disk is found

About 20 minutes. Read `locateDisks` and `resolveNew` in `pkg/storage/node/storage.go`, and the
cases of `TestIdentitySame` in `pkg/storage/disks_test.go`. Answer:

1. `locateDisks` goes through every pinned name before it resolves a reference. What could
   happen otherwise, and which test pins the order?
2. A pinned disk that `Find` returns still goes through `checkUnused`. Which disk is that for?
3. Which case of `TestIdentitySame` has two disks in one port that are not the same disk,
   although each has an identifier of its own?

??? success "Answers"

    1. A new reference could resolve to a disk that already holds the volumes of another name,
       and which name won would depend on their order. `locateDisks` therefore claims every
       pinned disk first, and the identity of a missing one too.
       `TestSetUpRefusesReferenceToPinnedDisk` pins it with a disk `alpha`, which sorts before
       `data` and names the disk of `data` by its path.
    2. A disk that matches its pin by the port alone, which may be another disk in the same
       port. systemd-repart runs with `--empty=allow` and would partition it.
       `TestSetUpChecksPinnedDiskIsUnchanged` puts another disk in the port: blank, with the
       volume's own partition, and with data of three other kinds.
    3. The last one: a WWN on one side and a serial on the other. Each has an identifier that
       the other lacks, so nothing shows that they are the same disk, and `Same` does not fall
       back to the port.

### Change: a test for a second disk that matches

About 30 minutes. `pkg/storage` tests that `Resolve` refuses a selector with two matches. No test
boots a node that has pinned its disk and then meets a second match. Write
`TestSetUpKeepsThePinWhenASecondDiskMatches` in `pkg/storage/node/storage_test.go`. A node
selects its disk `data` by a model glob, and boots once with one disk of that model and again
with two. Assert that the second boot runs systemd-repart on the first disk alone and reports no
problem, and what a node does that meets both disks at its first boot. This must pass:

```sh
nix develop --command go test ./pkg/storage/node -run TestSetUpKeepsThePinWhenASecondDiskMatches
```

??? note "A hint for the fixtures"

    `TestSetUpPinnedDiskMissing` boots twice and replaces `b.Host` in between. `testSection` with
    `editDisk` changes the reference of `data`. A `storagetest.Disk` takes its model from the
    property `ID_MODEL`, and `ranRepartOn` and `readStatus` say what a boot did.

??? success "One solution"

    ```go
    func TestSetUpKeepsThePinWhenASecondDiskMatches(t *testing.T) {
    	first := storagetest.Disk{Name: "vdb", Devnum: "253:16", Props: map[string]string{"ID_MODEL": "ACME_DISK", "ID_SERIAL": "one", "ID_PATH": "pci-0000:00:05.0"}}
    	second := storagetest.Disk{Name: "vdc", Devnum: "253:32", Props: map[string]string{"ID_MODEL": "ACME_DISK", "ID_SERIAL": "two", "ID_PATH": "pci-0000:00:06.0"}}
    	byModel := func(s *storage.Section) {
    		editDisk(s, "data", func(d *storage.Disk) { d.Ref = storage.Ref{Selector: storage.Selector{Model: "ACME*"}} })
    	}

    	r := &tooltest.Runner{}
    	b := newTestBoot(t, r, bootDisk, first)
    	r.Rules = firstBootRules(b)
    	testSection(t, b, byModel)
    	if err := b.SetUp(context.Background()); err != nil {
    		t.Fatal(err)
    	}

    	// A second disk of the same model is plugged in. The pin still names the first.
    	r.Calls = nil
    	b.Host = storagetest.NewHost(t, "vda", bootDisk, first, second)
    	if err := b.SetUp(context.Background()); err != nil {
    		t.Fatal(err)
    	}
    	if !ranRepartOn(r.Calls, "/dev/vdb") || ranRepartOn(r.Calls, "/dev/vdc") {
    		t.Errorf("repart ran on the wrong disk: %v", r.Calls)
    	}
    	if s := readStatus(t, b); s.Disks["data"].Error != "" {
    		t.Errorf("data status = %+v", s.Disks["data"])
    	}

    	// A node that has not pinned the disk yet refuses to choose between the two.
    	r = &tooltest.Runner{}
    	b = newTestBoot(t, r, bootDisk, first, second)
    	r.Rules = firstBootRules(b)
    	testSection(t, b, byModel)
    	if err := b.SetUp(context.Background()); err != nil {
    		t.Fatal(err)
    	}
    	if ranRepartOn(r.Calls, "/dev/vdb") || ranRepartOn(r.Calls, "/dev/vdc") {
    		t.Errorf("repart ran although two disks match: %v", r.Calls)
    	}
    	if s := readStatus(t, b); !strings.Contains(s.Disks["data"].Error, "2 disks match") {
    		t.Errorf("data status = %+v", s.Disks["data"])
    	}
    }
    ```

    The status of the last boot reads:

    ```text
    2 disks match model "ACME*", refusing to choose: /dev/vdb (model "ACME DISK", size 16G, serial "one"); /dev/vdc (model "ACME DISK", size 16G, serial "two")
    ```

    Add `os.Remove(b.PinsFile())` between the first two boots to see the test fail. Without the
    pin, the second boot resolves the selector again and refuses both disks.

## Next

[Secure Boot and TPM sealing](secure-boot-and-tpm-sealing.md) is the deep dive on the keys this
page takes as given: what PCR 7 measures, and when the TPM releases the key of a volume.

To go on from here:

- [Config kinds](config-kinds.md), chapter 4, covers change rules, which decide here whether a
  change is additive or takes a reset or a reinstall.
- [Reinstall a node on its machine](../../operate/add-remove-nodes.md#reinstall-a-node-on-its-machine)
  covers the remedy for a replaced disk, a removed volume and a smaller VAR.
