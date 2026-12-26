---
title: "How chalkos works"
description: "How chalkos works and why it works that way"
---

# How chalkos works

These pages are for operators, image authors and contributors who want the mechanism behind a
task. They explain how a node is built, configured, booted, secured and upgraded, and where each
protection stops. For the whole model on one page first, read
[What is chalkos](../get-started/what-is-chalkos.md).

The section has two kinds of pages. The course teaches the mechanisms in order, one chapter at a
time. The pages under [Mechanisms](#mechanisms) are the full account of each mechanism: the
course assigns them as reading, and each one stands alone.

## The course

The course is for new contributors and for anyone who wants to know chalkos in depth. It assumes
a reader who has written NixOS modules and administered Linux servers. It assumes nothing about
chalkos.

A chapter states a problem, shows the mechanism in a figure to step through, assigns sections
of the mechanism pages, maps the mechanism to its code and ends with questions. It takes 35 to 50
minutes. Each chapter also has optional homework of three kinds:

- Observe: predict a result, run something and compare.
- Read: follow a mechanism through the code and answer questions about it.
- Change: write a small scenario, test or change.

Most homework needs only a checkout of chalkos and Nix, because it runs against simulated nodes.
An exercise that needs a virtual machine says so.

The course covers chalkos itself. chalkos-k8s has
[a course of its own](https://k8s.chalkos.dev/how-it-works/#the-course), which builds on this one
and teaches how a flavor is built.

The course has eight chapters, to read in this order. Each one builds on the chapters before it.

1. [The model](course/the-model.md): the three machines, and what each one holds.
2. [From modules to an image](course/from-modules-to-an-image.md): what an image holds, how Nix
   builds it and what one signature covers.
3. [Boot, disks and the chain of trust](course/boot-disks-and-the-chain-of-trust.md): the
   install, the boot, and the keys that open the disks.
4. [Config kinds](course/config-kinds.md): how a module declares a kind, and how its schema
   checks a document.
5. [A delivery from end to end](course/a-delivery-from-end-to-end.md): a config's way from
   chalkctl to a restarted service, and where a mistake stops.
6. [The node API](course/the-node-api.md): mutual TLS, the certificates and what each client
   role may call.
7. [Upgrades, rollback and runs](course/upgrades-rollback-and-runs.md): staging, the trial boot,
   the fallback, and a run over a cluster.
8. [Extension points and flavors](course/extension-points-and-flavors.md): where an image extends
   chalkos, and how a flavor uses each point.

Five deep dives go one level below a chapter. They are optional, and each one stands alone once
its chapter is read:

- [Secure Boot and TPM sealing](course/secure-boot-and-tpm-sealing.md), after chapter 3: the
  keys in the firmware, what PCR 7 measures and when the TPM releases a disk key.
- [Disks, volumes and matching](course/disks-volumes-and-matching.md), after chapter 3: how a
  node finds its disks, pins them and lays out VAR and volumes.
- [Rotation and revocation](course/rotation-and-revocation.md), after chapter 6: how a cluster
  replaces a CA while its nodes stay reachable, and how it takes access away.
- [Sandboxes on a node](course/sandboxes-on-a-node.md), after chapter 8: what confines chalkd
  and the programs an image brings.
- [How chalkos is tested](course/how-chalkos-is-tested.md), after chapter 8: the layers of
  tests, and which one catches which mistake.

## Read in this order

Without the course, these five pages give the model in the fewest steps:

1. [How a node works](node/overview.md) follows a node from build to upgrade.
2. [The image](node/image.md) describes what a node boots.
3. [Config and cluster files](node/config.md) describes how a node takes its YAML.
4. [Chain of trust](node/trust.md) follows trust from the firmware to the API.
5. [Security model](node/security.md) lists what each protection stops and where it ends.

## Mechanisms

These pages describe the operating system of a node: the base that every image carries. A flavor
adds one role on top of the base. An image's own module sets `chalkos.flavor` to the flavor's name
and declares the flavor's hooks and its orchestration descriptor, and an image carries one flavor at
most. [Orchestrate a flavor](../build/orchestrate-a-flavor.md) builds one. Kubernetes and router
distributions built with chalkos live in
[chalkos-k8s](https://k8s.chalkos.dev/) and
[chalkos-router](https://router.chalkos.dev/), which document their own flavors.

<!-- docgen cards: node/overview.md node/architecture.md node/image.md node/boot-and-rollback.md node/config.md node/config-pipeline.md node/storage.md node/networking.md node/trust.md node/security.md node/certificates.md node/upgrades.md -->
<div class="grid cards" markdown>

-   __[How a node works](node/overview.md)__

    ---

    The machines that build, drive and run a chalkos node, and the stages of a node's life

-   __[Architecture](node/architecture.md)__

    ---

    The parts of chalkos, where each one runs, and how chalkd picks its mode

-   __[The image](node/image.md)__

    ---

    What an image holds: the erofs store on dm-verity, the signed UKI and the A/B slots

-   __[Boot, health and rollback](node/boot-and-rollback.md)__

    ---

    How a node boots, decides whether a boot is healthy, and falls back from an image that is not

-   __[Config and cluster files](node/config.md)__

    ---

    How YAML config documents describe each node, how cluster files give them out and how a node applies them

-   __[The config pipeline](node/config-pipeline.md)__

    ---

    How a delivery passes a node's documents through rules, outputs and effects, at boot and after an upgrade

-   __[Storage and encryption](node/storage.md)__

    ---

    STATE, VAR and volumes, how they are encrypted and unlocked, and how they change after install

-   __[Networking](node/networking.md)__

    ---

    How a node configures its interfaces with systemd-networkd, filters traffic with nftables and keeps its clock

-   __[Chain of trust](node/trust.md)__

    ---

    How trust passes from the firmware to the node API, where each key lives, and what no one can verify yet

-   __[Security model](node/security.md)__

    ---

    What Secure Boot, the TPM, the cluster CA and client roles protect, and what they do not

-   __[Certificates](node/certificates.md)__

    ---

    The cluster CA, the node issuer and the certificates of the node API, how they are renewed and rotated, and why the clock matters

-   __[Upgrades](node/upgrades.md)__

    ---

    How a new image reaches a node, how the node writes and checks it, and how it boots it on trial

</div>
<!-- end docgen cards -->
