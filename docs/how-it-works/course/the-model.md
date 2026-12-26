---
title: "The model"
description: "Chapter 1 of the course: the three machines of chalkos, what each one holds, and how an image and a config reach a node"
---

# The model

Chapter 1 of [the course](../index.md). It takes about 40 minutes: 15 for this page and 25 for
its readings. The homework is optional.

## The problem

A server that people log in to drifts. Someone installs a package, edits a file or restarts a
service by hand, and after a year no two servers are alike and nobody can say what one of them
runs. NixOS removes the drift from the build: a system is the result of its modules. On a server
it still leaves a shell, a package manager and a writable system, and a rebuild runs on the machine
it changes.

chalkos takes the remaining step. Everything a node runs is built somewhere else, everything that
differs between nodes is data, and the only way to change a node is a call to its API. This
chapter shows the parts that follow from those three rules. Every later chapter takes one of them
apart.

## The picture

Three machines take part. The build host builds and signs images. The operator's workstation holds
the cluster's files and secrets and drives the nodes. The node runs an image. There is no update
server and no control plane of chalkos's own.

Each machine holds something the other two never see:

- The build host holds Nix and the key that signs images. A node has neither.
- The workstation holds the secrets file, with the cluster CA's key. A node gets only the
  certificates and materials it is to hold.
- The node holds its disk keys, sealed in its TPM. They never leave it.

Choose a part to read what it is and which page explains it.

<figure class="course-figure" id="fig-map">
--8<-- "docs/how-it-works/course/figures/three-machines.svg"
<figcaption>The three machines. A solid arrow carries data, and a dashed arrow carries trust.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-map" markdown>

Flake { data-part="flake" data-lit="f-build" }
:   A flake calls `chalkos.lib.mkImages` with a list of images. Each image has a name, a platform
    and NixOS modules. A flavor, such as chalkos-k8s, is a set of such modules.
    [The image](../node/image.md) describes what the modules build.

Image directory { data-part="image-dir" data-lit="f-build" }
:   The output of the build: a raw disk image, `metadata.json` with the image's root hash, and
    the JSON Schemas of the config kinds the image accepts. The schemas travel with the image, so
    chalkctl needs no Nix to check a config.
    [Image and partition layout](../../reference/image-layout.md#outputs-of-an-image-build) lists
    the files.

chalkbuild { data-part="chalkbuild" data-lit="f-sign f-image" }
:   Signs a copy of an image directory for Secure Boot, on the machine that holds the db key. It
    also pushes images to a registry and pulls them from one.
    [The image](../node/image.md) covers signing.

db key { data-part="db-key" data-lit="t-db firmware" }
:   The key that signs systemd-boot and the UKI. It never enters `/nix/store`, which every user
    of the build host can read. The operator enrols its certificate in each machine's firmware
    before the first boot.
    [Chain of trust](../node/trust.md) follows the key.

Cluster files { data-part="cluster-files" data-lit="f-files" }
:   `chalkos.yaml` names the cluster, its images and its nodes, and says which YAML documents
    each node gets. The documents are of kinds such as `Host`, `Network` and `SystemDisk`.
    [Config and cluster files](../node/config.md) describes them.

Secrets file { data-part="secrets" data-lit="t-ca f-files" }
:   One file with the cluster CA, the node issuer, the secret that recovery keys derive from, and
    the keys a flavor declares. Whoever reads it is an admin of every node, so it stays with the
    operator, encrypted.
    [Certificates](../node/certificates.md) explains what it issues.

chalkctl { data-part="chalkctl" data-lit="f-api" }
:   The operator's client. It reads the cluster files, the secrets file and the image
    directories, checks a config before it sends anything, and calls the node API. It runs no
    daemon. The nodes hold their own state, and the record of a run is a file beside the secrets
    file.

Firmware { data-part="firmware" data-lit="t-db f-boot" }
:   UEFI with Secure Boot. It boots only binaries that a certificate in its db signed, which makes
    it the first link of the node's boot chain.
    [Boot, health and rollback](../node/boot-and-rollback.md) follows the chain.

TPM { data-part="tpm" data-lit="t-pcr" }
:   Seals the keys of the encrypted partitions to PCR 7, the measurement of the Secure Boot
    state. The keys unseal only while the firmware boots under the same Secure Boot keys.
    [Storage and encryption](../node/storage.md) explains the unlock.

UKI { data-part="uki" data-lit="f-boot" }
:   One signed file with the kernel, the initrd and the kernel command line. The command line
    names the root hash of the image's store, and dm-verity checks every block read from the store
    against it. The signature on the UKI therefore covers every file of the image.

chalkd { data-part="chalkd" data-lit="f-api f-write t-ca" }
:   The node's agent and the only way in. It serves the node API on port 50000 over mutual TLS
    and accepts only clients whose certificate chains to the cluster CA. A node has no SSH and no
    login.
    [Architecture](../node/architecture.md) names its parts.

Disk { data-part="disk" data-lit="f-write" }
:   Two slots for the store, A and B, of which one runs, and two encrypted partitions: STATE for
    the node's config and certificates, VAR for what the node writes.
    [Storage and encryption](../node/storage.md) describes the layout.

</div>

### From a flake to a running node

The same figure again, in the order things happen. Step through it once, and watch which arrows
carry trust and when.

<figure class="course-figure" id="fig-path">
--8<-- "docs/how-it-works/course/figures/three-machines.svg"
<figcaption>An image and a config on their way to a node.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-path" markdown>

1. `nix build` evaluates the flake's modules and builds an image directory: the raw disk image and
   the schemas of the config it accepts.
   { data-lit="flake f-build image-dir" }
2. chalkbuild signs a copy of the image directory with the db key. The signed UKI names the
   store's root hash, so the one signature covers the whole image.
   { data-lit="image-dir f-sign chalkbuild db-key" }
3. The operator enrols the db certificate in the machine's firmware, once, before the first boot.
   This is the first trust anchor: the firmware boots only what that key signed.
   { data-lit="db-key t-db firmware" }
4. The signed image directory reaches the workstation as plain files. chalkctl reads it beside
   the cluster files and the secrets file. The workstation needs no Nix.
   { data-lit="f-image f-files cluster-files secrets chalkctl" }
5. chalkctl checks each node's documents against the schemas of the image the node gets. A
   misspelled field fails here, before any node is asked.
   { data-lit="cluster-files chalkctl" }
6. The machine boots the installer or the image and waits in maintenance mode. `chalkctl install`
   sends it its config and its certificates, and to an installer the image too. Its materials
   follow with the first `chalkctl config apply` that reaches it.
   { data-lit="chalkctl f-api chalkd" }
7. chalkd lays out the disk and seals the keys of STATE and VAR to the TPM. This is the second
   trust anchor: the disk opens only on this machine, under these Secure Boot keys.
   { data-lit="chalkd f-write disk t-pcr tpm" }
8. The install puts the cluster CA on the node's disk. This is the third trust anchor: from now on
   chalkd accepts only clients whose certificate chains to it.
   { data-lit="secrets t-ca chalkd" }
9. The node reboots. The firmware checks the UKI, the TPM unseals the disk, the node's config is
   applied before the network starts, and chalkd serves in normal mode.
   { data-lit="firmware f-boot uki tpm chalkd disk" }
10. Every later change is a call to chalkd: a status, a config delivery, an upgrade. An upgrade
    starts at step 1 with a new image, and chalkd writes it beside the running one.
    { data-lit="chalkctl f-api chalkd f-write disk" }

</div>

The path has one direction. An image flows from the build host to the node, a config flows from
the workstation to the node, and nothing flows back except what the node reports about itself.

## Read

Read these in this order. They take about 25 minutes. Each one comes with something to look
for.

1. [What is chalkos](../../get-started/what-is-chalkos.md), from the top to "Certificates renew,
   CAs rotate on command", 10 minutes. Look for what the image decides and what config decides,
   and for why a node keeps config per image.
2. [Three machines take part](../node/overview.md#three-machines-take-part), 3 minutes. Look for
   the three trust edges and for what chalkctl reads.
3. [A node passes through stages](../node/overview.md#a-node-passes-through-stages) and the rest
   of the page, 12 minutes. Look for the one way from normal mode back to maintenance mode, and
   for what a node does in place of each thing it lacks.

## In the code

The repository has two halves that never call each other. Nix builds images, and Go does
everything else. Go code never evaluates Nix.

| Machine | Program | Code |
| --- | --- | --- |
| Build host | `mkImages` and the node's modules | `lib/images.nix`, `modules/node` |
| Build host | chalkbuild | `cmd/chalkbuild`, `pkg/chalkbuild` |
| Workstation | chalkctl | `cmd/chalkctl`, `pkg/chalkctl`, `pkg/fleet`, `pkg/clustersecrets` |
| Node | chalkd | `cmd/chalkd`, `pkg/chalkd` |
| All three | The node API and the image's contract | `api/chalkos/node/v1/node.proto`, `pkg/contract` |

The halves meet in files. The image directory carries the schemas that chalkctl checks against,
and the image carries the same schemas in `/etc/chalkos` for chalkd.
[Nix and Go meet at the image and the node's config](../../contribute/architecture.md#nix-and-go-meet-at-the-image-and-the-nodes-config)
names the three meeting places.

Cluster files are the smallest complete view of the model. These are the cluster files of a
single server:

```yaml title="examples/extensions/chalkos.yaml"
--8<-- "examples/extensions/chalkos.yaml"
```

The Cluster names an image by the directory a build put it in. The MachinePool gives that image
to its machines, and each machine gets an address and its files of documents. No line says how to
build anything, and no line holds a secret.

## Check yourself

Answer each question before you open it.

??? question "Which of the three machines needs Nix?"

    Only the build host. chalkctl reads the image directory as plain files, with the schemas
    beside the disk image, so a workstation without Nix can check a config and drive the nodes. A
    node has no Nix and no package manager: its store is read-only, and new software means a new
    image.

??? question "Someone with access to a node's disk changes one file in its store. What notices?"

    dm-verity. Every block read from the store is checked against a hash tree, whose root hash
    the UKI's command line names. The firmware checked the UKI's signature before it started it,
    so the changed block fails the check and the read fails. The same change to the UKI makes the
    firmware refuse to boot it.

??? question "chalkctl checks a config before it sends it. Why does chalkd check it again?"

    chalkctl checks against the schemas of the image the cluster files name for the node. The
    node may run another image, for example between an upgrade's stage and its reboot, or after a
    rollback. chalkd checks against the schemas and change rules of the image it runs, and the
    node's answer decides.

??? question "A machine has booted the installer. It holds no cluster CA yet. How does chalkctl know it talks to the right machine?"

    By the fingerprint of chalkd's certificate, which chalkd prints on the machine's console in
    maintenance mode. `chalkctl install --fingerprint` connects only to that certificate. In
    the other direction, the image's Bootstrap CA, if it has one, decides which clients
    maintenance mode accepts.

??? question "What does an operator lose when the workstation's disk dies?"

    Nothing a node needs today. The nodes hold their own config, certificates and state, and
    keep serving. The operator loses the means to change them, and in time to renew their
    certificates, unless the cluster files and the secrets file exist elsewhere. That is why the
    cluster files belong in version control and the secrets file is kept encrypted, with a
    copy.

## Homework

Each exercise stands alone.

### Observe: find the model in a lab

About 60 minutes. Needs an x86-64 Linux machine with Nix and KVM.

Do the [quick start](../../get-started/quick-start.md), which builds an image and installs it in
a virtual machine. On the way, stop three times and write down an answer before you run the next
command:

1. After `nix build`, before `ls images/node-kvm`: which files does a workstation need from this
   directory to check a config, and which to install a node?
2. Before `chalklab create`: the lab has no real firmware and no build host. Which of the ten
   steps above must chalklab do itself?
3. Before `chalkctl status node1`: which boot entry does the node report, and where does its
   config come from?

??? success "What to compare with"

    1. `schemas` to check a config, and `chalkos.raw` with `metadata.json` to install.
    2. Steps 2 and 3: chalklab creates Secure Boot keys for the lab, signs a copy of the image
       with them and enrols them in the virtual machine's firmware. It then runs the install of
       steps 6 to 8 for you, and its output says so line by line.
    3. `chalkos_1.efi`, the entry of the first image, and `config ... (the cluster files')`.

Then find each trust anchor in the lab. The lab's keys are in
`~/.local/state/chalklab/quickstart/keys`, the cluster CA is in `quickstart.json`, and the status
of the node lists the CAs it trusts.

### Read: follow one call

About 30 minutes. Needs a checkout of chalkos.

Follow `chalkctl status node1` from the command to the node and back. Start at `statusCommand`
in `pkg/chalkctl/status.go`, and answer:

1. Which method of the node API does `readStatus` call first, and where is the method declared?
2. Which role does a client need for it, and in which of chalkd's modes is it served? The answer
   is one line of `pkg/chalkd/server.go`.
3. What does chalkd's handler do when it cannot read one section, such as the disks?
4. Which side writes the lines the operator reads, chalkctl or chalkd?

??? success "Answers"

    1. `Status`, declared as `rpc Status` of `NodeService` in `api/chalkos/node/v1/node.proto`.
       `Info` follows.
    2. The reader role, in normal mode only. The entry of `NodeServiceStatusProcedure` in the
       `permissions` table says `Modes: rpc.NormalOnly, Role: pki.RoleReader`. A procedure
       without an entry is refused.
    3. `Status` in `pkg/chalkd/status.go` leaves the section empty, adds the reason to the
       response's errors and fills in the other sections.
    4. chalkctl. chalkd answers with a `StatusResponse`, and `pkg/statusview` writes it as text.
       The node's console uses the same package, which is why both show the same lines.

## Next

[From modules to an image](from-modules-to-an-image.md) is chapter 2. It takes the first two steps
of the figure apart: what the build host makes of a flake, and what one signature covers.

The chapters after it follow the figure in order: the boot and the disk in chapter 3, config in
chapters 4 and 5, the node API in chapter 6, and upgrades in chapter 7.
