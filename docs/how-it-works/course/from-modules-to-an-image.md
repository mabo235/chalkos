---
title: "From modules to an image"
description: "Chapter 2 of the course: how NixOS modules become a read-only store, a root hash and a signed UKI"
---

# From modules to an image

Chapter 2 of [the course](../index.md). It takes about 40 minutes: 15 for this page and 25 for
its readings. The homework is optional.

## The problem

[Chapter 1](the-model.md) took the shell and the package manager away from a node. Whatever a node
runs must therefore arrive complete, and the node must be able to tell that it arrived unchanged.
A system that is installed package by package gives neither: two installs can differ, and nothing
vouches for the files on the disk afterwards.

An image gives both. It is the whole operating system as one file system that nobody writes after
the build, under one hash that one signature covers. This chapter follows an image from its NixOS
modules to a signed image directory.

## The picture

Five ideas carry the image:

- An image is one NixOS system. chalkos's node modules, the platform's modules and the image's own
  are evaluated together, and the result is a closure: every store path the node runs.
- The closure becomes one read-only file system, the store. A hash tree over its blocks ends in a
  single hash, the root hash, and dm-verity checks every block against the tree when the node
  reads it.
- The UKI holds the kernel, the initrd and a kernel command line that names the root hash. A
  signature on the UKI therefore covers every file of the store.
- The root hash is the image's identity. An image has no version and no build number, and two
  builds of the same inputs are the same image.
- Nix builds the image unsigned. The signing key stays outside Nix, and chalkbuild signs a copy.

The first figure shows where the parts end up on a node's disk. The raw disk image of a build
holds the ESP and slot A alone. Slot B, STATE and VAR appear on the node, so nothing a node keeps
is ever part of an image. Choose a part to read what it holds and what checks it.

<figure class="course-figure" id="fig-image-disk">
--8<-- "docs/how-it-works/course/figures/image-disk.svg"
<figcaption>An image on a node's system disk. A dashed arrow points from what checks to what it checks.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-image-disk" markdown>

Firmware { data-part="firmware" data-lit="t-db sdboot uki" }
:   UEFI with Secure Boot on. Its db holds the certificate of the db key, and it starts
    systemd-boot and the UKI only when that key signed them. Nothing in the image checks the
    firmware, which makes it the first link. With Secure Boot off the firmware checks nothing, and
    the chain below has no anchor.
    [Chain of trust](../node/trust.md) starts here.

systemd-boot { data-part="sdboot" data-lit="t-db" }
:   The boot loader, at the path that firmware starts without a boot entry. It lists the UKIs in
    `/EFI/Linux` and boots one of them. The firmware checks its signature at every boot. An
    install writes it, and no upgrade replaces it.
    [The ESP holds systemd-boot and a UKI per slot](../node/image.md#the-esp-holds-systemd-boot-and-a-uki-per-slot)
    has the details.

UKI { data-part="uki" data-lit="t-db t-usrhash" }
:   One EFI binary of about 44 MiB: the kernel, the initrd, the kernel command line and
    os-release, which names the image. One signature covers all four. The firmware checks it at
    every boot. chalkd and the installer check it against db and dbx before they write it, so a
    node never reboots into a UKI its firmware would refuse.

Root hash { data-part="t-usrhash" data-lit="uki tree" }
:   The 32 bytes at the top of the hash tree. The UKI's command line carries them as `usrhash=`,
    so the UKI's signature covers them. chalkd and chalkctl compare images by the root hash alone,
    and chalkctl shows its first 12 hex characters.
    [The root hash identifies an image](../node/image.md#the-root-hash-identifies-an-image)
    explains what follows from that.

Hash tree { data-part="tree" data-lit="t-usrhash t-tree" }
:   A SHA-256 hash for every 4 KiB block of the store, then hashes of those hashes, up to one top
    hash. A store of 250 MiB has a tree of about 2 MiB, in a partition of 128 MiB. dm-verity
    checks the tree itself against the root hash, level by level.

Store { data-part="store" data-lit="t-tree" }
:   The system closure as one erofs file system, compressed with zstd, in a partition of 3 GiB.
    The initrd mounts it read-only at `/usr` and binds its `nix/store` to `/nix/store`. dm-verity
    checks each block against the hash tree when it is read, and a changed block fails to read.
    The store holds no kernel and no initrd, because the UKI carries both.

Slot A { data-part="slot-a" data-lit="store tree" }
:   A slot is a pair of partitions for one store: its hash tree and its data. The initrd finds
    them by partition UUID, and systemd derives both UUIDs from the root hash. A slot that holds
    another store has other UUIDs, so this UKI cannot boot it.
    [Partition UUIDs](../../reference/image-layout.md#partition-uuids) shows the derivation.

Slot B { data-part="slot-b" }
:   Not part of the raw disk image. systemd-repart in the initrd adds it at the image's first
    boot, or the installer lays it out. Both partitions carry the label `_empty` and random
    UUIDs, so nothing boots them. The next upgrade writes its store here, as
    [chapter 7](upgrades-rollback-and-runs.md) shows.

ESP { data-part="esp" data-lit="sdboot uki" }
:   The vfat partition that the firmware reads. Its 1 GiB leaves room for three UKIs: one for each
    slot and the temporary copy of an upgrade. Nothing checks the file system. The firmware checks
    each binary it starts from it.

STATE { data-part="state" }
:   Created on the node, at the first boot or at install, and never part of an image. It holds
    what makes the node this node: its config, its certificates and its secrets. By default it is
    encrypted, and its key is sealed to the node's TPM.
    [Storage and encryption](../node/storage.md) describes it.

VAR { data-part="var" }
:   Created at install from the node's `SystemDisk` document, on the rest of the disk. It holds
    what the node's services write, and the logs. The root file system is a tmpfs, so nothing
    outside STATE and VAR survives a reboot.

</div>

### From modules to a signed image

The second figure shows the build. The order matters: the root hash exists only once the store is
built, and the UKI must name it. The build therefore writes the store first and the ESP last.
Step through it, and watch where the root hash goes.

<figure class="course-figure" id="fig-image-build">
--8<-- "docs/how-it-works/course/figures/image-build.svg"
<figcaption>The build of one image. The steps below fill it in.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-image-build" markdown>

1. `mkImages` evaluates one NixOS system for each image it lists. The modules are chalkos's node
   modules, then the modules of the image's platform, then the image's own.
   { data-lit="modules" }
2. Nix builds the system's closure. It holds neither the kernel nor the initrd, and the build
   fails when a module brings one of them, or a shell, back in.
   { data-lit="modules f-eval" data-set="closure=written" data-text="closure-note='every store path the node runs'" }
3. systemd-repart writes the closure into slot A's data partition as one erofs file system.
   Nothing changes this file system after this step.
   { data-lit="closure f-store slot-a" data-set="store=written" data-text="store-note='erofs, compressed with zstd'" }
4. systemd-repart hashes every block of the store into the hash tree, in the slot's other
   partition. The tree's top hash is the root hash. From here on the image has its identity.
   { data-lit="store f-tree slot-a" data-set="tree=written" data-text="tree-note='root hash 2ece03b0fa09…'" }
5. ukify builds the UKI from the kernel, the initrd, os-release and the kernel command line. It
   adds `usrhash=` with the root hash to that line.
   { data-lit="tree f-hash" data-set="uki=written" data-text="uki-note='usrhash=2ece03b0fa09…'" }
6. systemd-repart runs a second time, on the image of step 4, and fills the ESP: systemd-boot at
   the firmware's default path, and the UKI as `chalkos_1.efi`, generation 1.
   { data-lit="esp" data-set="sdboot=written" data-text="uki=chalkos_1.efi sdboot-note=/EFI/BOOT/BOOTX64.EFI" }
7. The image directory wraps the raw disk image. Its build labels slot A after the root hash,
   writes `metadata.json` with the root hash, and links the schemas and the partition definitions.
   It fails when the image leaves too little room for the next one.
   { data-lit="slot-a f-meta" data-set="meta=written schemas=written repart=written" data-text="store-note='labelled store_2ece03b0fa094b77' meta-note='rootHash 2ece03b0fa09…'" }
8. `chalkbuild sign` copies the image directory, on the machine that holds the db key. In the
   copy it signs systemd-boot and the UKI, and checks both against the certificate. The store is
   the same, so the signed copy has the same root hash.
   { data-lit="db-key t-sign esp" data-set="sdboot=trusted uki=trusted" data-text="sdboot-note='signed with the db key' uki-note='signed; usrhash=2ece03b0fa09…'" }

</div>

Steps 1 to 7 are one `nix build`. Step 8 is optional: a node that does not enforce Secure Boot
installs the unsigned image. Each image also builds as an OCI artifact for a registry, and
`mkImages` returns an installer beside the images.

## Read

Read these sections in this order. They take about 25 minutes. Each one comes with something to
look for.

1. [The flake calls mkImages](../../build/first-image.md#the-flake-calls-mkimages), 4 minutes.
   Look for the three things that define an image, and for what pins the version of chalkos.
2. [An image holds the ESP and one slot](../node/image.md#an-image-holds-the-esp-and-one-slot)
   and the section after it, 2 minutes. Look for who adds the partitions the raw disk image lacks.
3. [The store is a compressed erofs file system](../node/image.md#the-store-is-a-compressed-erofs-file-system)
   and the three sections after it, 5 minutes. Look for how the initrd finds the store, and for
   the three programs that check a UKI.
4. [The root hash identifies an image](../node/image.md#the-root-hash-identifies-an-image),
   2 minutes. Look for what a revision and a tag are for, and why they never reach the store.
5. [The image fixes the kernel, the software and the disk layout](../node/image.md#the-image-fixes-the-kernel-the-software-and-the-disk-layout)
   and the two sections after it, 4 minutes. Look for the mistakes that fail the build, where
   NixOS would fail at boot.
6. [Outputs of an image build](../../reference/image-layout.md#outputs-of-an-image-build),
   5 minutes. Look for which program reads each entry, and for what `repart-output.json` is for.
7. [Sign the image](../../build/sign-images.md#sign-the-image) and
   [Let chalkbuild and the node check the signatures](../../build/sign-images.md#let-chalkbuild-and-the-node-check-the-signatures),
   3 minutes. Look for the files that gain a signature, and for the program that never checks
   one.

## In the code

An image is declared as a name, a platform and modules. This is the call that builds the images
chalkos's own checks and documentation evaluate:

```nix title="nix/testing/fixtures.nix"
--8<-- "nix/testing/fixtures.nix"
```

Most of the build is Nix, and part of it is NixOS's own:

| Mechanism | Code |
| --- | --- |
| `mkImage` and `mkImages`, and the order of the modules | `lib/images.nix` |
| The modules every image is built from | `modules/node`, listed in its `default.nix` |
| Partition sizes, the erofs and dm-verity settings, the definitions a first boot applies | `modules/node/base/disk.nix` |
| The store, the hash tree and the UKI with `usrhash=`, in two runs of systemd-repart | `nixos/modules/image/repart-verity-store.nix` in nixpkgs, which `disk.nix` enables |
| What the store leaves out, and the refusal of a shell | `modules/node/base/closure.nix` |
| The os-release fields, and the refusal of `system.image.version` | `modules/node/upgrade.nix` |
| The image directory: slot A's labels, `metadata.json`, the 80% limits | `modules/node/base/image-directory.nix` |
| The schemas of an image's kinds | `modules/node/kinds` |

The Go side reads and signs what Nix built:

| Mechanism | Code |
| --- | --- |
| Reading an image directory and the parts of its raw disk image | `pkg/image` |
| Reading a UKI's command line and os-release | `pkg/uki` |
| Computing and verifying a hash tree | `pkg/verity` |
| The partition UUIDs of a root hash, and writing a slot | `pkg/storeslot` |
| Signing a copy, and checking it as firmware would | `pkg/imagesign`, `pkg/secureboot`, `pkg/chalkbuild/sign.go` |

[Packages and programs](../../contribute/packages.md) describes each package.

## Check yourself

Answer each question before you open it.

??? question "An image author changes only the tag that mkImages is given, and rebuilds. Do the nodes upgrade?"

    No. The tag and the revision go into `metadata.json` and never into the store, so the store
    and its root hash are the same. A node compares images by the root hash alone. It answers
    that it runs the image already, writes nothing and does not reboot.

??? question "chalkbuild signs a copy of an image directory. Is the copy another image?"

    No. Signing changes two files on the ESP, systemd-boot and the UKI. The store and its hash
    tree stay as they are, so the root hash is the same, and chalkd and chalkctl treat both
    copies as one image. The copies differ in what a firmware with Secure Boot on boots.

??? question "Someone takes a node's disk out and changes one byte of a program in slot A's store. What happens when the node boots?"

    The node boots, because the UKI and its signature are unchanged. It runs until something
    reads the changed block. dm-verity then hashes the block, finds another hash in the tree and
    fails the read. Changing the tree to match gives the tree another top hash than the UKI
    names. Changing `usrhash=` in the UKI breaks the UKI's signature, which the firmware refuses
    when Secure Boot is on.

??? question "The store of a new image fills 85% of its slot. The image would boot. Why does its build fail?"

    Slot sizes are fixed when a node is installed, and every later image must fit the same
    slots. The build keeps a fifth of the slot free, so the image that follows has room to grow.
    The failure reaches the image author at build time, and not an operator in the middle of an
    upgrade.

??? question "A module adds bash to the system path, for a script. What does the author see?"

    A failed build. The build searches the system's closure and the initrd for shells and names
    the store path that brought one in. The author rewrites the script without a shell, or sets
    `chalkos.shell.allow`. With `chalkos.debug.tools`, the image carries bash on purpose.

## Homework

Each exercise stands alone. All three need a checkout of chalkos and Nix. None builds an image or
starts a virtual machine.

### Observe: an image before it is built

About 20 minutes. Nix can evaluate an image's NixOS system without building anything. Create the
directory `/tmp/course` and save this file in it. The file evaluates a plain image for bare metal
from the checkout that `nix eval` runs in:

```nix title="/tmp/course/image.nix"
let
  chalkos = builtins.getFlake (builtins.getEnv "PWD");
  images = chalkos.lib.mkImages {
    images = [
      {
        name = "node";
        platform = "metal";
        modules = [ ];
      }
    ];
  };
in
images.node.nixos.config
```

Write down, before you run anything:

1. how many partitions the raw disk image holds,
2. how many partitions the definitions of a first boot describe, and which of them name a label,
3. whether the kernel parameters of the system name the root hash,
4. the size of the system region in bytes, from the default sizes.

Then run these four commands in the checkout:

```sh
nix eval --impure --json -f /tmp/course/image.nix image.repart.partitions \
  --apply builtins.attrNames
nix eval --impure --json -f /tmp/course/image.nix systemd.repart.partitions \
  --apply 'builtins.mapAttrs (_: p: p.Label or null)'
nix eval --impure --json -f /tmp/course/image.nix boot.kernelParams
nix eval --impure -f /tmp/course/image.nix chalkos.disk.systemRegionSize
```

??? success "What the commands print"

    ```text
    ["00-esp","10-store-verity","20-store"]
    {"00-esp":null,"10-store-verity-a":null,"20-store-a":null,"30-store-verity-b":"_empty","40-store-b":"_empty","50-state":"state"}
    ["audit=1","console=ttyS0,115200","console=tty0","root=fstab","loglevel=4","lsm=ipe,landlock,yama,bpf"]
    7920943104
    ```

    The raw disk image holds three partitions: the ESP and the two of slot A. A first boot
    describes six. The definitions of the ESP and of slot A name no label, because the disk
    already holds those partitions and systemd-repart matches them by their type. Slot A's
    labels carry the root hash, which no definition can know.

    No kernel parameter names the root hash. The evaluation cannot know a hash of a file system
    that is not built yet, so the build adds `usrhash=` when it makes the UKI.

    The system region is 1 MiB for the partition table, 1 GiB for the ESP, two slots of 3 GiB and
    128 MiB each, 128 MiB for STATE and 1 MiB for the backup table: 7,554 MiB.

### Read: where the root hash goes

About 25 minutes. Read `modules/node/base/image-directory.nix`, and the comments on the store's
partitions in `modules/node/base/disk.nix`. Answer:

1. Where does `metadata.json` get the root hash from, and why can `metadataFields` not hold it?
2. `revision` and `tag` reach `metadata.json` and nothing else. What would change for a cluster
   if a module wrote the revision into a file of the system?
3. The checks of `chalkos.imageDirectory.checks` are inputs of the image directory, and not
   NixOS's `system.checks`. What does that keep stable?
4. `fits` counts three UKIs, or one. Which image gets one, and why is one enough for it?
5. Why does the build relabel slot A in a copy of the raw disk image, when systemd-repart has
   labelled it already?

??? success "Answers"

    1. From `repart-output.json` of the built raw disk image: `metadata` runs jq over it and
       takes the first `roothash`. `metadataFields` is written at evaluation, before any store
       exists.
    2. The revision would be part of the store, so every commit would give a new root hash. Every
       commit would then be a new image that every node has to reboot into, also when nothing a
       node runs changed.
    3. The root hash. A check in `system.checks` is part of the system, so changing a check would
       change the image. As inputs of the image directory, the checks still fail its build.
    4. An image whose `storeSize` is null, which is the installer. Nothing upgrades it, so its ESP
       never holds a second slot's UKI or the temporary copy of an upgrade.
    5. The labels hold the first 16 hex characters of the root hash, which is known only after
       systemd-repart has built the image. systemd-repart labels the partitions `store-verity`
       and `store`. The boot never reads the labels, so relabelling changes nothing that boots.

### Change: one flipped bit in the salt

About 30 minutes. `TestVerifyRefusesChanges` in `pkg/verity/verity_test.go` changes a store or its
hash tree in seven ways, and expects `Verify` to refuse each. Add an eighth case that flips one
bit of the salt. The superblock at the start of the hash tree's partition holds the salt from byte
88 on.

Predict which of the errors in the table `Verify` returns, and write the prediction as the case's
`want`. The exercise is done when this passes:

```sh
nix develop --command go test ./pkg/verity -run TestVerifyRefusesChanges
```

??? note "A hint for the case"

    ```go
    {"salt", data, flip(hash, 88), root, "<your prediction>"},
    ```

??? success "What Verify answers"

    `"does not match"`. The superblock still parses, because nothing in it vouches for the salt.
    `Verify` hashes each data block with the changed salt, and the first hash block it computes
    differs from the stored one. With the prediction `"root hash"`, the test fails with:

    ```text
    verity_test.go:140: Verify = data: hash block 14 does not match the blocks it covers, want an error containing "root hash"
    ```

    Hash block 14 is the first block of the tree's lowest level. `Verify` compares each level as
    it computes it, so it stops long before it reaches the root hash.

## Next

[Boot, disks and the chain of trust](boot-disks-and-the-chain-of-trust.md) is chapter 3. It starts
where this one stops: the firmware checks the UKI, the UKI starts the initrd, and the initrd adds
slot B and STATE to the disk.

To go deeper from here:

- [Your first image flake](../../build/first-image.md) builds an image directory and boots it.
- [Add software, drivers and kernel modules](../../build/add-software.md) covers the image's own
  modules, and how to do without a shell.
- [os-release fields](../../reference/os-release.md) lists what a UKI says of its image.
- [Image and partition layout](../../reference/image-layout.md) lists every partition, label and
  file.
