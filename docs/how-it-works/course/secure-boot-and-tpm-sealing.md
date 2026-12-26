---
title: "Secure Boot and TPM sealing"
description: "A deep dive of the course: the keys of Secure Boot, what PCR 7 measures and when the TPM releases a disk key"
---

# Secure Boot and TPM sealing

A deep dive of [the course](../index.md), to read after chapter 3. It takes about 45 minutes: 25
for this page and 20 for its readings. The homework is optional.

## The problem

Chapter 3 took two things as given. The firmware starts only what the db key signed. The TPM
releases the disk keys only under the Secure Boot keys of the install. Both rest on state that no
image carries: four variables in the firmware and a sealed secret in each volume's header.
Someone has to put that state there, on a machine nobody logs in to, and without handing the
machine a private key.

The same state decides what an operator meets a year later. Some changes leave a node booting
unattended. Others, as small as a firmware update, stop it at the console at every boot. Telling
the two apart takes knowing what the TPM compares.

## The picture

Five ideas carry both mechanisms:

- Secure Boot has three keys, and what orders them is permission. The platform key signs changes
  of PK and KEK. The key exchange key signs changes of db and dbx. The db key signs what boots.
  No certificate issues another.
- A machine holds certificates and no key. chalkctl signs the changes of the firmware's variables
  on the workstation. chalkd writes them once, in maintenance mode, while the firmware is in
  Setup Mode.
- One function makes the firmware's check of a boot binary, in four places: `chalkbuild sign`
  after it signs, chalkd before it enrols keys, chalkd before an upgrade's UKI can boot, and the
  installer before it writes. A wrong key fails where the mistake is made, and not at the next
  boot.
- PCR 7 holds one digest of the Secure Boot state: on or off, the four variables and the db entry
  that verified the boot binaries. It does not hold the binaries.
- Each encrypted volume has a keyslot that the TPM opens only while PCR 7 holds the value of the
  install. Unless the fallback is `none`, it has a second keyslot, which an operator opens at
  the console.

### The keys and who holds each

Choose a key, a variable or a binary to read who holds it and what it decides.

<figure class="course-figure" id="fig-keys">
--8<-- "docs/how-it-works/course/figures/secureboot-keys.svg"
<figcaption>The three keys of Secure Boot, the firmware's variables and the two boot binaries of an image. The names are those of keys made for a cluster called lab.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-keys" markdown>

Platform key { data-part="pk-key" data-lit="f-pk f-pk-kek pk kek" }
:   The key of the machine's owner. A firmware that holds a PK accepts a change of PK or KEK only
    with this key's signature. `chalkctl secureboot enroll` reads it to sign the changes of KEK
    and PK, and nothing needs it again until the next machine. Whoever holds it can replace
    every other key, so it stays offline.

Key exchange key { data-part="kek-key" data-lit="f-kek-db f-kek-dbx db dbx" }
:   Signs changes of db and dbx. The enrolment uses it once, for the change of db. Later it is
    the key that could add a db certificate or a dbx entry to an enrolled machine. chalkos has
    no command for that: it changes no Secure Boot variable on an installed node.

db key { data-part="db-key" data-lit="f-sign sdboot uki" }
:   Signs systemd-boot, every UKI and the module policy inside the UKI, in `chalkbuild sign`. It
    is the one key that every new image needs, so it lives on the machine that signs. The
    enrolment reads `db.crt` and never `db.key`, so the two machines can be different ones.

PK { data-part="pk" data-lit="pk-key f-pk" }
:   Exactly one certificate. A firmware without a PK is in Setup Mode: it starts any binary and
    accepts new keys from the system it booted. Writing PK ends Setup Mode, which is why the
    enrolment writes it last.

KEK { data-part="kek" data-lit="pk-key f-pk-kek kek-key" }
:   The certificates of those who may change db and dbx. The enrolment appends the operator's
    certificate to what the firmware holds. With `--microsoft` it also appends Microsoft's two
    KEK CAs, which sign Microsoft's own updates of db and dbx.

db { data-part="db" data-lit="kek-key f-kek-db t-sdboot t-uki" }
:   What the firmware starts: certificates, and SHA-256 digests of single binaries. A binary
    passes when a certificate in db signed it, or issued the certificate that did. The enrolment
    adds the db certificate. `--option-roms` and `--db-hash` add digests of the firmware of
    expansion cards, and `--microsoft` adds Microsoft's three CAs.

dbx { data-part="dbx" data-lit="kek-key f-kek-dbx t-sdboot t-uki" }
:   What the firmware refuses whatever db says: digests of binaries, certificates and digests of
    certificates. chalkos never writes it. Firmware updates do, and each such update changes
    PCR 7.

Secure Boot { data-part="mode" data-lit="pk t-sdboot t-uki" }
:   Enforced means on and not in Setup Mode. chalkd reads the two variables `SecureBoot` and
    `SetupMode` to tell. While Secure Boot is not enforced, chalkd and the installer check no
    signature, because the firmware checks none either.

systemd-boot { data-part="sdboot" data-lit="db-key f-sign t-sdboot" }
:   The boot loader. `chalkbuild sign` signs `/EFI/BOOT/BOOT*.EFI` on the image's ESP. The
    installer checks its signature before it writes it. An upgrade never replaces it, so a
    node keeps the boot loader of its install.

UKI { data-part="uki" data-lit="db-key f-sign t-uki" }
:   `chalkbuild sign` signs every `/EFI/Linux/*.efi`, and first the module policy in the UKI's
    initrd. The signature covers the kernel command line with the root hash, so it covers the
    store. `chalkbuild sign` then checks each signed copy against the certificate it was given.

</div>

### An enrolment, write by write

The same figure follows `chalkctl secureboot enroll` on a machine whose firmware is in Setup
Mode. Before each step, ask what a failure there would leave behind.

<figure class="course-figure" id="fig-enrol">
--8<-- "docs/how-it-works/course/figures/secureboot-keys.svg"
<figcaption>The firmware's variables during an enrolment. A blue variable has been written.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-enrol" markdown>

1. The machine's firmware is in Setup Mode. It has no PK and starts any binary. Here KEK and db
   are empty as well. The machine boots the installer, which is signed with the db key, and
   chalkd serves in maintenance mode.
   { data-lit="sdboot uki" data-set="pk=empty kek=empty db=empty mode=trial" data-text="pk-note=empty kek-note=empty db-note=empty mode-note='Setup Mode: no PK, so the firmware starts any binary'" }
2. On the workstation, chalkctl reads the key directory and signs three updates. The key
   exchange key signs the update of db. The platform key signs the update of KEK and the update
   of PK itself. Each signature covers the variable's name, its attributes, a time and the new
   entries.
   { data-lit="pk-key kek-key f-pk f-pk-kek f-kek-db" }
3. chalkctl sends the three updates to chalkd, and the keys stay on the workstation. chalkd
   refuses unless the firmware is in Setup Mode. It verifies each update against the
   certificates the request enrols: db against the KEK certificate, KEK and PK against the PK
   certificate. PK must hold exactly one certificate.
   { data-lit="mode pk kek db" }
4. chalkd checks that the machine still boots under the new db. It verifies the boot loader and
   the UKI it booted against db as it will be, and against dbx. It looks up each option ROM that
   the TPM event log lists under PCR 2. A refusal names what would not start, and nothing is
   written.
   { data-lit="db dbx t-sdboot t-uki" data-set="sdboot=trusted uki=trusted" data-text="sdboot-note='starts under the new db' uki-note='starts under the new db'" }
5. chalkd writes db through efivarfs, as an append: entries the firmware held stay. A machine
   that runs its image from its own disk first deletes its empty STATE, which the TPM sealed to
   the state before the enrolment.
   { data-set="db=written" data-text="db-note='certificate: lab Secure Boot db'" }
6. chalkd writes KEK, as an append too.
   { data-set="kek=written" data-text="kek-note='certificate: lab Secure Boot KEK'" }
7. chalkd writes PK last, as a replacement, and that write ends Setup Mode. A write that fails
   before it leaves the firmware in Setup Mode, and the same command runs again.
   { data-set="pk=written" data-text="pk-note='certificate: lab Secure Boot PK' mode-note='PK is set: enforced from the next boot'" }
8. chalkd answers with db and KEK as they were and as they are, and reboots the machine. The
   firmware now verifies systemd-boot and the UKI before it starts them. chalkctl waits until
   the node reports Secure Boot on. The node has a new maintenance certificate, so chalkctl
   prints its fingerprint for the install.
   { data-lit="t-sdboot t-uki" data-set="mode=active pk=none kek=none db=none" data-text="mode-note='enforced: PK is set and Secure Boot is on' sdboot-note='verified against db and dbx' uki-note='verified against db and dbx'" }

</div>

chalkos enrols keys in this one situation: firmware in Setup Mode, a node in maintenance mode.
Other firmware gets the db certificate through its setup screen or its BMC, and an installed
node refuses the call.

### An install seals and a boot unseals

The second figure starts where the enrolment ends. It follows a machine that boots its image
from its own disk, as the quick start's lab does.

<figure class="course-figure" id="fig-seal">
--8<-- "docs/how-it-works/course/figures/secureboot-pcr7.svg"
<figcaption>What PCR 7 measures and how its value opens a volume. A blue part has been created, and a green one has been unlocked.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-seal" markdown>

1. The enrolled machine boots. The firmware measures the Secure Boot state into PCR 7: whether
   it is on, the contents of PK, KEK, db and dbx, and the db entry that verified systemd-boot
   and the UKI. The TPM hashes each measurement into the register, so one value stands for all
   six.
   { data-lit="m-state m-pk m-kek m-db m-dbx m-signer t-verify binaries f-extend pcr7 tpm" data-set="slot-tpm=absent slot-fallback=absent volume=absent recovery=absent t-release=absent t-fallback=absent f-open=absent" data-text="pcr7='the value of this boot'" }
2. In the initrd, systemd-repart creates STATE as a LUKS2 volume with a random volume key. For
   `Encrypt=tpm2` it adds a TPM2 keyslot. The TPM seals the secret that opens the keyslot under a
   policy that names PCR 7 and its value now. The sealed secret stays in the header, and only
   this TPM can open it. An installer runs the same step on the target disk.
   { data-lit="tpm pcr7" data-set="slot-tpm=written volume=written t-release=none f-open=none" data-text="slot-tpm='sealed to the PCR 7 of this boot' volume='decrypts STATE'" }
3. `chalkctl install` delivers the node's config. Its storage section carries a repart
   definition for VAR and for each encrypted volume, with `Encrypt=tpm2` and `TPM2PCRs=7`.
   chalkd runs systemd-repart with them. Each volume gets a header and a volume key of its own,
   sealed the same way.
   { data-lit="slot-tpm tpm" data-text="volume='decrypts STATE, VAR or an encrypted volume'" }
4. chalkd adds the fallback keyslot to STATE and to each of them with `systemd-cryptenroll`. It
   unlocks the header through the TPM and passes the new secret in the environment. By default
   the secret is the node's recovery key, which chalkctl derives from the secrets file and the
   node's name.
   { data-lit="tpm t-release slot-tpm" data-set="slot-fallback=written recovery=none t-fallback=none" }
5. The node reboots. The firmware measures the same six things, so PCR 7 holds the same value.
   systemd-cryptsetup hands the sealed secret to the TPM. The TPM finds the policy met and
   releases the secret, and the keyslot yields the volume key without anyone typing a key.
   { data-lit="m-signer f-extend tpm f-open" data-set="pcr7=trusted t-release=trusted slot-tpm=trusted volume=trusted" data-text="pcr7='as at the install' slot-tpm='sealed to the PCR 7 of the install'" }
6. An upgrade writes a new UKI, signed with the same db key. At the next boot the same db entry
   verifies it, and PCR 7 holds that entry and not the binary. The value is the same again, and
   the volumes unlock.
   { data-lit="t-verify m-signer pcr7 t-release" data-set="binaries=written" data-text="binaries='a new UKI, the same db key'" }

</div>

chalkos seals to PCR 7 alone. The registers that measure the kernel and the initrd change with
every image, and a key sealed to them would ask for an operator after each upgrade.

### What makes the TPM refuse

Each event below changes something. Choose one to see what it changes and which keyslot opens
the volume afterwards.

<figure class="course-figure" id="fig-events">
--8<-- "docs/how-it-works/course/figures/secureboot-pcr7.svg"
<figcaption>The same node after an event. The lit path ends in the keyslot that opens the volume.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-events" markdown>

Upgrade, same db key { data-lit="binaries t-verify m-signer pcr7 t-release slot-tpm f-open volume" }
:   The TPM releases the secret. The binaries change, but PCR 7 holds the db entry that verified
    them, and that is the same certificate. A rollback unlocks the same way, and so does any
    older image the key signed. An old image with a known flaw therefore unseals the keys too,
    until dbx revokes its UKI or the key.

Image signed with another key { data-lit="binaries t-verify m-signer f-extend pcr7 slot-fallback t-fallback recovery f-open volume" }
:   The TPM refuses, although the image boots when db holds the other certificate too. Another
    db entry verified the binaries, so the last measurement differs. An installer signed with
    another key than the image has the same effect at the first boot: it sealed STATE while its
    own signer was measured.

dbx update { data-lit="m-dbx f-extend pcr7 slot-fallback t-fallback recovery f-open volume" }
:   The TPM refuses. A firmware update that adds entries to dbx changes the variable's content,
    and the content is measured whole. It does not matter that no entry concerns chalkos. A new
    entry in db or KEK does the same.

Secure Boot turned off { data-lit="m-state f-extend pcr7 slot-fallback t-fallback recovery f-open volume" }
:   The TPM refuses. The first measurement differs, and with Secure Boot off no db entry
    verifies the binaries. Turning it on again brings the old value back, and the keys unseal at
    the next boot. Cleared or replaced keys change the measurements of PK, KEK and db instead.

Disk in another machine { data-lit="tpm slot-tpm slot-fallback t-fallback recovery f-open volume" }
:   The other TPM cannot open the sealed secret, whatever its PCR 7 holds: only the TPM that
    sealed it can. A cleared TPM is another TPM in this sense. The ESP and the store stay
    readable, and they hold no secret.

Root on the running node { data-lit="pcr7 tpm t-release slot-tpm" }
:   The TPM releases the secret. Nothing extends PCR 7 after the firmware starts the UKI, so the
    register holds the same value for the whole uptime. A process that runs as root on the host
    and opens the TPM device gets what the initrd got. The sealing protects a disk that left its
    machine and a machine that boots something else. It does not protect a running node from
    its own root.

Reinstall { data-lit="pcr7 tpm slot-tpm slot-fallback volume" }
:   The one way to seal again. chalkos has no command that seals an existing volume to a new
    PCR 7. After a refusal the console asks at every boot, until the change is undone or the
    node is reinstalled. An install creates the volumes anew, sealed to the value PCR 7 holds
    then.

</div>

A refusal costs an operator's time and no data, as long as the node has a fallback. The console
asks for the second key of STATE, then of VAR and of each volume, and the node boots on. With
the fallback `none`, nothing opens STATE or VAR after a refusal. The node boots again once the
change is undone and PCR 7 holds the value of the install. A change that cannot be undone ends
in a reinstall.

Two more limits follow from what the TPM compares:

- An install does not check that Secure Boot is on. On a machine with Secure Boot off, the keys
  are sealed to that state, and every image unlocks them.
- With Microsoft's certificates in db, a normal boot already measures Microsoft's CA for the
  option ROMs it signed. A boot loader that Microsoft signed can then run under the node's
  PCR 7.

## Read

Read these sections in this order. They take about 20 minutes. Each one comes with something to
look for.

1. [Create the keys](../../build/sign-images.md#create-the-keys), 2 minutes. Look for the two
   properties of a key that chalkd refuses, and for what a CA in db lets its owner keep
   offline.
2. [Enrol the keys in Setup Mode](../../operate/secure-boot.md#enrol-the-keys-in-setup-mode),
   3 minutes. Look for the file of the key directory that the command does not read, and for
   why the fingerprint changes.
3. [Allow the cards' option ROMs](../../operate/secure-boot.md#allow-the-cards-option-roms),
   4 minutes. Look for what each of the three flags puts into db, and for the one that weakens
   the disk encryption.
4. [The UKI is checked against db and dbx before anything runs it](../node/image.md#the-uki-is-checked-against-db-and-dbx-before-anything-runs-it),
   1 minute. Look for the dbx entry that refuses every UKI.
5. [Secure Boot limits a node to images the key holder signed](../node/security.md#secure-boot-limits-a-node-to-images-the-key-holder-signed),
   2 minutes. Look for what an operator certificate can install without Secure Boot.
6. [Sign the installer](../../build/sign-images.md#sign-the-installer) and
   [Keep one key for every installed node](../../build/sign-images.md#keep-one-key-for-every-installed-node),
   2 minutes. Look for why an upgrade to an image signed with a new key does not roll back on
   its own.
7. [The console asks for a passphrase at boot](../../operate/recover-node.md#the-console-asks-for-a-passphrase-at-boot),
   3 minutes. Look for why the node does not fall back to maintenance mode, and for the two ways
   to make the prompt go away.
8. [Limits](../node/security.md#limits) of the security model, 4 minutes. Look for the path by
   which a boot loader that Microsoft signed reaches the disk keys.

## In the code

The firmware and systemd do the measuring and the sealing. chalkos's part is the keys, the
checks and the arguments:

| Mechanism | Code |
| --- | --- |
| Creating the keys, and loading what an enrolment needs | `pkg/secureboot/keys.go` |
| Signature lists and signed updates of the firmware's variables | `pkg/secureboot/siglist.go`, `pkg/secureboot/auth.go` |
| `chalkctl secureboot new` and `enroll`, and who signs which update | `pkg/chalkctl/secureboot.go` |
| The node's checks before an enrolment, and the three writes | `pkg/chalkd/secureboot.go` |
| The option ROMs in the event log of PCR 2 | `pkg/secureboot/eventlog.go` |
| Reading db and dbx, and whether Secure Boot is enforced | `pkg/secureboot/database.go` |
| The check of a boot binary against db and dbx | `pkg/secureboot/authenticode.go` |
| The check before an upgrade or an install writes a boot binary | `pkg/upgrade/check.go`, `pkg/install/esp.go` |
| Signing the boot loader, the UKIs and the module policy | `pkg/secureboot/sign.go`, `pkg/imagesign`, `pkg/chalkbuild/sign.go` |
| `Encrypt=tpm2` and PCR 7 for STATE, VAR and volumes | `modules/node/base/disk.nix`, `pkg/install/definitions.go`, `pkg/config/storage.go` |
| The fallback keyslot and the recovery key | `pkg/storage/node/change.go`, `pkg/clustersecrets/recovery.go` |
| Unlocking with the TPM or at the console | `pkg/storage/hostops/hostops.go`, `pkg/storage/node/storage.go` |

[Packages and programs](../../contribute/packages.md) describes each package.

## Check yourself

Answer each question before you open it.

??? question "Someone copies KEK.key from the workstation. What can they change on an enrolled machine, and what do they still not read?"

    They can sign an update of db that adds a certificate of their own, or an update of dbx. The
    firmware accepts either, because a certificate in KEK verifies the signature. A boot binary
    they signed then starts on that machine. They still do not read STATE or VAR. The update
    changes the content of db, which PCR 7 measures, so the TPM refuses to release the sealed
    secrets. Opening the volumes takes the recovery key, which derives from the secrets file.

??? question "A machine in Setup Mode booted an installer that an old db key signed. The operator enrols new keys. What happens, and what would --skip-checks add?"

    chalkd refuses before it writes anything, with `the installer or image this machine booted is
    not signed by a db certificate`. It verified the booted boot loader and UKI against db as it
    would be after the enrolment. The firmware stays in Setup Mode. With `--skip-checks` chalkd
    writes the three variables and reboots, and the firmware then refuses the installer. The way
    back is to clear the keys in the firmware setup.

??? question "db holds two certificates. Key A signed the installer and key B the node's image. What does the first boot after the install show?"

    The console's prompt for the second key of STATE. The installer created STATE and sealed it
    while PCR 7 held A's certificate as the db entry that verified the boot binaries. The node's
    first boot measures B's certificate, so PCR 7 holds another value. Both binaries boot,
    because db trusts both keys. The recovery key opens the volumes, at this boot and at every
    later one.

??? question "An upgrade carries an unsigned UKI to two nodes. One enforces Secure Boot. The other has Secure Boot off. What does each do?"

    The first refuses the upgrade with `Secure Boot would refuse the UKI: the image is not
    signed`, before the UKI can boot. The second accepts it. chalkd checks a signature only
    while Secure Boot is enforced, as the firmware does. The second node also unlocks its disks
    after the reboot: with Secure Boot off, nothing that PCR 7 measures depends on the image.

??? question "A lab machine boots its image from its own disk and gets its keys enrolled. Why does chalkd delete STATE, and why before the first write?"

    The first boot created STATE and sealed it to the PCR 7 of a firmware in Setup Mode. After
    the enrolment PCR 7 holds another value, and the TPM would refuse. STATE has no fallback
    keyslot before the install, so the next boot would wait at a prompt that no key answers.
    Deleting it loses nothing, because STATE holds nothing before the install, and the next
    boot creates it again under the new value. chalkd deletes it before the writes so that a
    failure to delete stops the enrolment while the firmware is still in Setup Mode.

## Homework

Each exercise stands alone. All four need a checkout of chalkos and Nix, and no virtual machine.

### Observe: three keys and no chain

About 10 minutes. `chalkctl secureboot new` writes a key directory. Write down, before you run
it: how many files the directory holds, which of them only their owner may read, and who issued
the KEK certificate. Then create the keys and print each file's mode and each certificate's
subject and issuer:

```sh
mkdir -p /tmp/course
nix run .#chalkctl -- secureboot new /tmp/course/keys --name lab
(cd /tmp/course/keys && stat -c '%a %n' . *)
nix develop --command sh -c '
  for f in PK KEK db; do
    openssl x509 -in /tmp/course/keys/$f.crt -noout -subject -issuer
  done'
```

??? success "The key directory"

    ```text
    700 .
    644 db.crt
    600 db.key
    644 KEK.crt
    600 KEK.key
    644 owner.txt
    644 PK.crt
    600 PK.key
    ```

    ```text
    subject=CN=lab Secure Boot PK
    issuer=CN=lab Secure Boot PK
    subject=CN=lab Secure Boot KEK
    issuer=CN=lab Secure Boot KEK
    subject=CN=lab Secure Boot db
    issuer=CN=lab Secure Boot db
    ```

    Seven files: three keys, three certificates and the GUID that marks the entries the
    enrolment writes. Every certificate is its own issuer. The PK certificate does not issue the
    KEK certificate, and neither issues the db certificate. The order of the three keys exists
    in the firmware alone, which asks for one key's signature before it changes the variable of
    the next. That is why the db key can live on another machine than the other two.

### Observe: what an enrolment refuses

About 15 minutes. `TestEnrollSecureBootRefuses` in `pkg/chalkd/secureboot_test.go` sends eight
requests to a chalkd whose firmware variables are files in a temporary directory. Read the
test's table. Write down, for each case, why chalkd refuses it and whether it has written db by
then. Then run the test:

```sh
nix develop --command go test ./pkg/chalkd -run TestEnrollSecureBootRefuses -v
```

??? success "The run"

    ```text
    === RUN   TestEnrollSecureBootRefuses
    === RUN   TestEnrollSecureBootRefuses/not_in_Setup_Mode
    === RUN   TestEnrollSecureBootRefuses/a_malformed_db_update
    === RUN   TestEnrollSecureBootRefuses/a_KEK_update_of_no_signature_lists
    === RUN   TestEnrollSecureBootRefuses/a_KEK_update_of_a_digest
    === RUN   TestEnrollSecureBootRefuses/two_platform_keys
    === RUN   TestEnrollSecureBootRefuses/db_signed_by_the_PK
    === RUN   TestEnrollSecureBootRefuses/a_PK_update_signed_for_appending
    === RUN   TestEnrollSecureBootRefuses/an_unsigned_image
    2026/12/23 11:59:56 enrolling Secure Boot keys: writing db
    2026/12/23 11:59:56 enrolling Secure Boot keys: writing KEK
    2026/12/23 11:59:56 enrolling Secure Boot keys: writing PK
    2026/12/23 11:59:56 enrolled Secure Boot keys; rebooting
    --- PASS: TestEnrollSecureBootRefuses (0.32s)
        --- PASS: TestEnrollSecureBootRefuses/not_in_Setup_Mode (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/a_malformed_db_update (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/a_KEK_update_of_no_signature_lists (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/a_KEK_update_of_a_digest (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/two_platform_keys (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/db_signed_by_the_PK (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/a_PK_update_signed_for_appending (0.02s)
        --- PASS: TestEnrollSecureBootRefuses/an_unsigned_image (0.02s)
    PASS
    ok  	github.com/chalkos-dev/chalkos/pkg/chalkd	0.327s
    ```

    chalkd refuses all eight and writes no variable for any of them, which the test asserts
    after each case. `db signed by the PK` shows the order of the keys: the platform key owns
    the machine, and its signature on a change of db still does not count. `a PK update signed
    for appending` shows that a signature covers the variable's attributes together with its
    data.

    The four log lines belong to no case of the table. They come from the request after the
    loop. It sets `Force`, as `--skip-checks` does, and chalkd enrols the keys for the same
    unsigned image.

### Read: the check the firmware would make

About 25 minutes. Read `VerifySignature` in `pkg/secureboot/authenticode.go` and `Databases` in
`pkg/secureboot/database.go`. Answer:

1. A UKI carries two signatures. A certificate that db does not hold made the first, and the db
   certificate made the second. Does the check pass?
2. A signature carries a certificate that signed nothing, and dbx lists that certificate. What
   does the check return, and at which point?
3. dbx holds an entry of a type that `ParseDatabase` does not know. What happens to every UKI,
   and why is that the cautious answer?
4. `Databases` reports `enforced` as false in two states. Which are they, and which checks of
   `CheckUKI` in `pkg/upgrade/check.go` still run then?

??? success "Answers"

    1. Yes. The loop walks every entry of the certificate table. The first signature adds an
       error to `problems`, the second sets `trusted`, and a trusted signature wins.
    2. `dbx revokes the certificate ..., which the image's signature carries`. The check walks
       the carried certificates before it looks at whether the signature verifies, so a
       revoked certificate refuses the image even beside a good signature.
    3. Every UKI is refused: `VerifySignature` returns at its first line when `dbx.Unreadable`
       is not empty. The firmware might revoke the image by that entry, and a node that staged
       the UKI all the same would reboot into a refusal.
    4. The variable `SecureBoot` is not 1, or `SetupMode` is 1. `CheckUKI` then skips
       `verifySignature` alone. `checkUKI` still makes every other check: the image ID, the
       platform, the image version, the root hash, the architecture and the boot tries.

### Change: a test for Setup Mode

About 30 minutes. No test pins what `Databases` reports for a firmware in Setup Mode: the tests
of `pkg/secureboot`, `pkg/upgrade`, `pkg/install` and `pkg/chalkd` all pass without that
condition. Write `TestDatabasesEnforced` in `pkg/secureboot/database_test.go`. Give it four
cases: Secure Boot on, Secure Boot off, Setup Mode with `SecureBoot` at 1, and no variables at
all. Each case writes its variables as files into a temporary directory and asserts `enforced`.
The exercise is done when this passes:

```sh
nix develop --command go test ./pkg/secureboot -run TestDatabasesEnforced -v
```

??? note "A hint for the files"

    efivarfs names a variable's file `<name>-<vendor GUID>`, and four bytes of attributes come
    before the value. `GlobalVendor` is the GUID of `SecureBoot` and `SetupMode`, and
    `SecurityVendor` that of `db`. The helpers `newSigner` and `signatureList` of the package's
    tests make a certificate and the value of a db that holds it.

??? success "One solution"

    The body of the test, for each case `tc` with its two values and the result it wants:

    ```go
    efivars := t.TempDir()
    set := func(name, vendor string, value []byte) {
    	if value == nil {
    		return
    	}
    	// Four bytes of attributes precede the value.
    	file := filepath.Join(efivars, name+"-"+vendor)
    	if err := os.WriteFile(file, append([]byte{7, 0, 0, 0}, value...), 0o644); err != nil {
    		t.Fatal(err)
    	}
    }
    set("SecureBoot", GlobalVendor, tc.secureBoot)
    set("SetupMode", GlobalVendor, tc.setup)
    set("db", SecurityVendor, signatureList(certX509, cert.Raw))
    db, _, enforced, err := Databases(efivars)
    if err != nil {
    	t.Fatal(err)
    }
    if enforced != tc.want {
    	t.Fatalf("enforced = %v, want %v", enforced, tc.want)
    }
    if got := len(db.Certificates); (got == 1) != tc.want {
    	t.Errorf("db has %d certificates", got)
    }
    ```

    The last assertion pins a second property: while Secure Boot is not enforced, `Databases`
    returns an empty db, so no caller can verify against keys the firmware does not use. To see
    the test fail, remove the `SetupMode` condition from `Databases` and run it again:

    ```text
    --- FAIL: TestDatabasesEnforced (0.02s)
        --- FAIL: TestDatabasesEnforced/Setup_Mode (0.00s)
            database_test.go:100: enforced = true, want false
    ```

## Next

This deep dive ends the chain that chapter 3 opened in the firmware.
[Rotation and revocation](rotation-and-revocation.md) is the deep dive on the chain's other
anchor, the cluster CA, whose keys can be replaced while the nodes run.
[Disks, volumes and matching](disks-volumes-and-matching.md) goes on from the volumes that were
sealed here.

To go deeper from here:

- [Enrol the certificate without Setup Mode](../../operate/secure-boot.md#enrol-the-certificate-without-setup-mode)
  covers the firmware setup, the BMC and virtual machines.
- [Whoever controls the TPM controls the disk keys](../node/trust.md#whoever-controls-the-tpm-controls-the-disk-keys)
  compares a hardware TPM with a hypervisor's vTPM.
- [Measured boot and attestation](../../contribute/roadmap.md#measured-boot-and-attestation)
  lists the planned work: a policy signed for PCR 11, and a quote that others can verify.
