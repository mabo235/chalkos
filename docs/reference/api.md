---
title: "Node API"
description: "The API chalkd serves on every node, generated from its protobuf definition"
---

# Node API

This page is for authors of clients of the node API, the API chalkd serves on every node; most
readers want [chalkctl](cli/chalkctl.md), its client, instead. chalkd serves the API on TCP port
50000 over TLS, as a Connect service that also answers gRPC and gRPC-Web.

Beside NodeService, which every image serves, chalkd serves the API of a flavor whose program
adds one.

Each method names the modes it is available in and the least role it needs, which
[Roles and credentials](access.md) explains, followed by its request and response messages. The
messages that fields of other messages hold are under [Messages](#messages), and the enumerations
under [Enums](#enums). proto3 fields have no defaults: a field a message leaves out reads as the
zero value of its type, such as an empty string, false, 0 or an unset message. Of the fields whose
type names a oneof, a message sets at most one.

The definition is `api/chalkos/node/v1/node.proto`, package `chalkos.node.v1`.

## NodeService { #nodeservice }

NodeService is the API chalkd serves on each node. Each method's comment says in which modes it
is available: maintenance mode, normal mode or both. It also names the least role a client
certificate needs to call it: reader, operator or admin. Each role may also call what the roles
before it may. A flavor's program may serve its own API beside this one.

chalkd also serves the API without TLS to the console on the machine's screen, through the socket
/run/chalkd/console.sock, which only root can reach. The console has no certificate. Each
method's comment says whether the console may call it; otherwise chalkd refuses the call with
PERMISSION_DENIED. The console's actions are refused while the image turns them off with
chalkos.console.actions.enable.

Calls that change a node in normal mode carry a fencing token in the chalkos-fence header, such
as "lab/43". It names the cluster an executor runs and the token's generation, where higher is
newer. The chalkos-executor header names the executor. The node keeps the newest token it
accepted on STATE and treats a call's token as follows:

  - A newer token is stored before the call runs.
  - An older token is refused with the reason chalkos.dev/STALE_FENCE.
  - An equal token passes only from the executor the node stored with it. From another executor,
    or without the chalkos-executor header, it is refused with chalkos.dev/STALE_FENCE too. This
    stops two executors that took the same generation from both running.
  - A call without a token is refused with chalkos.dev/FENCE_REQUIRED once the node holds a
    token.

Only generations order tokens. The cluster is kept for messages, and a newer token of another
cluster replaces the node's.

A call's token is checked when the call is admitted. It is checked again before the call changes
anything, because a newer token may arrive while the call waits for another change to end. Once a
call has begun changing the node, it finishes. An Upgrade is checked once more before it
activates the image it wrote; if it is refused then, the image stays staged.

These calls are fenced: ApplyConfig, ConfirmConfig, RollbackConfig, ResetVolume, Reboot,
Shutdown, Upgrade, ActivateImage, RollbackImage, Fence, and those calls of the flavor services
that change the cluster, as each says. Reads, an ApplyConfig dry run, calls in maintenance mode
and calls from the console are never fenced.

### Info { #method-info }

Info describes the node and the agent. Available in maintenance and normal mode to readers.
The console may call it.

Request: InfoRequest. Response: InfoResponse.

#### InfoRequest { #message-inforequest }

The request of Info.

No fields.

#### InfoResponse { #message-inforesponse }

The response of Info.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `mode` | Mode | Mode chalkd serves the node in. |
| `image_id` | string | Image ID of the running image, such as "chalkos". |
| `installer` | bool | Whether the node runs the installer, which writes a node's image to another disk. |
| `boot_disk` | string | Device of the disk the node booted from; empty on the installer booted from a CD. |
| `tpm` | bool | Whether the kernel found a TPM, that is, whether /sys/class/tpm lists one. |
| `secure_boot` | SecureBoot | State of Secure Boot. |
| `fingerprint` | string | SHA-256 of the certificate chalkd serves, in lower-case hex. |
| `hostname` | string | Host name of the node, from the kernel. |
| `image` | string | The name of the running image, from its os-release; empty on the installer. |
| `platform` | string | The platform the running image was built for, such as metal or kvm; empty on the installer, which installs images of every platform. |
| `root_hash` | bytes | The verity root hash of the store the node runs, from usrhash= on its kernel command line. It identifies the running image. Empty when it could not be read. |
| `revision` | string | The git revision the running image was built from, according to the node's record of the images it installed; empty when unknown. |
| `tag` | string | The git tag the running image was built from, according to the node's record of the images it installed; empty when unknown. |
| `flavor` | string | The flavor the running image carries, such as "chalktest"; empty on the installer and on a plain image. |
| `node_name` | string | The node's name from its node certificate; empty in maintenance mode and on the installer. |
| `module_policy` | ModulePolicyStatus | Whether the kernel loads modules only from the running image. |
| `chalkos_version` | string | The release of chalkos that chalkd belongs to, as its version command prints it, such as 0.6.0. chalkctl warns when its own release differs, because there is no compatibility between releases. There is no warning when either side is a build without a release, whose version reads unknown. |
| `maintenance_gate` | MaintenanceGate | Whom the node accepts in maintenance mode; unset in normal mode. |
| `architecture` | string | The architecture the node runs on, x86-64 or arm64. Older releases of chalkd leave it empty. |

Field types: [Mode](#enum-mode), [SecureBoot](#enum-secureboot), [ModulePolicyStatus](#message-modulepolicystatus), [MaintenanceGate](#message-maintenancegate).

### Disks { #method-disks }

Disks lists the node's disks and their partitions. Available in maintenance and normal mode to
readers. The console may call it.

Request: DisksRequest. Response: DisksResponse.

#### DisksRequest { #message-disksrequest }

The request of Disks.

No fields.

#### DisksResponse { #message-disksresponse }

The response of Disks.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `disks` | list of Disk | The node's disks, by kernel name. |

Field types: [Disk](#message-disk).

### Contract { #method-contract }

Contract returns the config contract of the image the node runs: its name, platform and flavor,
the schemas of the config kinds it accepts, and its flavor's facts. chalkctl checks config
against the contract before it delivers it. The installer refuses this call, because config is
for the image it installs, and that image comes with its own contract. Available in maintenance
and normal mode to readers. The console may call it.

Request: ContractRequest. Response: ContractResponse.

#### ContractRequest { #message-contractrequest }

The request of Contract.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `staged` | bool | Return the contract of the image staged in the inactive slot. NOT_FOUND without a staged image. |

#### ContractResponse { #message-contractresponse }

The response of Contract: the config contract of the image the node runs.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `schemas` | map of bytes | The image's schemas by file name, from /etc/chalkos/schemas. |
| `image` | string | The image's name, from its os-release. |
| `platform` | string | The platform the image was built for, from its os-release. |
| `flavor_facts` | bytes | The flavor's facts, from the image's flavor-facts.json: a JSON object that orchestration expressions read as node.image. Empty for a plain image and for a flavor without facts. |
| `flavor` | string | The flavor the image carries, such as "chalktest"; empty for a plain image. |
| `orchestration` | bytes | The image's orchestration.json; empty without a descriptor. |
| `hooks` | bytes | The image's hooks.json; empty without hooks. |
| `descriptor_digest` | string | "sha256:" followed by the hex SHA-256 of orchestration.json and hooks.json, concatenated in that order; empty without either. |
| `secrets` | bytes or unset | The image's secrets.json: the managed materials its flavor declares, which chalkctl keeps in the secrets file. Unset if the image has no such file. Set but empty if the file is empty, which chalkctl refuses. |

### Install { #method-install }

Install turns a node in maintenance mode into an installed node and reboots it. The first
message carries the header. An install that did not finish continues when it is run again.
Available in maintenance mode to admins.

On the installer, the image's store data, hash tree, UKI and boot loader follow the header as
chunks. If the header's source names an image in a registry, the installer pulls that image
instead. Once the image's store is on the target disk, the image's own checker checks the
config. This happens before the installer writes STATE or the boot loader, so a refusal,
FAILED_PRECONDITION, leaves a target that boots nothing.

In place, the node installs the image it runs. If the header has a source, the node pulls that
image and writes it into its inactive slot, where the image's checker checks the config. The
image is set to boot next once STATE is written, before the node counts as installed. This has
two consequences:

  - If the pulled image's first boot is never found healthy, the node falls back to the image
    it booted from. It is then installed, but has no config slot for that image. RollbackImage,
    an Upgrade that carries config or a new machine recovers it.
  - If power is lost after the activation and before the node counts as installed, the pulled
    image boots in maintenance mode. Repeating the same Install there finishes the install.

Request: a stream of InstallRequest. Response: InstallResponse.

#### InstallRequest { #message-installrequest }

A message of the Install stream: the header first, then the image's chunks.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `header` | InstallHeader, oneof message | The install's header, in the stream's first message. |
| `chunk` | ImageChunk, oneof message | The next bytes of the image's parts, in every message after the first. |

Field types: [InstallHeader](#message-installheader), [ImageChunk](#message-imagechunk).

#### InstallResponse { #message-installresponse }

The response of Install, which the node sends before it reboots.

No fields.

### ApplyConfig { #method-applyconfig }

ApplyConfig replaces the config of an installed node, or delivers materials, a node certificate
or cluster CAs to it. It applies additive storage changes live and refuses destructive ones.
Available in normal mode to admins.

Config for the running image also goes to the image staged in the inactive slot, or replaces
the pending config, as ApplyConfigRequest.config describes.

With try, the config is on trial: the node rolls it back by itself, as RollbackConfig does,
unless ConfirmConfig confirms it in time. While a config is on trial, the node refuses every
ApplyConfig, Upgrade and RollbackImage with FAILED_PRECONDITION. These cases differ:

  - The node runs the config from before the trial again, for example because the rollback at
    the deadline wrote it and then failed. The node first delivers that config to finish the
    trial, and then the change goes ahead. That delivery needs a lock. While an Upgrade, a
    RollbackImage or the rollback at the deadline holds it, the change is refused with ABORTED.
  - The node runs neither of the trial's configs. The trial ends and the change goes ahead.
  - The node cannot read the trial's record. The change is refused with FAILED_PRECONDITION and
    the reason chalkos.dev/TRIAL_RECORD_UNREADABLE until RollbackConfig removes the record.

Request: ApplyConfigRequest. Response: ApplyConfigResponse.

#### ApplyConfigRequest { #message-applyconfigrequest }

The request of ApplyConfig: a config, or materials, a node certificate or cluster CAs to deliver.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `fallback_secret` | string | Recovery key or password enrolled on the encrypted volumes the config adds. Required when it adds one and the node's fallback is not none. |
| `node_certificate` | bytes | A new node certificate for the node, followed by the certificate of the node issuer that issued it, both PEM. chalkd serves it from then on. Empty keeps the node's current one. |
| `node_key` | bytes | PEM key of node_certificate; empty keeps the node's current one. |
| `trust` | TrustBundle | A new trust bundle for the node, in the form of InstallHeader.trust; unset keeps the node's current one. It must name the node's cluster, and one of its node issuers must have issued the node's certificate. Its cluster CAs must verify the node's certificate, the caller's, and the node issuer that the node issues with. It cannot be delivered together with a node certificate. |
| `config` | string | The node's config, in the form of InstallHeader.config, checked against the running image's schemas. It replaces the node's config as a whole. Empty keeps the node's config and storage, for a request that delivers only materials, a node certificate or cluster CAs. Without staged, the config is for the running image and also for the image in the inactive slot, BootStatus.staged, whether that is staged or active. The exception is a known-good image that a rollback staged, which keeps the config it last ran. Both images check the config before anything changes, the staged one with its own checker. If either refuses it, the request is refused. The running image applies the config first, and then the staged image's config slot is written. If that write fails, the slot keeps its earlier config and the request fails with an error that names the slot. Sending the request again writes it. If there is no staged image but the node holds a pending config, this config replaces the pending one, unchecked, once the running image applied it. The next upgrade then boots the config that was delivered last. With try, the staged image's slot or the pending config is written only when ConfirmConfig confirms the trial. |
| `staged` | bool | Whether the config is only for the image in the inactive slot, BootStatus.staged, whether that is staged or active. chalkd checks the config against that image and keeps it in that image's config slot. For the running image, only the machine's storage changes. The config must meet that image's change rules, which compare it with the running slot's config and the machine. Storage changes the rules accept are made at once, with fallback_secret. Only the config and the fallback secret can be sent with staged. Without a staged image, chalkd parses the config and keeps it as the node's pending config, unchecked, replacing any earlier one. The next upgrade checks it against its image and boots that image with it, unless the upgrade carries its own config. A pending config takes no fallback secret. If it adds an encrypted volume, the upgrade must carry the secret. |
| `materials` | Materials | The node's materials, cut from the secrets file for its role. They replace those the node holds; unset keeps them. The node refuses a material its image does not declare, and materials of a cluster other than the one its current materials belong to. |
| `try` | google.protobuf.Duration | How long the config is on trial, at most 24 hours. Unset applies the config for good. Unless ConfirmConfig confirms the config within this time, the node rolls it back by itself, as RollbackConfig does. A reboot before the confirmation also restores the config from before the trial. Only config for the running image can be on trial, so try cannot be combined with staged, materials, a node certificate or cluster CAs. The node refuses a trial with FAILED_PRECONDITION if it has no config yet, if it already runs this config, or if the config changes the node's storage, which a rollback cannot undo. |
| `ignore_units` | list of string | With try, systemd units that ConfirmConfig's health check skips, in addition to those the image ignores. Use it for a unit that failed before the trial and has nothing to do with it, such as demo.service. Each must be a unit name. The node keeps them with the trial. |
| `dry_run` | bool | Whether the node only checks the request and changes nothing: no config, storage, material, certificate, effect or fence. The node runs every check a delivery runs, including the image's renderers and their checks, and with try also the trial's conditions. It refuses the request as the delivery would, or answers with the delivery's plan and storage changes. The fencing token is not checked. With staged, the staged image checks the config. If no image is staged, the response names the config that would become the pending config. Without staged, the staged image checks the config too. The response then names its slot as the delivery would write it, or the pending config the delivery would replace. |
| `discard_pending` | bool | Whether chalkd drops the node's pending config, which a request with staged stores when no image is staged. Requires staged and no config. The response names the config that was dropped. |
| `ignore_readiness` | bool | For a config delivery to the running image: treat a failed runtime readiness probe as a warning and continue its effect. Validation, prerequisite actions and the trial's confirmation still apply. A later rollback runs its readiness probes as usual. |

Field types: [TrustBundle](#message-trustbundle), [Materials](#message-materials).

#### ApplyConfigResponse { #message-applyconfigresponse }

The response of ApplyConfig: what the delivery changed on the node.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `changes` | list of StorageChange | Storage changes that were applied; for a dry run, those the delivery would apply. |
| `restarted_units` | list of string | Units the delivery restarted because of the image's effects. |
| `warnings` | list of string | Warnings about effects that ran although their rule could not be evaluated, or although their readiness probe failed and was ignored. They do not contain the values the rule or probe read. |
| `plan` | Plan | For a dry run, what the delivery would do; unset otherwise. |
| `pending` | PendingConfig | The node's pending config. If a request with staged finds no staged image, this is the config that is now pending, or for a dry run would be. For discard_pending it is the config that was dropped, or unset when the node held none. For config to the running image, when no image is staged and the node holds a pending config, it is the config that replaced it. A dry run or a trial returns the config that would replace it, without since. Unset for other requests. |
| `staged` | StagedSlot | The staged image's config slot, for config delivered to the running image while an image other than the known-good one is staged in the inactive slot. That image's checker has accepted the config. This is the slot as the delivery wrote it, as a dry run would write it, or as a trial's confirmation will write it. Storage changes the staged image's config makes beyond the running image's are included in changes. Unset otherwise. |

Field types: [StorageChange](#message-storagechange), [Plan](#message-plan), [PendingConfig](#message-pendingconfig), [StagedSlot](#message-stagedslot).

### GetConfig { #method-getconfig }

GetConfig returns the config of one slot as it was delivered, with secret values replaced by
their hashes. It can return the running image's config, its previous one or the staged image's.
Available in normal mode to admins.

Request: GetConfigRequest. Response: GetConfigResponse.

#### GetConfigRequest { #message-getconfigrequest }

The request of GetConfig.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `staged` | bool | Return the staged image's config instead of the running one's. If no image is staged, return the node's pending config. |
| `previous` | bool | Return the running image's previous config, the one RollbackConfig delivers again, instead of the current one. Cannot be combined with staged. |

#### GetConfigResponse { #message-getconfigresponse }

The response of GetConfig: the config of one slot.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `documents` | string | The slot's documents as delivered, each one JSON document, separated by --- as in ApplyConfigRequest.config. The values of Secrets, and of Secret objects embedded in a document, are replaced by their lower-case hex SHA-256. config_version is the hash of these documents. |
| `version` | string | The slot's version, in the form of StatusResponse.config_version. |

### ResetVolume { #method-resetvolume }

ResetVolume wipes one volume and creates it again as the delivered config defines it. It
refuses VAR, a volume the config no longer has and a volume the config moves to another
disk. Available in normal mode to admins.

Request: ResetVolumeRequest. Response: ResetVolumeResponse.

#### ResetVolumeRequest { #message-resetvolumerequest }

The request of ResetVolume.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `volume` | string | Name of the volume to reset. |
| `fallback_secret` | string | Recovery key or password enrolled on the volume if it is encrypted. Required then, unless the node's fallback is none. |
| `config` | string | The node's config, in the form of ApplyConfigRequest.config, checked against the running image's schemas. The volume is created as this config defines it. Required. |

#### ResetVolumeResponse { #message-resetvolumeresponse }

The response of ResetVolume, sent once the volume has been created again.

No fields.

### Status { #method-status }

Status reports the state of an installed node: its config versions, storage, failed units,
certificates, trust, clock, boot and outputs. Each flavor reports its own state in its
service's Status. If the node cannot read a section, it leaves it empty, names it in
StatusResponse.errors and still returns the others. Available in normal mode to readers. The
console may call it.

Request: StatusRequest. Response: StatusResponse.

#### StatusRequest { #message-statusrequest }

The request of Status.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `check_health` | bool | Whether to check the health of the current boot and report it in BootStatus.health. The node runs the same checks as a boot's health check, including the flavor's, which may take a few seconds. A client uses this to wait for a node it rebooted. |

#### StatusResponse { #message-statusresponse }

The response of Status: the state of an installed node.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `disks` | list of DiskStatus | The disks of the node's storage, by name, as the boot's storage setup left them. |
| `volumes` | list of VolumeStatus | The volumes of the node's storage, by name. |
| `failed_units` | list of string | Names of the systemd units that failed. |
| `certificates` | list of CertificateStatus | Every certificate the node holds or issues with, its expiry and any action it needs. |
| `time` | TimeStatus | How the node keeps its clock. |
| `trust` | list of TrustStatus | What the node trusts and issues with, by fingerprint. |
| `boot` | BootStatus | The image the node booted, and the images upgrades installed beside it. |
| `platform` | string | The platform the running image was built for. |
| `config_version` | string | The version of the config stored in the running image's slot. It is the lower-case hex SHA-256 of the documents in GetConfigResponse.documents, in canonical JSON, ordered by apiVersion, kind and name. Empty on a node that runs no config. |
| `staged_config_version` | string | The version of the config kept for the image in the inactive slot, BootStatus.staged, in the form of config_version. Empty without a staged image or config for it. |
| `outputs` | list of OutputStatus | The image's outputs, by name. |
| `previous_config_version` | string | The version of the running image's previous config, which RollbackConfig delivers again, in the form of config_version. Empty while the node keeps none, for example after an install or an upgrade. |
| `trial` | ConfigTrial | The config on trial; unset when there is none. |
| `trial_error` | string | Why the trial's record cannot be read; empty when there is no such problem. When it is set, trial is unset. The node then refuses every other change until RollbackConfig rolls the config back, which removes the record. |
| `pending_config` | PendingConfig | The unchecked config the node holds for its next upgrade; unset without one. |
| `config_activation` | ConfigActivation | Progress of live activation for the running image. Older nodes omit this field. |
| `errors` | list of SectionError | The sections of the status the node could not read, each with the reason. Their fields are left empty; the other sections are complete. Empty when every section was read. |
| `fence` | Fence | The newest fence the node accepted; unset until the first. |
| `materials` | MaterialsStatus | The materials the node holds; unset when it holds none. |
| `trust_state` | TrustState | What the node trusts and refuses; unset on an installer and on a node without a cluster. |

Field types: [DiskStatus](#message-diskstatus), [VolumeStatus](#message-volumestatus), [CertificateStatus](#message-certificatestatus), [TimeStatus](#message-timestatus), [TrustStatus](#message-truststatus), [BootStatus](#message-bootstatus), [OutputStatus](#message-outputstatus), [ConfigTrial](#message-configtrial), [PendingConfig](#message-pendingconfig), [ConfigActivation](#message-configactivation), [SectionError](#message-sectionerror), [Fence](#message-fence), [MaterialsStatus](#message-materialsstatus), [TrustState](#message-truststate).

### Logs { #method-logs }

Logs streams the journal of the current boot, or of one unit in it. Available in maintenance
and normal mode to readers. The console may call it.

Request: LogsRequest. Response: a stream of LogsResponse.

#### LogsRequest { #message-logsrequest }

The request of Logs.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `unit` | string | Unit whose journal to stream; empty streams the whole boot. |
| `follow` | bool | Whether the stream continues with new entries until the client cancels it. |
| `lines` | uint32 | How many of the boot's last entries the stream starts with, like journalctl --lines. Zero starts with the boot's first entry. |
| `call_id` | string | Return only the lines of the hook call with this ID (CHALKOS_CALL_ID), 8 to 32 lower-case hex digits. unit is then ignored. |

#### LogsResponse { #message-logsresponse }

A message of the Logs stream.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `line` | string | One journal entry, as journalctl's short-iso output prints it. |

### Reboot { #method-reboot }

Reboot reboots the node after it sent the response. Unless forced, it waits until no change of
the node runs. Available in maintenance and normal mode to operators. The console may call it
while the image allows the console's actions.

Request: RebootRequest. Response: RebootResponse.

#### RebootRequest { #message-rebootrequest }

The request of Reboot.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `force` | bool | Reboot at once, even if that interrupts a change of the node, such as an upgrade, a config delivery or an install. Without force, the node waits a few seconds for the change to end. If it does not end, the node refuses the reboot with ABORTED and names the change. |

#### RebootResponse { #message-rebootresponse }

The response of Reboot, which the node sends before it reboots.

No fields.

### Upgrade { #method-upgrade }

Upgrade installs a new image into the node's inactive slot and stages it there. It then
activates the image as ActivateImage does, so the image boots next with boot counting until a
boot is found healthy. It reboots the node if asked to. With the header's stage_only it stops
once the image is staged.

The first message carries the header. The store, its hash tree and the UKI follow as chunks,
unless the header's source names an image in a registry, which the node pulls.

Available in normal mode to operators. Delivering config or a fallback secret with the upgrade
needs the admin role, as ApplyConfig does. Without config, the image gets the node's pending
config, or else the running image's config.

The node checks that the image is for its platform. After the store is written and before the
image is staged, the image's own checker must accept the config the node keeps for the image.
An image or config the node refuses answers FAILED_PRECONDITION. A failure of the node, such as
a full ESP, answers INTERNAL.

The node does not check that the image can be trusted. Without Secure Boot, an operator can run
any image as root with STATE and VAR unsealed, because their keys are sealed only to PCR 7.
Secure Boot limits upgrades to images signed for db.

Request: a stream of UpgradeRequest. Response: UpgradeResponse.

#### UpgradeRequest { #message-upgraderequest }

A message of the Upgrade stream: the header first, then the image's chunks.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `header` | UpgradeHeader, oneof message | The upgrade's header, in the stream's first message. |
| `chunk` | ImageChunk, oneof message | The next bytes of the image's parts, in every message after the first. |

Field types: [UpgradeHeader](#message-upgradeheader), [ImageChunk](#message-imagechunk).

#### UpgradeResponse { #message-upgraderesponse }

The response of Upgrade.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `already_installed` | bool | Whether the node runs the image already, so nothing changed. |
| `entry` | string | The file name of the UKI that boots the image next, including its tries. If the image is only staged, this is the name its UKI has until ActivateImage. |
| `rebooting` | bool | Whether the node reboots into the image. |
| `already_staged` | bool | Whether the inactive slot already held the image, staged or active, because of an earlier upgrade with stage_only or without a reboot. The image was not written again. Its config was replaced by the one the upgrade carries, or by the running image's. |
| `pending` | PendingOutcome | What the upgrade did with the config that was pending when it began; unset when there was none. |
| `active` | bool | Whether the image boots next; false while it is only staged, as with stage_only. |

Field types: [PendingOutcome](#message-pendingoutcome).

### ActivateImage { #method-activateimage }

ActivateImage makes the image staged in the node's inactive slot boot next. It renames the
image's UKI to its boot entry's name, one generation above the others, with the number of tries
the UKI asks for. If the image's boots fail, boot counting falls back to the running image.
Available in normal mode to operators.

It checks the UKI again as an upgrade checks a new one, because the firmware's db may have
changed since. It does not check the config, which the image's own checker accepted before the
image was staged.

A request sent twice activates once: it answers already_active while the image boots next, and
already_installed while the node runs it. It is refused with FAILED_PRECONDITION when no image
is staged, when the staged image has another root hash, or when STATE has no config slot for
the image. If the activation fails, the UKI keeps its staged name and the node keeps booting
the running image.

Request: ActivateImageRequest. Response: ActivateImageResponse.

#### ActivateImageRequest { #message-activateimagerequest }

The request of ActivateImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `root_hash` | bytes | The verity root hash of the staged image's store, from BootStatus.staged. The node refuses any other. Required. |

#### ActivateImageResponse { #message-activateimageresponse }

The response of ActivateImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `entry` | string | The file name of the UKI that boots the image next, including its tries. |
| `already_active` | bool | Whether the image was already set to boot next, from entry, so nothing changed. |
| `already_installed` | bool | Whether the node runs the image already, so nothing changed. |

### DeactivateImage { #method-deactivateimage }

DeactivateImage undoes ActivateImage. It gives the staged image's UKI its staged name back, so
the node boots the running image again. It answers already_inactive if the staged image does
not boot next. It is refused with FAILED_PRECONDITION when no image is staged or the staged
image has another root hash. Available in normal mode to operators.

Request: DeactivateImageRequest. Response: DeactivateImageResponse.

#### DeactivateImageRequest { #message-deactivateimagerequest }

The request of DeactivateImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `root_hash` | bytes | The verity root hash of the staged image's store. It must match the image in the inactive slot. Required. |

#### DeactivateImageResponse { #message-deactivateimageresponse }

The response of DeactivateImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `already_inactive` | bool | Whether the staged image was not set to boot next in the first place, so nothing changed. |

### Diagnostics { #method-diagnostics }

Diagnostics lists the diagnostics the image declares: read-only commands of the image, such as
ip route get, that RunDiagnostic runs. Available in maintenance and normal mode to readers.
The console may call it.

Request: DiagnosticsRequest. Response: DiagnosticsResponse.

#### DiagnosticsRequest { #message-diagnosticsrequest }

The request of Diagnostics.

No fields.

#### DiagnosticsResponse { #message-diagnosticsresponse }

The response of Diagnostics.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `diagnostics` | list of Diagnostic | The image's diagnostics, in name order. |

Field types: [Diagnostic](#message-diagnostic).

### RunDiagnostic { #method-rundiagnostic }

RunDiagnostic runs one of the image's diagnostics with the given arguments. It streams the
command's standard output and standard error, then how the command ended. Available in
maintenance and normal mode to readers. The console may call it. From the
console, only diagnostics of readers and operators run.

It is refused with PERMISSION_DENIED if the caller does not also have the diagnostic's own
role. It is refused with INVALID_ARGUMENT if an argument does not have its parameter's type, or
if a parameter is missing that is not optional and has no default.

chalkd runs the command as a transient systemd unit under a separate user, on a read-only file
system, with only the capabilities the diagnostic names. It stops the command at the
diagnostic's timeout, or once it prints more than 1 MiB. At most four diagnostics run at a
time.

Request: RunDiagnosticRequest. Response: a stream of RunDiagnosticResponse.

#### RunDiagnosticRequest { #message-rundiagnosticrequest }

The request of RunDiagnostic.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | Name of the diagnostic, as Diagnostics lists it. |
| `arguments` | map of string | The value of each parameter given, by parameter name. |

#### RunDiagnosticResponse { #message-rundiagnosticresponse }

A message of the RunDiagnostic stream: output as the command prints it, then how it ended.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `stdout` | bytes, oneof output | Bytes the command printed on standard output. |
| `stderr` | bytes, oneof output | Bytes the command printed on standard error. |
| `exit` | DiagnosticExit, oneof output | How the command ended; the stream's last message. |

Field types: [DiagnosticExit](#message-diagnosticexit).

### RollbackConfig { #method-rollbackconfig }

RollbackConfig delivers the running image's previous config again. That is the config the image
ran before the last delivery replaced it; the node keeps one such config. Available in normal
mode to admins. The console may call it while the image allows the console's actions.

The rollback goes through ApplyConfig's checks and steps: storage changes, outputs, effects,
and the image's change rules, which compare it with the running config and the machine. A
refusal names the rule. The config it replaces becomes the previous one, so a second rollback
undoes the first.

Only the config documents are rolled back. The cluster CAs, the node certificate and the
flavor's payloads stay as they are. An image installed by an upgrade starts without a previous
config.

During a trial it accepts only the version from before the trial, ConfigTrial.previous_version.
It rolls the config on trial back at once and ends the trial. If a rollback at the trial's
deadline wrote that config and then failed, the node runs it already. RollbackConfig then
delivers it again, which finishes the rollback, and ends the trial.

If the node cannot read the trial's record, the record names no version. RollbackConfig then
rolls back to the version asked for, or delivers it again if the node runs it already, and
removes the record once that succeeded. Status reports no trial in this case. After a rollback
at the deadline wrote the config from before the trial, previous_config_version is the config
on trial, and config_version is the version that finishes the rollback.

Request: RollbackConfigRequest. Response: RollbackConfigResponse.

#### RollbackConfigRequest { #message-rollbackconfigrequest }

The request of RollbackConfig.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The version of the previous config to deliver again, from StatusResponse.previous_config_version, or during a trial from ConfigTrial.previous_version. The node refuses any other version with FAILED_PRECONDITION, so a request sent twice rolls back once. Required. |

#### RollbackConfigResponse { #message-rollbackconfigresponse }

The response of RollbackConfig: what delivering the previous config changed, in the terms of
ApplyConfigResponse.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `changes` | list of StorageChange | Storage changes that were applied. |
| `restarted_units` | list of string | Units the delivery restarted because of the image's effects. |
| `warnings` | list of string | Why the rule of an effect could not be evaluated, without the values it read. The delivery ran the effect anyway. |

Field types: [StorageChange](#message-storagechange).

### RollbackImage { #method-rollbackimage }

RollbackImage makes the previous image boot next again: the one the last upgrade replaced.
Until the next upgrade overwrites the inactive slot, the node still has that image's store in
the slot, its UKI on the ESP and its config slot on STATE. The image boots with the config it
last ran. The node reboots into it if asked to.

The node does not write a store. It checks the image's UKI as an upgrade checks a new one, and
renames it to the next generation with the tries it asks for. If the image's boots fail, boot
counting falls back to the running image. If the running image's boot has not been found
healthy yet, the new name has no tries: the previous image stays the node's known-good entry.

Refused with FAILED_PRECONDITION when the node has no previous image, for example while an
upgrade's image is staged. Available in normal mode to operators. The console may call it while
the image allows the console's actions.

Request: RollbackImageRequest. Response: RollbackImageResponse.

#### RollbackImageRequest { #message-rollbackimagerequest }

The request of RollbackImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `root_hash` | bytes | The verity root hash of the previous image's store, from BootStatus.previous. The node refuses any other. It answers already_installed while it runs the image and already_staged while the image boots next, so a request sent twice rolls back once. Required. |
| `reboot` | bool | Whether the node then reboots into the image. |

#### RollbackImageResponse { #message-rollbackimageresponse }

The response of RollbackImage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `already_installed` | bool | Whether the node runs the image already, so nothing changed. |
| `entry` | string | The file name of the UKI that boots the image next, including its tries if it has any. |
| `rebooting` | bool | Whether the node reboots into the image. |
| `already_staged` | bool | Whether the image was already set to boot next, from entry, by an earlier rollback without a reboot. |

### ConfirmConfig { #method-confirmconfig }

ConfirmConfig ends the trial of a config that ApplyConfig delivered with try, and the node
keeps the config from then on. Available in normal mode to admins.

The node must be healthy, as the health check of a boot defines it: chalkd serves, the image's
flavor finds its services healthy, and no unit of the boot failed except those the image
ignores.

A confirmation also writes what the trial's delivery held back until then: the config slot of
the image staged in the inactive slot, or the pending config that the config on trial replaces.

It answers UNAVAILABLE, so that the client asks again, while the node is not healthy. It does
so too when the trial changed during the health check, for example because the rollback at the
deadline was tried meanwhile.

It answers FAILED_PRECONDITION in these cases:

  - No trial of the version is open, unless the node runs that version. A request sent twice
    therefore confirms once.
  - The node no longer runs the version on trial.
  - The deadline has passed, unless the rollback at the deadline failed. While
    ConfigTrial.error is set, a confirmation ends the trial and the rollback's retries.
  - The rollback at the deadline failed after it changed the node. The node keeps trying to
    finish the rollback, and RollbackConfig to the trial's previous version finishes it at
    once.
  - The node cannot read the trial's record. The reason is chalkos.dev/TRIAL_RECORD_UNREADABLE,
    and RollbackConfig removes the record.

Request: ConfirmConfigRequest. Response: ConfirmConfigResponse.

#### ConfirmConfigRequest { #message-confirmconfigrequest }

The request of ConfirmConfig.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The version of the config on trial, from ConfigTrial.version. Required. |

#### ConfirmConfigResponse { #message-confirmconfigresponse }

The response of ConfirmConfig, once the trial ended.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `warnings` | list of string | What the confirmation could not write, and why: the staged image's config slot or the pending config, which the trial's delivery held back. The trial has ended regardless. Delivering the config again writes it. |

### EnrollSecureBoot { #method-enrollsecureboot }

EnrollSecureBoot writes Secure Boot keys into firmware in Setup Mode, as signed updates of its
variables that the client made. It appends to db, then to KEK, and writes PK last, which ends
Setup Mode. Once the keys are written, the node answers and reboots. Available in maintenance
mode to admins.

It refuses firmware that is not in Setup Mode. The updates must write EFI signature lists and
be signed by the KEK and PK they bring. The lists for KEK and PK hold X.509 certificates; those
for db hold X.509 certificates and SHA-256 digests of images.

Unless forced, it also refuses keys under which Secure Boot would refuse the boot loader or the
UKI the node booted. The same goes for the drivers the TPM event log lists in PCR 2, which are
the option ROMs of graphics and network cards. db must allow each of them by digest or by a
Microsoft CA that signs option ROMs, and dbx must not revoke it.

The keys change PCR 7, so the TPM no longer unseals STATE. A node that runs from its own disk
recreates STATE on its next boot.

Request: EnrollSecureBootRequest. Response: EnrollSecureBootResponse.

#### EnrollSecureBootRequest { #message-enrollsecurebootrequest }

The request of EnrollSecureBoot: the signed updates of db, KEK and PK. Each is an
EFI_VARIABLE_AUTHENTICATION_2 descriptor followed by EFI signature lists, which is the data
SetVariable takes, without the attributes.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `db` | bytes | The update appended to db, signed by a certificate from the KEK update. It holds certificates, and SHA-256 digests of images such as option ROMs. |
| `kek` | bytes | The update appended to KEK, signed by the PK update's certificate. |
| `pk` | bytes | The update of PK, signed by its own certificate. |
| `force` | bool | Write the keys even if, under them, Secure Boot would refuse the boot loader or UKI the node booted, or a driver measured into PCR 2. |

#### EnrollSecureBootResponse { #message-enrollsecurebootresponse }

The response of EnrollSecureBoot, which the node sends before it reboots.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `db_before` | list of string | The subjects of the X.509 certificates in db before the update, then its SHA-256 digests of images, each as sha256:&lt;hex>. |
| `db_after` | list of string | The subjects of the X.509 certificates in db after the update, then its SHA-256 digests of images, each as sha256:&lt;hex>. |
| `kek_before` | list of string | The subjects of the X.509 certificates in KEK before the update. |
| `kek_after` | list of string | The subjects of the X.509 certificates in KEK after the update. |
| `drivers_unchecked` | string | Why the node did not check that the new db allows the drivers measured into PCR 2; empty if it did. Usually the machine has no TPM, so there is no event log that lists them, or its event log holds no SHA-256 digests. |

### SecureBootDrivers { #method-securebootdrivers }

SecureBootDrivers lists the UEFI drivers that the firmware loaded from outside its own
firmware, usually the option ROMs of graphics and network cards. The list comes from the TPM
event log, which records their measurements into PCR 2. For each driver it returns where the
firmware found it and its SHA-256 Authenticode digest. Adding the digest to db allows the
driver under Secure Boot. Available in maintenance mode to readers.

Request: SecureBootDriversRequest. Response: SecureBootDriversResponse.

#### SecureBootDriversRequest { #message-securebootdriversrequest }

The request of SecureBootDrivers.

No fields.

#### SecureBootDriversResponse { #message-securebootdriversresponse }

The response of SecureBootDrivers.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `drivers` | list of SecureBootDriver | The drivers measured into PCR 2, in the order the firmware loaded them. |
| `no_event_log` | string | Why the node has no event log to read the drivers from; empty if it has one. Usually the machine has no TPM, or its event log holds no SHA-256 digests. |

Field types: [SecureBootDriver](#message-securebootdriver).

### Shutdown { #method-shutdown }

Shutdown powers the node off after it sent the response. Like Reboot, it waits until no change
of the node runs, unless forced. Available in maintenance and normal mode to operators. The
console may call it while the image allows the console's actions.

Request: ShutdownRequest. Response: ShutdownResponse.

#### ShutdownRequest { #message-shutdownrequest }

The request of Shutdown.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `force` | bool | Power off at once, even while a change of the node runs, like RebootRequest.force. |

#### ShutdownResponse { #message-shutdownresponse }

The response of Shutdown, which the node sends before it powers off.

No fields.

### Fence { #method-fence }

Fence raises the node's fence to the request's chalkos-fence header, as every call that changes
the node does. It returns the fence the node then holds, unset when the request has no token
and the node holds none. An executor that takes a token calls Fence on the nodes it does not
otherwise change, so that older executors stop there too. Available in normal mode to
operators. The console may call it while the image allows the console's actions.

An older token, or the same token from another executor, is refused with
chalkos.dev/STALE_FENCE.

With clear, which only the console may send, it removes the node's fence, even one the node
cannot read. Calls without a token are then admitted again. This is the break-glass way out
when no executor holds the fence any more.

Request: FenceRequest. Response: FenceResponse.

#### FenceRequest { #message-fencerequest }

The request of Fence. The token is in the chalkos-fence header.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `clear` | bool | Remove the node's fence instead of raising it. Only the console may do this. |

#### FenceResponse { #message-fenceresponse }

The response of Fence.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `fence` | Fence | The fence the node holds after it admitted the request. |

Field types: [Fence](#message-fence).

### UpdateTrust { #method-updatetrust }

UpdateTrust gives the node a newer trust bundle without a config delivery, for example for an
urgent revocation. The node keeps the highest list versions and generation it has seen. It
refuses lists that are not signed by a cluster CA it trusts, and closes the connections of
peers it now refuses. It is fenced like every call that changes the node. Available in normal mode to
admins.

Request: UpdateTrustRequest. Response: UpdateTrustResponse.

#### UpdateTrustRequest { #message-updatetrustrequest }

The request of UpdateTrust.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `trust` | TrustBundle | The trust bundle for the node's cluster, as in a delivery. |

Field types: [TrustBundle](#message-trustbundle).

#### UpdateTrustResponse { #message-updatetrustresponse }

The response of UpdateTrust.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `state` | TrustState | What the node holds after taking the bundle. For each list, it is the higher version of the one it had and the one it was given. |
| `closed` | list of string | Connections closed because the node now refuses their peer, such as "cp2 (2 connections)". The lists refuse it, or its certificate is from a cluster CA or node issuer that was removed. |

Field types: [TrustState](#message-truststate).

### IssueNodeCertificate { #method-issuenodecertificate }

IssueNodeCertificate signs a node certificate for the key in the request, with the node issuer
among this node's materials. The certificate is always for the names in the calling node's own
certificate, whatever the request names. A node that has no node issuer of its own renews its
certificate this way. Available in normal mode to nodes. A node of another cluster, or one this
node's trust revokes, cannot call it. It is refused with these reasons:

  - chalkos.dev/NOT_AN_ISSUER: this node holds no node issuer that its trust issues with.
  - chalkos.dev/BAD_CERTIFICATE_REQUEST: the request does not parse, is not signed with its
    key, or is for a key other than ECDSA P-256.
  - chalkos.dev/NOT_ISSUABLE: the node's trust issues no certificate for the name.

Request: IssueNodeCertificateRequest. Response: IssueNodeCertificateResponse.

#### IssueNodeCertificateRequest { #message-issuenodecertificaterequest }

The request of IssueNodeCertificate.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `certificate_request` | bytes | A PKCS #10 certificate request in DER, for an ECDSA P-256 key and signed with that key. |

#### IssueNodeCertificateResponse { #message-issuenodecertificateresponse }

The response of IssueNodeCertificate.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `certificate_chain` | string | PEM. The certificate comes first, then the node issuer that issued it. |

## Messages { #messages }

These messages are held by fields of other messages.

### BootHealth { #message-boothealth }

The health of the boot a node runs.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `healthy` | bool | Whether the node passes a boot's health check. chalkd must serve. If the image's flavor has its own check, that check decides the rest. Otherwise the config must be applied, and no unit of the boot may have failed except those the image ignores. |
| `error` | string | Why the node is not healthy; empty when it is. |
| `settled` | bool | Whether the boot has settled. That means systemd has finished starting (running or degraded) and the image's health timeout has passed since. The health timeout is the time a counted boot has to become healthy. Before the boot settles, the image's flavor may still be starting. A boot that is unhealthy after it settled is likely to stay so. A client should stop waiting only once the boot stays unhealthy for a while, because a single check of the flavor's services may fail on a healthy node. |

### BootImage { #message-bootimage }

An image that a UKI on the ESP boots.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `root_hash` | bytes | The verity root hash of the image's store, which identifies the image. It comes from usrhash= in the UKI or, for the running image, on the kernel command line. |
| `generation` | uint64 | The generation of the UKI's boot entry, from its file name, &lt;image ID>_&lt;generation>.efi. systemd-boot boots the highest first. Zero when the name has none or the entry is unknown. |
| `revision` | string | The git revision the image was built from, according to the node's record of the images it installed; empty when unknown. |
| `tag` | string | The git tag the image was built from, according to the node's record of the images it installed; empty when unknown. |

### BootStatus { #message-bootstatus }

The images on the node's ESP and how the running one booted.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `running` | BootImage | The image the node runs. |
| `entry` | string | File name of the UKI the node booted, in the ESP's /EFI/Linux. It includes the tries counter while there is one. |
| `blessed` | bool | Whether the boot was found healthy and marked good, or was never counted by the boot loader. False while the boot loader counts the boot's tries. |
| `staged` | BootImage | The image in the inactive slot that an upgrade staged, or that an upgrade or a rollback set to boot next. staged_state says which. Unset without one. |
| `failed` | BootImage | The image whose boots used up their tries without being found healthy, so the node fell back from it. Unset without one. Its UKI stays until the next upgrade. |
| `journal` | list of string | The last lines chalkd and the health check logged during the failed image's last boot. The check recorded them on VAR. Empty without that record. |
| `error` | string | Why the boot could not be read; empty when it was. The running image's root hash is still set if the kernel command line could be read. |
| `previous` | BootImage | The image RollbackImage boots: the one an upgrade replaced, whose UKI is on the ESP and whose config slot is on STATE. Unset without one, for example after an install, while another image is staged, or after a fallback. |
| `rollback` | BootImage | The image the last RollbackImage rolled back to, while the node runs it or boots it next. Unset otherwise, and once an upgrade replaced it. A client that rolls back several nodes to one image can tell from it which nodes a rollback has already brought there. |
| `staged_state` | SlotState | Whether the staged image boots next; unspecified without one. |
| `boot_id` | string | The ID of the current boot, from the kernel's random boot_id. It differs for each boot, so a client that rebooted the node can recognise the new boot even when both run the same image. Empty when it could not be read. |
| `health` | BootHealth | The health of the current boot, as the health check of a boot finds the node now. Unset unless the request asked for it. It differs from blessed, which is about the boot entry: an entry stays blessed across boots and is not counted again. health is about this boot, even an uncounted one. |
| `staged_known_good` | bool | Whether the staged image is the node's known-good image; false without a staged image. This happens when a rollback stages an image, active and uncounted, during a boot that was not found healthy and is still counted. Until that boot is found healthy, the node falls back to the known-good image. The image keeps the config it last ran. A delivery does not change its config slot, and config apply --staged refuses other config for it. |

Field types: [BootImage](#message-bootimage), [SlotState](#enum-slotstate), [BootHealth](#message-boothealth).

### BootstrapCA { #message-bootstrapca }

A Bootstrap CA an image carries.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `subject` | string | The CA certificate's subject common name. |
| `fingerprint` | string | SHA-256 of the CA certificate, in lower-case hex. |

### CertificateStatus { #message-certificatestatus }

A certificate the node holds or issues with.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | What the certificate is: "node" and "cluster CA" on every node, "node issuer" on a node that issues node certificates. A flavor adds its own, such as a leaf its images declare. |
| `not_after` | google.protobuf.Timestamp | When the certificate expires; unset when the expiry is unknown. |
| `problem` | string | Why a renewal fails, or a warning; empty when there is nothing to do. Examples are "renewal failing: &lt;reason>; expires &lt;date>", "less than a third of its lifetime remains" and "the node certificate expires on &lt;date>; this image cannot renew it on its own; run chalkctl node renew &lt;node>". A command in the text names the node, or says &lt;node> when the node cannot tell its own name. |
| `fingerprint` | string | The SHA-256 fingerprint of the certificate, in lower-case hex. |
| `issuer` | string | The SHA-256 fingerprint of the issuer's certificate, in lower-case hex; empty when the node does not hold it. |
| `not_before` | google.protobuf.Timestamp | When the certificate starts to be valid; unset when unknown. |
| `issued_at` | google.protobuf.Timestamp | When the certificate was issued; unset when unknown. This is NotBefore plus one hour, because every chalkos issuer backdates certificates by an hour. |

### ConfigActivation { #message-configactivation }

The latest live config delivery and the last version whose live activation finished.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `target_version` | string | The version that the latest delivery attempted to activate. |
| `completed_version` | string | The last completed version, empty when none was recorded. |
| `state` | ActivationState | The state of the latest delivery's activation. |
| `step` | string | The latest activation step started, if any. |
| `failed_step` | string | The first recorded failed step, if any. |
| `from_earlier_boot` | bool | The completed version was recorded before this boot. |
| `attempt_from_earlier_boot` | bool | The latest attempted delivery was recorded before this boot. |
| `unwritten` | bool | chalkd could not write the record the last time it tried. The record may therefore describe an earlier delivery, or none. The journal says why. |

Field types: [ActivationState](#enum-activationstate).

### ConfigTrial { #message-configtrial }

A config on trial. The node rolls it back by itself at the deadline unless ConfirmConfig confirms
it first.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The version of the config on trial, in the form of StatusResponse.config_version. |
| `previous_version` | string | The version of the config the node ran before, which the rollback delivers again. |
| `deadline` | google.protobuf.Timestamp | When the node rolls the config back, unless it is confirmed first. |
| `error` | string | Why the last attempt to roll the config back failed; empty if none failed. The node tries again every minute. The attempt is either the rollback at the deadline or a delivery of previous_version while the node already runs it. Such a delivery finishes a rollback, or a trial whose delivery failed before it wrote the config. error is also set when the node could not read the trial's config slot at the deadline. While error is set, ConfirmConfig still confirms the config and stops the retries, unless rollback_changed is set. |
| `ignore_units` | list of string | The units from ApplyConfigRequest.ignore_units, which the trial's health check skips in addition to those the image ignores. |
| `rollback_changed` | bool | Whether an attempt to roll the config back failed after it changed the node, for example because the rollback at the deadline wrote the config and then a restart failed. A failed delivery of previous_version that finishes a rollback sets it too. ConfirmConfig then refuses. The node keeps trying to finish the rollback every minute, and RollbackConfig to previous_version finishes it at once. |

### Diagnostic { #message-diagnostic }

A diagnostic the image declares.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The name to pass to RunDiagnostic, such as "route-get". |
| `description` | string | One sentence on what the diagnostic shows. |
| `parameters` | list of DiagnosticParameter | Its parameters. Required ones come first, then the others, each group in the order the command uses them. |
| `role` | string | Least role that may run it: reader, operator or admin. |
| `timeout` | string | How long it may run before systemd stops it, such as "10s". |

Field types: [DiagnosticParameter](#message-diagnosticparameter).

### DiagnosticExit { #message-diagnosticexit }

How a diagnostic's command ended.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `code` | int32 | Its exit status, while stopped is empty. |
| `stopped` | string | Why the command was stopped; empty if it exited by itself. It is "timeout" if it ran longer than the diagnostic's timeout, and "output-limit" if it printed more than 1 MiB, of which the stream holds the first 1 MiB. Otherwise it is systemd's result for the unit, such as "signal". |

### DiagnosticParameter { #message-diagnosticparameter }

A parameter of a diagnostic.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The parameter's name, used as the key in RunDiagnostic's arguments. |
| `type` | string | The type of its value: address, prefix, hostname, interface, int, enum or pattern. |
| `description` | string | One sentence on the value. |
| `optional` | bool | Whether a call may leave it out. |
| `default_value` | string | The value used when a call leaves the parameter out. If it is empty, the command's arguments that use the parameter are dropped. |
| `min` | int64 or unset | Least value of an int parameter, when it has one. |
| `max` | int64 or unset | Greatest value of an int parameter, when it has one. |
| `values` | list of string | The values of an enum parameter. |
| `regex` | string | The RE2 regular expression that the whole value of a pattern parameter must match. |

### Disk { #message-disk }

A disk of the node, as sysfs and the udev database describe it.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | Kernel name, such as nvme0n1. |
| `device` | string | Device node, such as /dev/nvme0n1. |
| `model` | string | Model, from udev's ID_MODEL with underscores replaced by spaces, or else from sysfs. |
| `size` | uint64 | Size in bytes. |
| `serial` | string | Serial number, from udev's ID_SERIAL_SHORT, or else ID_SERIAL. |
| `wwn` | string | World Wide Name, from udev's ID_WWN; empty for a disk without one. |
| `type` | string | Kind of disk: nvme, ssd or hdd. |
| `path` | string | Path of the disk's connection, from udev's ID_PATH. |
| `partitions` | list of Partition | The disk's partitions, by number. |
| `usage` | string | How chalkos uses the disk: "boot" for the boot disk, "disk &lt;name>" for a pinned disk of the node's storage, empty when chalkos does not use it. |

Field types: [Partition](#message-partition).

### DiskReference { #message-diskreference }

A disk by /dev path, or by a selector whose set fields must all match.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `path` | string | Path of the disk below /dev, such as /dev/disk/by-id/…; set without the selector fields. |
| `model` | string | Glob that the disk's model must match, such as "Samsung SSD 870*". |
| `serial` | string | The disk's serial number. |
| `wwn` | string | The disk's World Wide Name. |
| `size` | string | Comparison that the disk's size must meet, such as ">= 1T". Without an operator the size must be equal. |
| `type` | string | Kind of disk: nvme, ssd or hdd. |

### DiskStatus { #message-diskstatus }

A disk of the node's storage, as the boot's storage setup left it.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The disk's name in the node's storage: system for the system disk, or the name of the Volume that has the disk to itself. |
| `device` | string | Device node the disk was found at, such as /dev/nvme0n1; empty when it was not found. |
| `error` | string | Why the disk's volumes could not be created or opened at boot; empty when they were. |

### Fence { #message-fence }

The newest fencing token a node accepted. Calls that change the node with an older one are
refused.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `cluster` | string | The cluster the token's executor runs, such as "lab". It is only used in messages: generations order tokens, so a newer token of another cluster replaces it. |
| `generation` | uint64 | The token's generation; higher is newer. |
| `accepted` | google.protobuf.Timestamp | When the node first accepted the token. |
| `executor` | string | Who sent it, from the chalkos-executor header, such as "chalkctl/alice@x1#3f9a". A call with the same generation passes only from this executor. |

### ImageChunk { #message-imagechunk }

A piece of an image's parts. The parts follow the header back to back, in the header's order.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `data` | bytes | The next bytes of the parts. A chunk may end inside a part or span two. chalkctl sends 1 MiB per chunk. |

### ImageContract { #message-imagecontract }

The contract of the image an installer writes, from the image's directory.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `system_definitions` | map of string | The image's repart definitions of the system region (ESP, slots A and B, STATE), by file name. The installer lays out the target disk with them. Each image chooses its partition sizes, so the installer's own definitions may not fit. |
| `schemas` | map of bytes | The image's schemas by file name, from schemas/ in the image's directory. The installer translates the config with them to lay out the target disk. |
| `flavor_facts` | bytes | The flavor's facts, from the image's flavor-facts.json; empty for a flavor without facts. |
| `orchestration` | bytes | The image's orchestration.json; empty without a descriptor. |
| `hooks` | bytes | The image's hooks.json; empty without hooks. |
| `secrets` | bytes or unset | The image's secrets.json, as in ContractResponse.secrets. |

### ImageHeader { #message-imageheader }

An image as install and upgrade send it. Unless the request's source says where to pull the image
from, its parts follow the header as chunks in this order: the store data, the hash tree, the UKI
and, if the header names one, the boot loader.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `image_id` | string | The image's ID, from its os-release. |
| `root_hash` | bytes | The verity root hash of the image's store. |
| `store` | ImagePart | The store data, which the root hash covers. |
| `hash_tree` | ImagePart | The store's verity hash tree. |
| `uki` | ImagePart | The signed UKI that boots the image. |
| `boot_loader` | ImagePart | The signed systemd-boot, which firmware starts from the ESP's removable-media path. |
| `architecture` | string | The architecture the image runs on, in the spelling of systemd and os-release: x86-64 or arm64. A node refuses an image for another architecture. |
| `platform` | string | The platform the image is built for, from its os-release, such as metal or kvm. A node refuses an upgrade to an image for another platform. The installer translates the config for this platform. |
| `revision` | string | The git revision the image was built from, from metadata.json in its directory; empty when the build named none. The node records it only to show it beside the image's root hash. It is never compared. |
| `tag` | string | The git tag the image was built from, from metadata.json in its directory; empty when the build named none. The node records it only for display, like revision. |

Field types: [ImagePart](#message-imagepart).

### ImagePart { #message-imagepart }

The size and SHA-256 of a part of an image.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `size` | uint64 | Size in bytes. |
| `sha256` | bytes | SHA-256 of the part's bytes. |

### ImageSource { #message-imagesource }

Where a node takes an image's parts from if they do not follow the header as chunks.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `oci` | RegistryImage, oneof source | A chalkos image in an OCI registry, which the node pulls. |

Field types: [RegistryImage](#message-registryimage).

### InPlace { #message-inplace }

The target of an install in place: the boot disk the node's own image runs from.

No fields.

### InstallHeader { #message-installheader }

What an install delivers: the node's credentials and config, the target and the image.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `node_certificate` | bytes | PEM certificate chalkd serves once the node is installed. |
| `node_key` | bytes | PEM key of node_certificate. |
| `trust` | TrustBundle | What the node trusts: its cluster's CAs, the cluster and its node issuers. node_certificate must be issued by one of the node issuers and verify against the cluster CAs. |
| `fallback_secret` | string | Recovery key or password enrolled as the second keyslot of every encrypted volume; empty when the node's fallback is none. |
| `in_place` | InPlace, oneof target | Installs a node in maintenance mode onto its own boot disk, which already runs an image. The node installs the image it runs. With an image source it instead pulls that image into its inactive slot, as an upgrade does, and boots it once the node is installed. |
| `disk` | DiskReference, oneof target | Target disk, which the installer lays out and writes the streamed or pulled image to. |
| `image` | ImageHeader | The image the install writes. From the installer it must name the boot loader, which goes to the target's ESP. In place it comes from the image source and names no boot loader, because the node keeps its own boot loader and the disk layout of the image it booted from. |
| `wipe_disk` | bool | Whether the installer may replace what the target disk holds, including an installed node. |
| `config` | string | The node's config: YAML documents separated by ---. Required. The image the node will boot checks them as a set, fills in their defaults and translates them into what the node applies at boot. STATE keeps the result with the documents. In place without a source, the running image does this. For a pulled image, that image's own checker does it once its store is in the inactive slot. From the installer, the image's own checker does it once its store is on the target disk. |
| `contract` | ImageContract, oneof origin | The contract of an image whose parts follow the header as chunks. Only for the installer: in place, chalkd checks the config against the running image or the pulled one. |
| `source` | ImageSource, oneof origin | An image in a registry, by digest. The node pulls it with the credentials that config's Registry document sets for that host. The image's contract is in its contract layer, and nothing follows the header in the request. In place, if the node already runs the image, it is installed as without a source. |

Field types: [TrustBundle](#message-trustbundle), [InPlace](#message-inplace), [DiskReference](#message-diskreference), [ImageHeader](#message-imageheader), [ImageContract](#message-imagecontract), [ImageSource](#message-imagesource).

### MaintenanceGate { #message-maintenancegate }

Whom a node in maintenance mode accepts.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `kind` | GateKind | ANY, or BOOTSTRAP when the image carries a Bootstrap CA. |
| `bootstrap_cas` | list of BootstrapCA | With BOOTSTRAP: the image's Bootstrap CAs. The node accepts only client certificates they issued. |

Field types: [GateKind](#enum-gatekind), [BootstrapCA](#message-bootstrapca).

### Material { #message-material }

One material, or a leaf issued for the node.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The material's name, as the image declares it, such as "ca", "client" or "nodeIssuer". |
| `type` | string | The material's type: x509-ca, signing-key, named-symmetric-key, random or leaf. |
| `current` | bytes | The current value; empty for a leaf. For an x509-ca it is the PEM certificate, followed by the PEM key when it is shared with its key. For a signing-key it is the PEM private key, or the PEM public key when it is shared as trust. For a named-symmetric-key it is the key bytes, and for random the value. |
| `accepted` | list of bytes | The values still accepted besides current while the material rotates. These are PEM certificates for an x509-ca, PEM public keys for a signing-key, the JSON {"name": …, "key": …} for a named-symmetric-key, or random values. |
| `leaf` | bytes | A leaf's PEM certificate followed by its PEM key. |
| `current_name` | string | A named-symmetric-key's name. |
| `cross_signed` | bytes | For an x509-ca, the new CA cross-signed by the old one, PEM, while a rotation of the material records one; empty otherwise. When it is served after the holder's chain, a client that trusts only the old CA can verify a certificate of the new one. |

### MaterialDigest { #message-materialdigest }

A material a node holds, without its secret bytes.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The material's name. |
| `digest` | string | "sha256:" and the hash of the material's deterministic protobuf encoding, as delivered. |
| `type` | string | The material's type: x509-ca, signing-key, named-symmetric-key, random or leaf. |
| `key` | bool or unset | Whether the node holds the private key of an x509-ca, a signing-key or a leaf. Unset for the other types, where the value itself is the secret. |
| `not_before` | google.protobuf.Timestamp | The validity of an x509-ca's current certificate and of a leaf; unset for the other types. |
| `not_after` | google.protobuf.Timestamp |  |
| `key_name` | string | A named-symmetric-key's current name. |
| `accepted` | uint32 | How many values the node accepts besides the current one. It is above zero only while the material rotates. |

### Materials { #message-materials }

The managed materials a node of a cluster receives, according to the shares its image declares.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `cluster` | string | The cluster the materials belong to. |
| `store_version` | uint64 | The store version of the secrets file the materials came from. The node reports it. |
| `materials` | list of Material | The materials, in name order. |

Field types: [Material](#message-material).

### MaterialsStatus { #message-materialsstatus }

The materials a node holds, without their secret bytes: the cluster, the store version they came
from, and what each material is.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `cluster` | string | The cluster the materials belong to. |
| `store_version` | uint64 | The store version of the secrets file the materials came from. It serves as their generation. |
| `materials` | list of MaterialDigest | Each material, in name order. |
| `pending_units` | list of string | The units that were granted materials but do not run with their current files, in name order. A unit is listed if it started before its files last changed, if it failed, or if its files differ from what the held materials give it or were not copied completely. An inactive unit with its current files is not listed. A delivery of materials restarts the listed units. |

Field types: [MaterialDigest](#message-materialdigest).

### ModulePolicyStatus { #message-modulepolicystatus }

The module policy's state.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `state` | ModulePolicyState |  |
| `detail` | string | Why the policy is not enforced, failed or was tampered with; empty otherwise. |
| `version` | string | The policy_version the kernel took; empty when it took none. |

Field types: [ModulePolicyState](#enum-modulepolicystate).

### OutputStatus { #message-outputstatus }

The state of one output of the running image.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The output's name, from the image's declaration. |
| `hash` | string | The lower-case hex SHA-256 of the names and contents of the files the node serves. Empty while it serves none, for example after a render that failed at boot. |
| `error` | string | Why the output's last render or check failed, at a delivery or at boot; empty once one passed. What the program wrote to standard error is only in the node's journal. |

### Partition { #message-partition }

A partition of a disk, as sysfs and the udev database describe it.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `device` | string | Device node, such as /dev/nvme0n1p3. |
| `number` | uint32 | Partition number. |
| `size` | uint64 | Size in bytes. |
| `type` | string | GPT partition type UUID, in lower case. |
| `label` | string | GPT partition name. |
| `uuid` | string | GPT partition UUID, in lower case. |
| `content` | string | File system or other content blkid found, such as ext4 or crypto_LUKS. |

### PendingConfig { #message-pendingconfig }

Config a node holds for its next upgrade. It is unchecked until that upgrade checks it against
the image it installs.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The config's version, in the form of StatusResponse.config_version. |
| `since` | google.protobuf.Timestamp | When the node stored it; unset for a dry run, which stores nothing. |

### PendingOutcome { #message-pendingoutcome }

What an upgrade did with the node's pending config.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The pending config's version. |
| `fate` | PendingFate | Whether the image took the pending config, the upgrade's config replaced it, or the node keeps it. |

Field types: [PendingFate](#enum-pendingfate).

### Plan { #message-plan }

What a delivery would do, as a dry run plans it before anything changes.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The version of the config the delivery would run, in the form of StatusResponse.config_version; empty for a request without config. |
| `replaces` | string | The version of the config the delivery would replace; empty for a request without config or a node without one. |
| `outputs` | list of string | Names of the image's outputs that would change, sorted. An output changes when its rendered files change, or a Secret its documents reference. |
| `effects` | list of PlannedEffect | The effects the delivery would take, by name. Some effects have a rule that compares the node's facts before and after the delivery. Those are planned with the current facts, because the delivery has not changed them yet. |
| `units` | list of PlannedUnit | One entry per unit, combining the actions of all due effects in its batch. |

Field types: [PlannedEffect](#message-plannedeffect), [PlannedUnit](#message-plannedunit).

### PlannedEffect { #message-plannedeffect }

An effect a delivery would take.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | Name of the effect, from the image's declaration. |
| `fired_by` | list of string | What fires it: "output &lt;name>", "kind &lt;name>" or "rule". |
| `actions` | list of string | Per-effect descriptions for older clients. See Plan.units for effective unit actions. |
| `batch` | uint32 | Execution batch, starting at one. Zero for nodes without structured previews. |
| `after` | list of string | Effective prerequisites, by the first effect of each prerequisite group. |
| `shared_with` | list of string | Other effects grouped with this one because they share actions. |
| `readiness` | string | Readiness check description and timeout, empty and zero without a check. |
| `timeout_seconds` | uint32 |  |
| `executable` | string | Program this effect invokes, without arguments. Empty without a command. |

### PlannedUnit { #message-plannedunit }

How the node would act on a unit if its prerequisites pass. The node checks the unit's state at
execution time. A failed unit is reset and restarted.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The systemd unit name. |
| `active_action` | string | Action on a running unit, "reload" or "restart". Restart takes precedence. |
| `start_if_inactive` | bool | Whether an inactive unit would be started. |
| `effects` | list of string | All effects requesting an action on this unit, in the same batch. |

### ReasonDetail { #message-reasondetail }

Why the node refused a request, for cases where the error code does not tell a client enough.
chalkd attaches it to the error. Clients match on domain and reason, never on the message. The
node's own reasons:

  - chalkos.dev/TRIAL_RECORD_UNREADABLE: the record of the config's trial cannot be read. The
    node refuses other changes until RollbackConfig restores the previous config, which removes
    the record. The code is FAILED_PRECONDITION.
  - chalkos.dev/CONFIG_REFUSED: the image refused the config itself. The request fails the same
    way until the config or the image changes. Either the image's schemas or translation do not
    accept the set, or its change rules are not met, or one of its validators or outputs refuses
    the documents. The code is INVALID_ARGUMENT if the schemas or translation refuse the set, and
    FAILED_PRECONDITION otherwise.
  - chalkos.dev/INSTALLED_AND_REBOOTS: the node accepted an install and reboots into it. Until
    the node answers from the installed image, Install and EnrollSecureBoot are refused with this
    reason. The code is FAILED_PRECONDITION.
  - chalkos.dev/STALE_FENCE: the call's chalkos-fence header names an older token than the node
    accepted, or the same token from another executor or without a chalkos-executor header.
    Metadata: fence (the call's token), accepted (the node's) and acceptedAt (RFC 3339). The code
    is FAILED_PRECONDITION.
  - chalkos.dev/FENCE_REQUIRED: the call changes the node and carries no chalkos-fence header
    while the node holds a token. Metadata: accepted and acceptedAt. The code is
    FAILED_PRECONDITION.
  - chalkos.dev/HOOK_FAILED: a hook failed without giving a valid answer. Its program exited
    non-zero, timed out, printed more than 1 MiB or no response, or its answer does not match its
    schema. Metadata: hook and callId. The code is INTERNAL.
  - chalkos.dev/HOOK_ARGS: the call itself is wrong. The hook is not in the image's hook table,
    the call ID is not 8 to 32 lower-case hex digits, or the arguments do not match the hook's
    schema. For a write hook, the run or step is missing, too long or not a valid name, or the
    step holds the result of another hook. Metadata: hook. The code is INVALID_ARGUMENT.
  - chalkos.dev/NOT_AN_ISSUER: the node holds no node issuer its trust issues with, so it cannot
    sign node certificates. The code is FAILED_PRECONDITION.
  - chalkos.dev/BAD_CERTIFICATE_REQUEST: a certificate request does not parse, is not signed
    with its key, or is for a key other than ECDSA P-256. The code is INVALID_ARGUMENT.
  - chalkos.dev/NOT_ISSUABLE: the node's trust issues no certificate for the name, because it is
    retired or its revocation cutoff is in the future. The code is PERMISSION_DENIED.
  - chalkos.dev/UNSUPPORTED_ON_PLATFORM: the node's platform cannot do what the call asks. For
    example, the container platform cannot install, upgrade or reboot, which need a disk,
    firmware or a reboot of the node's own. The code is FAILED_PRECONDITION.
  - chalkos.dev/DELIVERY_BUSY: the image's delivery check answered that the node cannot take
    the delivery yet; nothing changed. Metadata: hook and retryAfter, a Go duration after which
    to deliver again. The code is ABORTED.
  - storage.chalkos.dev/NO_FALLBACK_SECRET: a new TPM2-encrypted volume needs the fallback
    secret, and the request sent none.

Some refusals carry the metadata configRefused "true": every refusal by an image's own checks,
and by chalkd's own check that a new encrypted volume has the fallback secret. Their reason is
CONFIG_REFUSED or the one the failed change rule names, such as
storage.chalkos.dev/NO_FALLBACK_SECRET.

There is no reason when a rule cannot be evaluated, a fact cannot be loaded, or a program fails
without saying what it refuses.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `domain` | string | chalkos.dev for the node's own reasons, a flavor's API group for the flavor's reasons, and a kind's API group for the reasons of its change rules. |
| `reason` | string | UPPER_SNAKE_CASE, unique within the domain, such as TRIAL_RECORD_UNREADABLE. |
| `metadata` | map of string | Facts a client may print or act on, such as configRefused. Keys are camelCase. |

### RegistryImage { #message-registryimage }

A chalkos image in an OCI registry.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `reference` | string | The image's repository and manifest digest, repository@sha256:…, which chalkctl resolved from the reference in the cluster files. The node pulls that manifest and checks it against the header. The manifest's config must be the image the header describes. Its store, hash-tree and UKI layers, and for an install its boot-loader layer, must have the header's sizes and SHA-256 sums. The node tries each endpoint of the Mirror for the reference's host, then the host itself. It authenticates to each with the Registry document for that endpoint's own host, or pulls anonymously if there is none. The Mirror and Registry documents come from the config the request delivers. An upgrade that delivers no config uses the running config's. |

### SectionError { #message-sectionerror }

A section of the status the node could not read.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `section` | string | The section's name, such as "storage" or "failed units". |
| `message` | string | Why the node could not read it. |

### SecureBootDriver { #message-securebootdriver }

A UEFI driver the firmware measured into PCR 2.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `sha256` | bytes | The SHA-256 Authenticode digest of the driver's image. |
| `device_path` | string | Where the firmware found the image, as a UEFI device path such as PciRoot(0x0)/Pci(0x3,0x0)/Offset(0x10a00,0x2f9ff). For a path with other kinds of nodes, this is only the path's size. |

### SignedList { #message-signedlist }

A list and a cluster CA's signature over its bytes.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | uint64 | The list's version, which every change raises. The list's JSON contains it too. |
| `list` | bytes | The list's JSON: {"version", "entries": [{"name", "issuedBefore", "reason"}]} or {"version", "names": [...]}. |
| `signature` | bytes | ECDSA with SHA-256 over list, ASN.1 DER, by a cluster CA's key. |

### StagedSlot { #message-stagedslot }

The config slot of the image staged in the inactive slot, as written by a delivery of config to
the running image.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `version` | string | The version of the config the slot holds once written, in the form of StatusResponse.staged_config_version. |
| `replaces` | string | The version of the config the slot held before; empty when it held none. |

### StorageChange { #message-storagechange }

A change a delivery made to the node's storage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `volume` | string | Name of the volume that changed. |
| `reason` | string | What changed, such as "new volume", "new volume on new disk &lt;disk>", "larger: 200G instead of 100G" or "mounted at /data instead of null". |

### TimeStatus { #message-timestatus }

How the node keeps its clock, from chrony.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `synchronised` | bool | Whether chrony synchronises the clock with a server. |
| `source` | string | The server the clock follows. |
| `offset_seconds` | double | How far the clock is from the server's time, in seconds; positive when it is ahead. |
| `error` | string | Why chrony's state could not be read; empty when it was. |
| `host_clock` | bool | Whether the node uses its host's clock and does not set it, as on the container platform. chrony's state is then not read, and the other fields are unset. |

### TrustBundle { #message-trustbundle }

What a node trusts and refuses: its cluster's CAs, the cluster, its node issuers, and the
cluster's lists. chalkd accepts a node as a peer only if a node issuer issued its certificate.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `cluster_ca` | bytes | PEM. The cluster CA that issues comes first, then those still accepted during its rotation. |
| `cluster` | string | The cluster the node belongs to; every cluster CA and node issuer names it. |
| `node_issuer` | bytes | PEM. The current node issuer comes first, then those still accepted during its rotation. |
| `generation` | uint64 | The cluster's trust generation. It rises with every rotation phase of the cluster CA or the node issuer and with every list update. Installers compare it with what nodes hold to refuse a stale secrets file. |
| `revocations` | SignedList | The revocation list: certificates refused by name and issuance time. It is signed by a cluster CA in cluster_ca. A node keeps the highest version it has seen. |
| `retired` | SignedList | The retired names, which are refused for good and never issued again. The list is signed and kept like revocations. |
| `cross_signed` | bytes | PEM, set during a rotation of the cluster CA until it finishes: the new cluster CA from cluster_ca, cross-signed by the old one. chalkd serves it after its certificate's chain, so that a client that trusts only the old cluster CA can still verify the node. |

Field types: [SignedList](#message-signedlist).

### TrustState { #message-truststate }

What a node currently trusts and refuses.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `cluster` | string | The cluster the node belongs to. |
| `generation` | uint64 | The highest trust generation the node has been given. |
| `revocations_version` | uint64 | The version of the revocation list the node holds. |
| `retired_version` | uint64 | The version of the retired names the node holds. |
| `node_issuer_fingerprint` | string | SHA-256 of the DER of the cluster's current node issuer, in lower-case hex. |

### TrustStatus { #message-truststatus }

What the node trusts of one kind, and what it issues with.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | What is trusted: "cluster CA" on every node and "node issuer" on a node of a cluster. A flavor adds what it trusts, such as a CA its images declare. |
| `fingerprints` | list of string | The SHA-256 fingerprints of what is trusted, in lower-case hex. Certificates and public keys are hashed in DER. Encryption keys are hashed in their own way, separate from both. The one that issues or signs comes first. |
| `issuing` | string | The fingerprint of the value the node issues, signs or encrypts with; empty if it does none of these. |

### UpgradeHeader { #message-upgradeheader }

What an upgrade delivers: the image and, optionally, the node's config for it.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `image` | ImageHeader | The image to install. The node refuses an image with another ID or platform than its own. It also refuses an image that names a boot loader, because an upgrade does not change the boot loader. |
| `reboot` | bool | Whether the node reboots into the image once it is installed. |
| `config` | string | The node's config for the image, in the form of ApplyConfigRequest.config. Only the admin role may set it. The node checks it against the image's schemas and change rules as ApplyConfig does, and keeps it in the image's config slot. Storage changes the rules accept, such as a new volume, are made at once. Those they refuse, such as a change that needs a reset or a reinstall, refuse the upgrade. If empty, the image gets the node's pending config, which ApplyConfigRequest.staged stores. Without one it gets the running image's config. Either is checked against the image the same way. The node drops its pending config, used or not, once the image is staged and, unless stage_only is set, activated. An upgrade that fails keeps it. |
| `fallback_secret` | string | Recovery key or password enrolled on the encrypted volumes the config adds, like ApplyConfigRequest.fallback_secret. Required when it adds one and the node's fallback is not none. Only the admin role may set it. |
| `source` | ImageSource | Where the node takes the image's parts from. If absent, they follow the header as chunks. For an image in a registry, the node pulls them and nothing follows the header in the request. |
| `stage_only` | bool | Whether the node stops once the image is staged. Its store is then written, its own checker has accepted its config, which is in its config slot, and its UKI is on the ESP under a name the boot loader does not boot. ActivateImage makes it boot next. If the image is already set to boot next, that does not change. Cannot be combined with reboot. |

Field types: [ImageHeader](#message-imageheader), [ImageSource](#message-imagesource).

### VolumeStatus { #message-volumestatus }

A volume of the node's storage.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string | The volume's name: var for VAR, or the name of its Volume document. |
| `disk` | string | Name of the disk the volume is on, from DiskStatus.name. |
| `mount_point` | string | Where the config mounts the volume; empty if the config does not mount it. |
| `present` | bool | Whether the volume's partition exists. |
| `mounted` | bool | Whether the volume is mounted at its mount point. |
| `encryption` | string | How the volume is encrypted: tpm2, or none. |
| `size_bytes` | uint64 | The size of the volume's file system in bytes, while it is mounted; zero otherwise. |
| `used_bytes` | uint64 | The bytes the volume's file system uses, while it is mounted; zero otherwise. |

## Enums { #enums }

### ActivationState { #enum-activationstate }

The state of a live config activation.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `ACTIVATION_STATE_UNSPECIFIED` | 0 | Not reported. |
| `ACTIVATION_STATE_UNKNOWN` | 1 | The node could not read its activation record. |
| `ACTIVATION_STATE_UNRECORDED` | 2 | No activation is recorded for the config the running image's slot stores. |
| `ACTIVATION_STATE_IN_PROGRESS` | 3 | chalkd is activating the target version now. |
| `ACTIVATION_STATE_INTERRUPTED` | 4 | The activation stopped part way, for example because chalkd or the node stopped during it. |
| `ACTIVATION_STATE_FAILED` | 5 | The activation failed at its failed step. |
| `ACTIVATION_STATE_COMPLETE` | 6 | The target version is activated. |

### GateKind { #enum-gatekind }

Whom a node in maintenance mode accepts.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `GATE_KIND_UNSPECIFIED` | 0 | No gate; a node in normal mode reports none. |
| `GATE_KIND_ANY` | 1 | Any client, as an admin: the image carries no Bootstrap CA. |
| `GATE_KIND_BOOTSTRAP` | 2 | Clients with a certificate of one of the image's Bootstrap CAs. |

### Mode { #enum-mode }

The mode chalkd serves the node in.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `MODE_UNSPECIFIED` | 0 | No mode; chalkd never reports it. |
| `MODE_MAINTENANCE` | 1 | The node is not installed: chalkd serves a self-signed certificate. |
| `MODE_NORMAL` | 2 | The node is installed: chalkd serves its node certificate and requires client certificates. |

### ModulePolicyState { #enum-modulepolicystate }

The state of the image's module policy. This is the IPE policy that lets the kernel load modules
only from the image's verity store and its initrd.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `MODULE_POLICY_STATE_UNSPECIFIED` | 0 | No state; chalkd never reports it. |
| `MODULE_POLICY_STATE_ENFORCED` | 1 | The image's policy is active and enforced, and was during the whole boot. |
| `MODULE_POLICY_STATE_NOT_ENFORCED` | 2 | Secure Boot is off and the kernel did not take the policy, so any module loads. |
| `MODULE_POLICY_STATE_FAILED` | 3 | Secure Boot is on, but the policy did not load; detail says why. |
| `MODULE_POLICY_STATE_TAMPERED` | 4 | The policy loaded, but enforcement was switched off or another policy activated since. |
| `MODULE_POLICY_STATE_OFF` | 5 | The image leaves the module policy out. |
| `MODULE_POLICY_STATE_NOT_APPLICABLE` | 6 | The node runs on its container host's kernel, so the modules and the module policy are the host's. This is the case on the container platform. |

### PendingFate { #enum-pendingfate }

The fate of a pending config in an upgrade.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `PENDING_FATE_UNSPECIFIED` | 0 | No fate; chalkd never reports it. |
| `PENDING_FATE_TAKEN` | 1 | The image checked the pending config and boots next with it. The node dropped it. |
| `PENDING_FATE_REPLACED` | 2 | The image boots next with the config the upgrade carried. The node dropped the pending config. |
| `PENDING_FATE_KEPT` | 3 | The node keeps the pending config for a later upgrade, for one of two reasons. Either the upgrade wrote no config slot, because the node already runs the image or because the image is the known-good one a rollback staged with the config it last ran. Or the node failed to remove the pending config, which its journal records. |

### SecureBoot { #enum-secureboot }

The state of Secure Boot, from the firmware's EFI variables SecureBoot and SetupMode.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `SECURE_BOOT_UNSPECIFIED` | 0 | No state; chalkd never reports it. |
| `SECURE_BOOT_DISABLED` | 1 | Secure Boot is off, or its EFI variables cannot be read. |
| `SECURE_BOOT_ENABLED` | 2 | Secure Boot is on: the firmware starts only binaries that db allows. |
| `SECURE_BOOT_SETUP_MODE` | 3 | The firmware accepts new Secure Boot keys without authentication. |

### SlotState { #enum-slotstate }

The state of the image in the node's inactive slot.

| Name | Number | Description |
| ---- | ------ | ----------- |
| `SLOT_STATE_UNSPECIFIED` | 0 | No image is staged. |
| `SLOT_STATE_STAGED` | 1 | The image's store is written, and its own checker accepted its config, which is in its config slot on STATE. Its UKI is on the ESP under a name the boot loader does not boot, so a reboot boots the running image again. ActivateImage makes the staged image boot next. |
| `SLOT_STATE_ACTIVE` | 2 | The image boots next: its UKI has its boot entry's name. The entry is counted after an upgrade, and uncounted after a rollback from a boot that was not found healthy. |

The definition is `api/chalkos/hook/v1/hook.proto`, package `chalkos.hook.v1`.

## HookService { #hookservice }

HookService runs the hooks of the image's flavor, both the Go hooks built into chalkd's flavor
plugin and the hook programs the image ships. chalkctl and the chalkos controller use it to drive
flavor behaviour, so neither links flavor code. NodeService.Contract lists the hooks.

### Run { #hook-method-run }

Run runs one hook once. A long hook answers RESULT_RETRY with a delay until it is done.

A write hook needs the chalkos-fence header, and an older token is refused with
chalkos.dev/STALE_FENCE. chalkd keeps the final result of a write hook (RESULT_OK or
RESULT_DENIED) per (run, step) for 7 days. It answers a repeated call with that result and
replayed set, without running the hook.

A write hook runs under the node's change lock. While a delivery or another change of the node
holds the lock, chalkd itself answers RESULT_RETRY and records nothing.

The caller needs the role the hook declares, operator by default. Available in normal mode to
readers. The console may call it.

Request: RunRequest. Response: RunResponse.

#### RunRequest { #hook-message-runrequest }

A call of one hook.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `hook` | string | The hook's name in the image's hooks.json, such as "settle". |
| `cluster` | string | The cluster the call belongs to. |
| `run` | string | The run the call belongs to. The result cache is keyed by run and step. |
| `step` | string | The call's name within the run, including the node it is about: "upgrade/n3/beforeReboot/settle". |
| `target` | string | The node the hook is about; empty for a cluster-wide hook such as a health check. |
| `args` | google.protobuf.Struct | The hook's arguments. chalkd checks them against the hook's argument schema before the hook runs. |
| `attempt` | uint32 | How often the caller asked for this step before, counting from 1. |
| `staged` | bool | Run the hook from the image staged in the inactive slot, as plan hooks do. |
| `call_id` | string | The call's ID in the journal, 8 to 32 lower-case hex digits. A caller that follows the hook's log lines chooses it; if empty, chalkd chooses one. |

#### RunResponse { #hook-message-runresponse }

What a hook answered.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `result` | RunResponse.Result |  |
| `retry_after` | google.protobuf.Duration |  |
| `message` | string | Shown to the operator and recorded in the trail as the hook wrote it. |
| `facts` | google.protobuf.Struct | Output for a later step to read. chalkd checks it against the hook's facts schema. |
| `reason` | chalkos.node.v1.ReasonDetail | Why the hook answered RESULT_DENIED. The hook's schema lists the reasons it may give. |
| `replayed` | bool | Whether this is the result chalkd recorded for (run, step) earlier. |
| `log_tail` | list of string | For RESULT_DENIED, the last lines of the hook's log as the hook wrote them, each cut at 4 KiB. When a call fails, its error ends with these lines. |
| `call_id` | string | The call's ID in the journal. Every line the hook logged carries it as CHALKOS_CALL_ID. |

Field types: [RunResponse.Result](#hook-enum-runresponseresult).

## Messages of chalkos.hook.v1 { #hook-messages }

These messages are held by fields of other messages.

### Description { #hook-message-description }

The interface of a set of hooks, generated from their own code. A program answers METHOD_DESCRIBE
with it, and `chalkd hooks describe` prints it for chalkd's built-in hooks.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `api_versions` | list of string |  |
| `hooks` | list of HookSchema |  |

Field types: [HookSchema](#hook-message-hookschema).

### HookSchema { #hook-message-hookschema }

One hook's interface.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `name` | string |  |
| `effect` | HookSchema.Effect |  |
| `args` | google.protobuf.Struct | JSON Schema of the arguments. |
| `facts` | google.protobuf.Struct | JSON Schema of the facts. |
| `timeout` | google.protobuf.Duration | How long one call may run. If the caller's deadline is earlier, that applies instead. |
| `reasons` | list of string | Reasons the hook may give with RESULT_DENIED, as "QUORUM_AT_RISK" or "domain/NAME". |
| `credentials` | list of string | JSON pointers of the arguments of type credential, such as "/args/password" or "/args/users/*/token". A client uses them to hide the values in what it shows. chalkd passes the values to the hook unchanged and does not look for them in what the hook logs or answers. |

Field types: [HookSchema.Effect](#hook-enum-hookschemaeffect).

### Peer { #hook-message-peer }

A verified client of the node API, as chalkd describes it to a hook.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `role` | string | The role its certificate gives: "node", "admin", "operator" or "reader". |
| `common_name` | string | The subject's common name: a node's name for a node peer. |
| `dns_names` | list of string |  |
| `ip_addresses` | list of string |  |
| `cluster` | string | The cluster of a node peer, which is always the node's own; empty for other roles. |
| `fingerprint` | string | The SHA-256 fingerprint of the client's certificate, in lower-case hex. |

### ProgramRequest { #hook-message-programrequest }

What chalkd writes to a hook program's standard input, as JSON.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `api_version` | string | "hook.chalkos.dev/v1". |
| `method` | ProgramRequest.Method |  |
| `call_id` | string | The call's ID, also in $CHALKOS_CALL_ID. |
| `deadline` | google.protobuf.Timestamp | When the call's answer stops being useful. A program that starts later exits 3 without running the hook. If unset, the call has no deadline. |
| `run` | RunRequest | The call, for METHOD_RUN. |
| `self` | string | The node the program runs on. |
| `peer` | Peer | The client whose call runs the hook, as chalkd verified it. Unset for calls from the console and for chalkd's own calls, such as the node health hooks. |

Field types: [ProgramRequest.Method](#hook-enum-programrequestmethod), [RunRequest](#hook-message-runrequest), [Peer](#hook-message-peer).

### ProgramResponse { #hook-message-programresponse }

What a hook program writes to its standard output, as JSON. It writes exactly one response, then
exits 0.

| Field | Type | Description |
| ----- | ---- | ----------- |
| `run` | RunResponse, oneof response |  |
| `description` | Description, oneof response |  |

Field types: [RunResponse](#hook-message-runresponse), [Description](#hook-message-description).

## Enums of chalkos.hook.v1 { #hook-enums }

### HookSchema.Effect { #hook-enum-hookschemaeffect }



| Name | Number | Description |
| ---- | ------ | ----------- |
| `EFFECT_UNSPECIFIED` | 0 |  |
| `EFFECT_READ` | 1 | Only reads: gates, facts, health and plan hooks. Never fenced, never cached. |
| `EFFECT_WRITE` | 2 | May change something: actions. Fenced, and chalkd caches the final result per (run, step). |

### ProgramRequest.Method { #hook-enum-programrequestmethod }



| Name | Number | Description |
| ---- | ------ | ----------- |
| `METHOD_UNSPECIFIED` | 0 |  |
| `METHOD_DESCRIBE` | 1 |  |
| `METHOD_RUN` | 2 |  |

### RunResponse.Result { #hook-enum-runresponseresult }



| Name | Number | Description |
| ---- | ------ | ----------- |
| `RESULT_UNSPECIFIED` | 0 |  |
| `RESULT_OK` | 1 | Done; continue. |
| `RESULT_RETRY` | 2 | Not yet; ask again after retry_after. |
| `RESULT_DENIED` | 3 | Must not proceed; reason says why. |

Sources: `api/chalkos/node/v1/node.proto` and `api/chalkos/hook/v1/hook.proto`, rendered by
protoc-gen-doc with `api/markdown.tmpl`. The modes and roles the methods name are those of the
permissions in `pkg/chalkd/server.go`.
