---
title: "Boot, disks and the chain of trust"
description: "Chapter 3 of the course: how each boot stage checks the next, how the TPM unlocks the disks and what an install adds"
---

# Boot, disks and the chain of trust

Chapter 3 of [the course](../index.md). It takes about 45 minutes: 20 for this page and 25 for
its readings. The homework is optional.

## The problem

A node stands in a rack that other people can reach, and nobody types a password when it boots.
Three things have to hold all the same. Nobody boots other software on the machine. Nobody who
takes a disk reads the node's keys from it. And an operator, who cannot log in, hands a cluster's
secrets to the right machine alone.

chalkos settles each one with a check that an earlier stage makes of a later one. Trust starts
in two places the operator controls, the firmware's db and the secrets file, and reaches the node
API link by link.

## The picture

Five ideas carry the chain:

- The chain starts in the firmware. Its db holds the certificate of the key that signs images.
  With Secure Boot on, the firmware starts only what that key signed: systemd-boot and the UKI.
- One signature covers the whole image. The UKI's command line names the root hash of the store,
  and dm-verity checks every block the node reads from the store against it.
- The TPM ties the disks to that chain. With the encryption mode `tpm2`, the default, it seals
  the keys of STATE and VAR to PCR 7, the measurement of the Secure Boot state. The keys unseal
  on this machine alone, and only under the Secure Boot keys of the install. A partition with
  the mode `none` is not encrypted.
- STATE holds what makes the machine this node: its config, its node key and certificate, the
  certificates of the cluster CAs and the marker `installed`. chalkd reads the marker to pick its
  mode.
- The keys that sign never reach a node. The db key stays where images are signed, and the
  cluster CA's key in the secrets file.

Choose a part to read which key it holds or checks, and what that protects.

<figure class="course-figure" id="fig-keys">
--8<-- "docs/how-it-works/course/figures/boot-chain.svg"
<figcaption>A node's chain of trust, and the two machines that hold the keys a node never gets. A dashed arrow verifies or unlocks.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-keys" markdown>

db key { data-part="db-key" data-lit="t-db firmware" }
:   Signs systemd-boot, every UKI and the image's module policy, in `chalkbuild sign`. It lives
    on the machine that signs and never in `/nix/store`. Whoever holds it decides what the
    machines that trust its certificate boot.
    [Secure Boot limits a node to images the key holder signed](../node/security.md#secure-boot-limits-a-node-to-images-the-key-holder-signed)
    says what that buys.

Firmware { data-part="firmware" data-lit="t-db t-sdboot t-uki f-measure" }
:   Holds no private key. Its db holds the db certificate and its dbx the revoked signatures. It
    refuses a boot binary that no certificate in db signed, and it measures the Secure Boot state
    into PCR 7. The operator enrols the keys once, before the install.

systemd-boot { data-part="sdboot" data-lit="t-sdboot f-start" }
:   The boot loader, on the ESP. The firmware verifies it at every boot. It picks the UKI with the
    highest generation whose tries are not used up, and asks the firmware to start it. An
    upgrade never replaces it.

UKI { data-part="uki" data-lit="t-uki t-store" }
:   One signed file with the kernel, the initrd and the kernel command line. The command line
    carries `usrhash=`, the root hash of the store, so the signature on the UKI covers the store
    too. chalkd checks a new UKI against db and dbx before it writes it, as the firmware will.

Store { data-part="store" data-lit="t-store uki" }
:   The image's software, an erofs file system that is not encrypted, because it holds no secret.
    dm-verity checks each block against the root hash when the node reads it, so a changed block
    fails to read.
    [dm-verity ties every block of the store to the UKI](../node/image.md#dm-verity-ties-every-block-of-the-store-to-the-uki)
    shows the hash tree.

TPM { data-part="tpm" data-lit="f-measure t-unseal luks" }
:   Seals the disk keys and releases them only while PCR 7 holds the value of the install. The
    firmware can extend PCR 7 and nothing can set it. A disk in another machine meets a TPM
    that never held its key.

Disk keys { data-part="luks" data-lit="state var tpm t-unseal" }
:   STATE, VAR and encrypted volumes are LUKS2 volumes. Each one's key is in its own header,
    sealed by the TPM, so no file and no person holds it. PCR 7 does not change with an upgrade,
    so a new image signed with the same db key unlocks them without anyone typing a key.

Recovery key { data-part="recovery" data-lit="t-fallback secrets luks" }
:   The second keyslot of each encrypted volume, for a boot in which the TPM refuses. chalkctl
    derives it from a secret in the secrets file and the node's name, so no file stores it.
    The console asks for it, and `chalkctl recovery-key` prints it.

STATE { data-part="state" data-lit="config node-key ca luks" }
:   A small partition with what makes the machine this node: a config slot for each image, the
    node's credentials, its storage section and the marker `installed`.
    [Files on STATE](../../reference/image-layout.md#files-on-state) lists every file.

Node key { data-part="node-key" data-lit="f-key chalkd state" }
:   The node's identity on the node API: `/state/chalkd/node.pem` holds the node certificate, its
    chain and its key. The encryption of STATE protects it at rest. On a running node it is a
    file that root can read, which is why a node certificate lives one year and can be revoked.

Cluster CAs { data-part="ca" data-lit="t-ca chalkd secrets" }
:   The certificates of the cluster CAs the node trusts, in `/state/chalkd/ca.crt`. chalkd
    accepts a client only when its certificate chains to one of them. The node holds the
    certificates and never the cluster CA's key.

Secrets file { data-part="secrets" data-lit="recovery client" }
:   Holds the cluster CA's key, the node issuer's key and the secret the recovery keys derive
    from, encrypted with age. chalkctl issues a node's first certificate from it at the install.
    Whoever reads it is an admin of every node of the cluster.

chalkctl { data-part="client" data-lit="f-api chalkd" }
:   Calls the node API with a client certificate and its key, from the secrets file or a client
    file. It verifies an installed node by the cluster CA, and a machine in maintenance mode by
    the fingerprint on its console.

chalkd { data-part="chalkd" data-lit="f-key t-ca f-api" }
:   Serves the node API over mutual TLS on port 50000. In normal mode it serves the node
    certificate and accepts clients of the cluster CAs. It holds the node key in memory, and
    it runs as root.

</div>

### A boot, link by link

The same figure, in the order of one boot of an installed node. Before each step, ask what a
change to the next part would meet.

<figure class="course-figure" id="fig-boot">
--8<-- "docs/how-it-works/course/figures/boot-chain.svg"
<figcaption>One boot of an installed node. A part turns green once an earlier stage has verified or unlocked it.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-boot" markdown>

1. The machine powers on, and its firmware runs with Secure Boot on. The firmware measures the
   Secure Boot state into PCR 7: whether it is on, and what PK, KEK, db and dbx hold.
   { data-lit="firmware f-measure tpm" }
2. The firmware checks systemd-boot's signature against db and dbx. It starts the boot loader
   only when a certificate in db signed it, and measures that certificate into PCR 7 too.
   { data-lit="firmware t-sdboot f-measure" data-set="sdboot=trusted" data-text="sdboot-note=verified" }
3. systemd-boot picks the UKI and asks the firmware to start it. The firmware checks the UKI's
   signature the same way. The signature covers the kernel, the initrd and the kernel command
   line.
   { data-lit="sdboot f-start firmware t-uki" data-set="uki=trusted" data-text="uki-note='verified; usrhash='" }
4. The command line's `usrhash=` names the root hash of the store. The initrd finds the
   partitions of the image's slot, here slot A, by UUIDs that derive from the hash. It opens
   them with dm-verity and mounts the store read-only. Every block the node reads from the store
   is now checked.
   { data-lit="uki t-store" data-set="store=active" data-text="store-note='open, read-only'" }
5. `chalkos-state.service` asks the TPM for the key of STATE. PCR 7 holds the value the key was
   sealed to at the install, so the TPM releases it. The unit unlocks STATE, checks its file
   system and mounts it.
   { data-lit="tpm t-unseal luks" data-set="state=trusted" data-text="tpm-note='PCR 7 as at the install' state-note='unlocked and mounted at /state'" }
6. `chalkos-storage.service` reads the storage section from STATE and finds the disks the node
   pinned. It unlocks VAR through the TPM as well and mounts it.
   { data-lit="tpm t-unseal luks state" data-set="var=trusted" data-text="var-note=unlocked" }
7. The system starts from the store. `chalkos-config.service` applies the config slot of the
   booted image before the network starts: the hostname, networkd's units and the files the
   image's services read.
   { data-lit="state" data-set="config=active" data-text="config-note=applied" }
8. chalkd starts. It finds the marker `installed` on STATE, loads the node certificate and its
   key, and serves the node API in normal mode.
   { data-lit="state node-key f-key" data-set="chalkd=active" data-text="chalkd-note='normal mode: STATE holds the marker installed'" }
9. chalkctl connects. It verifies the node's certificate against the cluster CA. chalkd verifies
   the client's certificate against the cluster CAs on STATE, on every request, and takes the
   client's role from it.
   { data-lit="client f-api chalkd ca t-ca" }

</div>

Up to step 4 the node runs only what the firmware verified. Up to step 5 it has read none of its
own secrets. A boot that fails at step 5 stops there: the console asks for the second key, and
the node does not start without STATE.

### From a blank machine to a node

The boot above needs what no image ships: a STATE with a config, keys and the marker. An install
puts them there. The steps follow the install in place of the quick start's lab, in which the
machine boots the node's image from its own disk. A machine that boots the installer receives
the image as well.

<figure class="course-figure" id="fig-install">
--8<-- "docs/how-it-works/course/figures/boot-chain.svg"
<figcaption>The same node before, during and after its install.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-install" markdown>

1. A machine boots the node's image, written to its disk. The image ships the ESP and slot A
   alone. The firmware and the root hash check them as in every boot.
   { data-lit="firmware t-sdboot t-uki f-start t-store" data-set="sdboot=trusted uki=trusted store=active slot-b=absent luks=absent state=absent var=absent config=absent node-key=absent ca=absent chalkd=absent t-unseal=absent t-fallback=absent f-key=absent t-ca=absent f-api=absent" data-text="sdboot-note=verified uki-note='verified; usrhash=' store-note='open, read-only'" }
2. In the initrd, systemd-repart adds slot B and an empty STATE behind the image's partitions.
   STATE is a LUKS2 volume from the start, and its key is sealed to PCR 7. It holds no config,
   no key and no marker.
   { data-lit="tpm" data-set="slot-b=empty luks=none t-unseal=none state=empty" data-text="state-note='empty: no config, no keys, no marker'" }
3. chalkd starts and finds no marker, so it serves in maintenance mode, with a certificate it
   signs itself. It prints the certificate's fingerprint and the machine's addresses on the
   console. It accepts reads, diagnostics, a reboot or shutdown, the enrolment of Secure Boot
   keys and an install, and nothing else.
   { data-set="chalkd=trial" data-text="chalkd-note='maintenance mode: a self-signed certificate, its fingerprint on the console'" }
4. The operator reads the fingerprint off the console and passes it to `chalkctl install` with
   `--fingerprint`. chalkctl compares it with the certificate the machine presents before it
   sends anything. An image with a Bootstrap CA in turn accepts only the clients of that CA.
   { data-lit="client chalkd" data-set="f-api=none" }
5. chalkctl sends what makes the machine this node: its config, a node certificate and key that
   chalkctl issues from the node issuer in the secrets file, the certificates of the cluster CAs
   and the node's recovery key.
   { data-lit="secrets recovery client f-api chalkd" }
6. chalkd opens STATE, or creates it again when the node's `SystemDisk` asks for another
   encryption. It creates VAR and the node's volumes, sealed to the TPM as well, and enrols the
   recovery key as the second keyslot of each.
   { data-lit="tpm t-unseal luks recovery" data-set="t-fallback=none state=written var=written" data-text="state-note='open; the install writes it' var-note=created" }
7. chalkd writes the config slot, the node certificate with its key and the cluster CAs to
   STATE. It writes the marker `installed` last.
   { data-lit="state" data-set="config=written node-key=written ca=written" data-text="state-note='holds the marker installed'" }
8. The node reboots. The boot runs as in the steps above. chalkd finds the marker and serves in
   normal mode: with the node certificate, and for clients of the cluster CAs alone.
   { data-lit="f-api client" data-set="state=trusted var=trusted config=active node-key=none ca=none f-key=none t-ca=none chalkd=active" data-text="state-note='unlocked; holds the marker installed' var-note=unlocked config-note=applied chalkd-note='normal mode: the node certificate, for clients of the cluster CAs'" }

</div>

The marker is written last, so an install that stops leaves a machine in maintenance mode, and
the same command continues it. From step 8 on, the cluster CA vouches for both sides, and the
fingerprint and the Bootstrap CA play no part.

## Read

Read these sections in this order. They take about 25 minutes. Each one comes with something to
look for.

1. [The boot chain checks each part before it starts the next](../node/boot-and-rollback.md#the-boot-chain-checks-each-part-before-it-starts-the-next)
   and the two sections after it, 4 minutes. Look for the unit that applies the config, and for
   what runs before it.
2. [Each stage verifies the next before it runs](../node/trust.md#each-stage-verifies-the-next-before-it-runs),
   3 minutes. Look for the one stage that is checked on every read and not once at boot.
3. [The TPM measures the boot and releases keys to PCR 7](../node/trust.md#the-tpm-measures-the-boot-and-releases-keys-to-pcr-7),
   2 minutes. Look for what an upgrade would do to a key sealed to PCR 4 or PCR 11.
4. [The TPM seals the disk keys to PCR 7](../node/storage.md#the-tpm-seals-the-disk-keys-to-pcr-7)
   and the two sections after it, 5 minutes. Look for the fallback that ends in a reinstall.
5. [The installed marker decides chalkd's mode](../node/architecture.md#the-installed-marker-decides-chalkds-mode),
   2 minutes. Look for what chalkd does when it cannot tell whether the node is installed.
6. [A node in maintenance mode is trusted by its fingerprint](../node/security.md#a-node-in-maintenance-mode-is-trusted-by-its-fingerprint),
   3 minutes. Look for what `--fingerprint` proves to chalkctl, and what a Bootstrap CA proves
   to the machine.
7. [The signing keys never reach a node](../node/trust.md#the-signing-keys-never-reach-a-node)
   and the section after it, 4 minutes. Look for what a hypervisor's admin can copy that a thief
   of a bare-metal disk cannot.
8. [Limits](../node/trust.md#limits), 3 minutes. Look for what root on a running node can ask
   the TPM.

## In the code

Most links of the chain are the firmware's and systemd's own, so chalkos's part is small:

| Mechanism | Code |
| --- | --- |
| The system region's partitions, STATE's `Encrypt = "tpm2"` and repart's `--tpm2-pcrs=7` | `modules/node/base/disk.nix` |
| The initrd's units `chalkos-state.service` and `chalkos-storage.service` | `modules/node/base/storage.nix`, `cmd/chalkos-storage` |
| Unlocking with the TPM or at the console, mounting STATE and VAR, pinning disks | `pkg/storage/node`, `pkg/storage/hostops` |
| The check of a UKI against db and dbx, as the firmware makes it | `pkg/secureboot` |
| chalkd's mode, the maintenance certificate and the line on the console | `pkg/chalkd/daemon/daemon.go` |
| The files an install leaves on STATE, and the marker | `pkg/installstate` |
| The install in place and from the installer | `pkg/install`, `pkg/chalkd/install.go` |
| The node certificate chalkd serves and the clients it accepts | `pkg/chalkd/nodecert.go` |

[The install in code](../../contribute/internals/install.md) follows both kinds of install call
by call, and [Boot and the image](../../reference/boot.md#boot-units) lists the units of a boot.

## Check yourself

Answer each question before you open it.

??? question "Someone takes the system disk out of a node and puts it into a machine of their own, with Secure Boot on and the same db. What can they read?"

    The ESP and the store, which hold no secret: they are the image. STATE and VAR stay locked.
    Their keys are sealed by the TPM of the machine the disk came from, and the other TPM never
    held them, whatever its PCR 7 says. The console asks for the recovery key or the password,
    which the thief lacks. With the fallback `none`, nothing opens the two partitions at all.
    This holds for the encryption mode `tpm2`, the default. The thief reads a partition whose
    mode is `none`, which is why `chalkctl validate` warns about a STATE without encryption.

??? question "A firmware update adds entries to dbx. The node reboots. What does the operator find?"

    A node that waits at the console for the second key of STATE. dbx is part of what PCR 7
    measures, so the register holds a new value and the TPM releases no key. The node does not
    fall back to maintenance mode, which would let someone at the console install it anew.
    Typing the recovery key boots the node. Every later boot asks again until the node is
    reinstalled, because chalkos has no command that seals the keys to the new value.

??? question "While a node is off, someone changes one block in the middle of the store on its disk. When does the node notice?"

    When it reads that block, and not before. The boot verifies signatures of systemd-boot and
    the UKI only, and the UKI is unchanged. dm-verity checks each block against the hash tree on
    the read, so the read fails then. A change to the hash tree fails the same way, because the
    tree's top must equal the root hash on the signed command line.

??? question "chalkd starts, and reading STATE fails with an I/O error. Which mode does it serve in?"

    Neither. chalkd takes a node for not installed only when the marker does not exist. Any other
    failure is an error: chalkd exits and systemd restarts it. Maintenance mode would offer an
    installed node for a new install, to any client on an image without a Bootstrap CA.

??? question "An operator reads the fingerprint off the console of a machine in maintenance mode. Before the install, the machine loses power and boots again. What does chalkctl install --fingerprint do?"

    It refuses to send anything. chalkd keeps the self-signed certificate in its runtime
    directory, which is on tmpfs. A restart of chalkd finds it there and serves the same
    certificate, but a reboot creates a new one with a new fingerprint. The operator reads the
    new fingerprint off the console and runs the command again.

## Homework

Each exercise stands alone. The second needs the quick start's lab. The others need a checkout
of chalkos and Nix.

### Observe: what an image says about its disk

About 10 minutes. An image carries the systemd-repart definitions of its system region in
`/etc/chalkos/repart.d`. The package `test-repart-definitions` is that directory of the image
chalkos's tests boot.

Write down, before you look: how many definitions the directory holds, which of them asks for
encryption, and why none describes VAR. Then build the directory, which builds no image, and
read it:

```sh
defs=$(nix build .#test-repart-definitions --no-link --print-out-paths)
ls $defs
cat $defs/50-state.conf
```

??? success "The definitions"

    ```text
    00-esp.conf
    10-store-verity-a.conf
    20-store-a.conf
    30-store-verity-b.conf
    40-store-b.conf
    50-state.conf
    ```

    ```text
    [Partition]
    Encrypt=tpm2
    Format=ext4
    Label=state
    SizeMaxBytes=64M
    SizeMinBytes=64M
    Type=480b7842-1236-1abb-0339-e5503b43122a
    ```

    Six definitions describe five things: the ESP, two slots of two partitions each, and STATE.
    Only STATE has `Encrypt=tpm2`, and the argument `--tpm2-pcrs=7` that the image passes to
    systemd-repart chooses the register. The sizes are those of the test image, which is smaller
    than the default.

    VAR has no definition here, because the image fixes only what every node of the image
    shares. VAR's size and encryption come from each node's `SystemDisk` document, so its
    definition is written at the install and kept on STATE.

### Observe: one machine, two certificates

About 20 minutes. It needs the lab of the [quick start](../../get-started/quick-start.md), on
x86-64 Linux with `/dev/kvm`.

`chalklab create` boots `node1` in maintenance mode and installs it. Each time chalkd starts, it
logs one line that names its mode and its certificate's fingerprint. Write down which modes those
lines name on the serial console of `node1` after the install, in which order, and whether
their fingerprints agree. Then read the console and press Ctrl+C:

```sh
chalklab console node1
```

??? success "What the console shows"

    The first boot's line says `maintenance mode, accepting any client`, because the quick
    start's image carries no Bootstrap CA, and ends with the fingerprint that `chalklab create`
    printed. The second boot's line says `normal mode` and ends with another fingerprint. The
    lines that start with `addresses` repeat the fingerprint of their boot.

    The fingerprints differ because they are of two certificates. The first is the one chalkd
    signed itself, which nobody can verify but by its fingerprint. The second is the node
    certificate that chalkctl issued at the install, which every client verifies by the cluster
    CA.

### Read: how chalkd picks its mode

About 25 minutes. Read `loadCredentials` and `maintenanceCertificate` in
`pkg/chalkd/daemon/daemon.go`, and `Installed` in `pkg/installstate/installstate.go`. Answer:

1. `Installed` can end in three ways. Which one stops chalkd, and which test pins that?
2. In `credentials`, what does a `clientCAs` of nil mean, and in which mode can it be nil?
3. An installed node runs an image that carries a Bootstrap CA. Does `loadCredentials` read it?
4. Where are the two files of the maintenance certificate, and what replaces them?

??? success "Answers"

    1. An error other than "does not exist". `Installed` returns it, `loadCredentials` passes it
       on, and chalkd exits. The case `unreadable state fails closed` of `TestLoadCredentials`
       pins it with a STATE directory that nothing may enter.
    2. chalkd accepts any client. It is nil only in maintenance mode on an image without a
       Bootstrap CA. Normal mode always sets it, to the cluster CAs on STATE.
    3. No. The branch of an installed node returns before the file `/etc/chalkos/bootstrap-ca.pem`
       is read, so the Bootstrap CA plays no part after the install.
    4. `maintenance.crt` and `maintenance.key` in chalkd's runtime directory. A start of chalkd
       replaces a pair that is missing, damaged or expired, and keeps any other. A reboot
       empties the directory.

### Change: a test for the Bootstrap CA after the install

About 30 minutes. The third answer above has no test of its own. Write the test
`TestBootstrapCAEndsWithTheInstall` in `pkg/chalkd/daemon/daemon_test.go`: a STATE with the
marker, a node certificate and a cluster CA, beside a Bootstrap CA file of another CA. Assert the
mode, and that chalkd's CAs verify a client of the cluster CA and none of the Bootstrap CA. The
exercise is done when this passes:

```sh
nix develop --command go test ./pkg/chalkd/daemon -run TestBootstrapCAEndsWithTheInstall
```

??? note "A hint for the certificates"

    The case `normal` of `TestLoadCredentials` writes the three files of an installed STATE.
    `pki.NewCA` makes the other CA, `pki.IssueClient` a client certificate of either, and
    `pki.VerifyClient` checks one against the pool that `clientCAs()` returns.

??? success "One solution"

    The core of the test, after the files are written:

    ```go
    c, err := loadCredentials(state, filepath.Join(root, "bootstrap-ca.pem"), filepath.Join(root, "run"), now)
    if err != nil {
    	t.Fatal(err)
    }
    if c.mode != nodev1.Mode_MODE_NORMAL || len(c.bootstrapCAs) != 0 {
    	t.Fatalf("credentials = %+v, want normal mode without bootstrap CAs", c)
    }
    client, err := pki.IssueClient(bootstrap, "alice", pki.RoleAdmin, time.Hour, now)
    if err != nil {
    	t.Fatal(err)
    }
    cert, err := pki.ParseCertificate([]byte(client.Certificate))
    if err != nil {
    	t.Fatal(err)
    }
    if _, err := pki.VerifyClient([]*x509.Certificate{cert}, c.clientCAs(), now); err == nil {
    	t.Error("an installed node accepted a client of the Bootstrap CA")
    }
    ```

    The same lines with `ca` in place of `bootstrap` must pass the verification. Run the test
    once against a `loadCredentials` that you change to return the Bootstrap CA's pool, to see it
    fail.

## Next

[Config kinds](config-kinds.md) is chapter 4. It starts from the config slot on STATE: where a
document's kind is declared, and what checks a document before a node takes it.

To go deeper from here:

- [Secure Boot and TPM sealing](secure-boot-and-tpm-sealing.md) is the deep dive on the
  firmware's keys, on what PCR 7 measures and on when the TPM releases a disk key.
- [Disks, volumes and matching](disks-volumes-and-matching.md) is the deep dive on how a node
  finds its disks and lays out VAR and volumes.
- [Kernel modules load from the image alone](../node/security.md#kernel-modules-load-from-the-image-alone)
  covers the module policy, the link of the chain that this chapter leaves out.
- [Enrol Secure Boot keys](../../operate/secure-boot.md) covers what the operator does to the
  firmware before the install.
- [Recover a node](../../operate/recover-node.md#the-console-asks-for-a-passphrase-at-boot)
  covers the console's prompt after PCR 7 changed.
