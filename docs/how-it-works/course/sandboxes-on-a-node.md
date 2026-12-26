---
title: "Sandboxes on a node"
description: "A deep dive of the course: what confines chalkd and each program an image brings, and why each sandbox has its shape"
---

# Sandboxes on a node

A deep dive of [the course](../index.md), to read after chapter 8. It takes about 35 minutes: 15
for this page and 20 for its readings. The homework is optional.

## The problem

A node runs programs that chalkos did not write. An extension brings renderers, validators,
facts commands, hooks and diagnostics, and chalkd starts each of them with input that came over
the network: a config, a hook's arguments, the values of a diagnostic. A node also runs one
program that needs nearly everything root may do. chalkd partitions disks, mounts volumes and
writes EFI variables. Nobody can log in to look when one of these programs goes wrong.

Chapter 8 said that a program an extension brings runs in a sandbox. This page opens that
sentence. The programs fall into a few groups, each confined in another way, and each shape
follows from what the program must do. For each group the page says which user it runs as, what
it reads, writes and reaches, and what a mistake or a compromise in it can do.

## The picture

Five ideas explain every sandbox on a node:

- systemd builds each sandbox. chalkd confines nothing itself. It asks systemd for a transient
  unit and passes the sandbox as properties, one for each argument of `systemd-run`. A sandbox is
  therefore a list in a Go file, and a test holds each list.
- Five kinds of unit share one list, `command.Hardened`: a read-only file system, programs from
  the store alone, no new privileges, the system calls of a service, and an empty `/run/chalkos`.
  Each kind adds its user, capabilities, devices, network and limits.
- A sandbox takes away what its program does not need, so the shapes differ where the needs
  differ. A renderer reads standard input and writes one directory, so it gets an unprivileged
  user and no network. A command fact reads root's files on STATE, so it runs as root, without
  capabilities. A diagnostic exists to test the network, so it keeps the network and loses the
  node's files.
- chalkd is the exception. The host must see the volumes it mounts and the hostname it sets, so
  its unit has no mount namespace, and most of systemd's sandbox needs one.
- An outer ring binds what no sandbox binds. A file written at run time does not run, the image
  has no shell, and the kernel loads modules from the image alone. chalkd meets this ring, and so
  does a unit that an extension leaves without a sandbox.

The image is trusted, and its input is not. The author of an image sets a hook's sandbox and
every unit's, and a node runs what its image says. A sandbox guards against a program's bug, and
against input that turns a program on the node it runs on.

Choose a part to read which user it runs as, what it reads, writes and reaches, and what a
mistake in it can do. The parts on the right light up when the chosen part reaches them as it is
declared by default.

<figure class="course-figure" id="fig-map">
--8<-- "docs/how-it-works/course/figures/sandbox-map.svg"
<figcaption>What runs on a node, and what each part may reach. A dotted frame groups parts under one rule.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-map" markdown>

chalkd.service { data-part="chalkd" data-lit="systemd f-start effect store staged run state net" }
:   Runs as root with every capability, in the host's own mount and hostname namespaces. It reads
    and writes whatever root may, STATE and the ESP among it, and serves the node API on port
    50000. Its unit keeps the settings that need no namespace, such as no new privileges, five
    socket families, the native system call architecture and a protected clock. `NoExecPaths` does not
    apply to it, so only the mount options of the outer ring keep it from running a file it
    wrote. A compromised chalkd is root on the node. With Secure Boot, it still cannot make the
    node boot an image that the key holder did not sign.

Effect commands { data-part="effect" data-lit="chalkd store run state net" }
:   An effect's `run` command and its `waitFor` probe get no unit. chalkd starts them as its own
    children, without a shell, through the runner that also calls `systemctl`. They run as root
    with every privilege chalkd has. The image fixes the program and its arguments, and a
    delivery decides only whether the effect is due. A mistake in such a program is a mistake as
    root, so an effect command suits a call such as `chronyc reload sources`. A program that
    parses config belongs in a renderer.

Shared sandbox { data-part="shared" data-lit="systemd f-start render facts hook diag check store" }
:   `command.Hardened`, the properties of every transient unit that runs a program of an image.
    The file system is read-only, only the store runs programs, and nothing gains privileges.
    `/run/chalkos` is an empty read-only tmpfs, so the node's config, credentials and keys are
    absent, and a unit binds back the one path it needs. The system calls are those of systemd's
    `@system-service` set, and a call outside it fails with `EPERM`. A unit runs 256 processes
    and threads at most. Four kinds of unit only add to the list. A hook's own settings come
    after it, so they alone may replace a line.

Renderers, validators and checks { data-part="render" data-lit="shared store" }
:   Units named `chalkos-render-<name>-<n>.service`, under the system user `chalkos-render`,
    without capabilities, devices or network. The program reads the documents on standard input,
    with Secret values hashed, and programs of the store. A renderer writes `$OUT`, the one
    directory below `/run/chalkos` that its unit binds back, and a `/tmp` of 16 MiB. A check
    reads `$OUT`, and it and a validator write `/tmp` alone. STATE and `/var` are inaccessible. A
    check may open netlink sockets, which reach its own empty network namespace.
    A renderer that a hostile document takes over can write wrong files into `$OUT`, which the
    output's check reads next. It reads no secret, reaches no peer and leaves no file that runs.

Command facts { data-part="facts" data-lit="shared store state" }
:   Units named `chalkos-fact-<fact>-<random>.service`, as root without capabilities. A fact
    resolves disks through sysfs, the udev database and the links below `/dev`, and reads files
    on STATE that root owns, which is why it is root. Everything is read-only for it, STATE too.
    It has no network and opens no device. Its answer is JSON on standard output, which the rules
    read. The fact that tests the fallback secret keeps `CAP_SYS_ADMIN` and may open block
    devices, for cryptsetup. A process that runs as root still reaches systemd's socket, the
    limit that reading 8 names. This sandbox catches a mistake. It does not hold a program that
    someone has taken over.

Hooks { data-part="hook" data-lit="shared store" }
:   Units named `chalkos-hook-<hook>-<call ID>-<random>.service`. After the shared list comes the
    floor, `runner.Floor`: no capabilities, no devices, a private `/tmp`, and STATE behind an
    empty read-only tmpfs. After the floor come the hook's own settings from `hooks.json`, which
    are `chalkosLib.sandbox.hardened` by default and allow Unix sockets alone. systemd reads the
    properties in order, so a later one adds to an earlier one or replaces it. That is how a hook
    gets a capability, a device, TCP or one directory of STATE. A hook runs as root unless its
    sandbox names a user. Granted materials arrive as the unit's credentials. The request arrives
    on standard input, and at most 1 MiB of standard output is the answer. A hook is the widest
    of the five, because its work is the flavor's own. A compromised hook reaches what its image
    gave it.

Diagnostics { data-part="diag" data-lit="shared store net" }
:   Units named `chalkos-diagnostic-<name>-<random>.service`, under a dynamic user. systemd
    makes up a user for the run and releases it afterwards, so no file on the node belongs to it.
    The unit keeps the node's network, with Unix, IPv4, IPv6 and netlink sockets, or joins the
    network namespace the diagnostic names. It gets only the capabilities the diagnostic names,
    such as `CAP_NET_RAW` for `ping`. Devices, STATE and `/var/lib` are absent. The image fixes
    the command, and chalkd checks each value a caller passes against its parameter's type. A
    reader may call some diagnostics, so this unit has the least trusted caller and the fewest
    rights to the node's files. A capability that reaches past the sandbox needs the admin role.

Image checker { data-part="check" data-lit="shared staged" }
:   One unit, `chalkos-check.service`, under a dynamic user, for the `chalkd check` of an image
    that does not run yet. The staged store is bound read-only over `/nix/store`, so every
    program in the unit comes from the staged image and none from the running one. It has no
    capabilities, devices or network, and STATE and `/var` are inaccessible. The checker and its
    children share 512 MiB of memory and 2 minutes. Its ways out are two: the result on standard
    output, and a socket on which it asks chalkd for facts. It is the first code of a new image
    that a node runs, before the node has booted that image once. The steps below follow one
    check.

The image's units { data-part="units" data-lit="store run state net" }
:   A flavor's lasting work runs in units of its own, and each has the sandbox its module writes.
    The base adds none. `chalkosLib.sandbox` offers three to start from: `noExec`, `hardened` and
    `rootNoCaps`. chalkos holds its own units to them: a check of the repository fails when a
    unit of chalkos's modules may run programs from outside the store or keeps every capability,
    unless a list in `nix/checks/hardening.nix` gives the reason. Nothing checks an extension's
    unit that way. A granted unit reads its documents below `/run/chalkos/config` and its
    materials as credentials. A unit with no sandbox is bound by the outer ring alone.

Outer ring { data-part="ring" data-lit="store chalkd effect units" }
:   What binds every process of the host, in a sandbox or not. Every writable file system is
    mounted `nosuid,nodev,noexec`, so a file written at run time does not run, and the store is
    read-only and checked by dm-verity. No image has `/bin/sh`, and an image's build fails when a
    shell is in its closure, so a program that calls `system()` finds nothing to run. The kernel
    loads modules from the image alone, by a signed policy. A compromised chalkd and a unit
    without a sandbox still meet this ring. Reading 8 says where root can lift it.

</div>

### One check by a staged image

The image checker is the most enclosed program on a node, and each of its properties answers one
need. Chapter 5 read what the check decides. These steps follow how the unit is built for one
check during an upgrade, once chalkd has written the new image's store into the inactive slot.
Before each step, say what the checker needs next and how it could get that without the node's
files.

<figure class="course-figure" id="fig-check">
--8<-- "docs/how-it-works/course/figures/sandbox-check.svg"
<figcaption>The unit of one check, and the four things that cross its frame.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-check" markdown>

1. chalkd opens the inactive slot's store through dm-verity, with the root hash the upgrade
   named, and mounts it read-only with `nosuid,nodev` at `/run/chalkos/upgrade-store`. A block
   that does not match the hash fails to read, so the programs that run next are those of the
   image the operator asked for.
   { data-lit="chalkd" data-set="mount=written" data-text="mount-note='/run/chalkos/upgrade-store' chalkd-note='mounts the written store'" }
2. chalkd makes `/run/chalkos/check` with mode 0700 and puts three things there. The input holds
   the delivered config and the running one, each with its Secret values hashed. The result is an
   empty file of mode 0600. The facts socket is one chalkd listens on.
   { data-lit="chalkd" data-set="input=written socket=written" data-text="chalkd-note='hashes the Secret values' result-note='empty, mode 0600'" }
3. chalkd asks systemd for `chalkos-check.service`. The unit gets the shared list, a dynamic
   user and no capabilities. STATE and `/var` are inaccessible, devices and the network are
   absent, and `/run/chalkos` is the empty tmpfs of the shared list. That hides chalkd's own
   directory too, so nothing of step 2 is visible by its path.
   { data-lit="chalkd unit hidden" data-text="chalkd-note='asks systemd for the unit'" }
4. The unit binds the staged store over `/nix/store`. The checker is the image's own chalkd, at a
   path of that store. `systemd-run` looks for a program on the running system, which has no such
   path. chalkd therefore makes an empty file, `/run/chalkos-check/chalkd`, and the unit binds
   the checker over it. That file is the only path outside the store that may run.
   { data-lit="mount f-bind ns-store checker unit" data-text="checker-note='bound over an empty file'" }
5. systemd opens the input as the checker's standard input and the result as its standard output
   before the checker starts, so the dynamic user needs no right to either file. The checker
   reads its schemas, rules, validators and outputs from the staged image's `etc`, never from
   `/etc` of the running image.
   { data-lit="input f-in checker" data-text="checker-note='reads the input'" }
6. The checker runs validators, renderers and checks as its children, with no unit for each. The
   unit's limits cover them together: 512 MiB, 2 minutes, files of 32 MiB at most, and 30
   seconds for each program. The rendered files go to the unit's `/tmp` and are removed, because
   the image renders them again at its first boot.
   { data-lit="checker f-start programs tmp" data-text="checker-note='checks the config'" }
7. A rule reads a fact of the node, which the unit cannot see. The checker asks on the facts
   socket, bound in from chalkd's directory. chalkd loads the fact for it: a file of this node,
   or a command of the staged store, run in a command fact's unit with that store as its
   `/nix/store`. chalkd answers one fact at a time.
   { data-lit="checker sock f-fact socket f-factrun mount" data-set="factunit=written" data-text="checker-note='asks for a fact'" }
8. The checker prints its result: the documents with the image's defaults filled in, still
   hashed, and its warnings, or a refusal with its stage and message. A checker that exits with
   an error gives none, and chalkd reports
   `the image's checker failed (<status>); see the journal of chalkos-check.service`.
   { data-lit="checker f-out" data-set="result=written factunit=empty" data-text="result-note='documents with defaults, or a refusal' checker-note='has exited'" }
9. chalkd compares the hashes in the result with those it sent, and puts the delivered Secret
   values back. A result that changed a hashed value or added a Secret is refused. If the image
   declares a delivery check, that hook runs next, from the same store, in a hook's unit. Then
   chalkd writes the image's config slot, unmounts the store and closes its dm-verity device.
   { data-lit="chalkd result" data-set="mount=empty input=empty socket=empty result=trusted" data-text="mount-note='unmounted' chalkd-note='writes the config slot of the image'" }

</div>

The new image decided whether the config is valid, with its own code. It read no secret, kept no
file and reached nothing but one socket, and chalkd took nothing from it without checking.

### The lists, side by side

The tabs hold what each kind of unit passes to `systemd-run`, printed from the functions that
build the lists. The shared properties are shown once. Read two tabs against each other and name
the need behind each line that differs.

=== "Shared"

    ```text
    --property=NoNewPrivileges=yes
    --property=ProtectSystem=strict
    --property=ProtectHome=yes
    --property=ProtectProc=invisible
    --property=ProtectKernelTunables=yes
    --property=ProtectKernelModules=yes
    --property=ProtectKernelLogs=yes
    --property=ProtectControlGroups=yes
    --property=ProtectClock=yes
    --property=ProtectHostname=yes
    --property=RestrictRealtime=yes
    --property=LockPersonality=yes
    --property=MemoryDenyWriteExecute=yes
    --property=SystemCallArchitectures=native
    --property=SystemCallFilter=@system-service
    --property=SystemCallErrorNumber=EPERM
    --property=TemporaryFileSystem=/run/chalkos:ro
    --property=TasksMax=256
    --property=NoExecPaths=/
    --property=ExecPaths=/nix/store
    ```

=== "Renderer"

    ```text
    --unit=chalkos-render-acmedb-1.service
    --property=User=chalkos-render
    --property=CapabilityBoundingSet=
    --property=AmbientCapabilities=
    --property=TemporaryFileSystem=/tmp:size=16M,mode=1777
    --property=LimitFSIZE=16777216
    --property=PrivateDevices=yes
    --property=PrivateNetwork=yes
    --property=RestrictNamespaces=user net
    --property=InaccessiblePaths=-/state -/var
    --property=MemoryMax=256M
    --property=DefaultDependencies=no
    --property=TimeoutStartSec=30000ms
    --setenv=OUT=/run/chalkos/outputs/.staging/acmedb.1
    --property=StandardInput=file:/run/chalkos/outputs/.staging/acmedb.1.input
    --property=StandardOutput=truncate:/run/chalkos/outputs/.staging/acmedb.1.output
    --property=StandardError=journal
    --property=BindPaths=/run/chalkos/outputs/.staging/acmedb.1
    --property=RestrictAddressFamilies=AF_UNIX
    ```

    The output's check differs in three lines:

    ```text
    --property=StandardOutput=null
    --property=BindReadOnlyPaths=/run/chalkos/outputs/.staging/acmedb.1
    --property=RestrictAddressFamilies=AF_UNIX AF_NETLINK
    ```

=== "Command fact"

    ```text
    --unit=chalkos-fact-rackSurvey-0123456789ab.service
    --property=ReadOnlyPaths=-/state
    --property=PrivateTmp=yes
    --property=PrivateNetwork=yes
    --property=RestrictNamespaces=yes
    --property=RestrictAddressFamilies=AF_UNIX AF_ALG
    --property=DevicePolicy=closed
    --property=CapabilityBoundingSet=
    --property=AmbientCapabilities=
    --property=MemoryMax=256M
    --property=RuntimeMaxSec=30000ms
    ```

    A fact that reads the fallback secret gets these in place of the last four:

    ```text
    --property=CapabilityBoundingSet=CAP_SYS_ADMIN
    --property=AmbientCapabilities=
    --property=DeviceAllow=block-* rw
    --property=DeviceAllow=/dev/mapper/control rw
    --property=ReadWritePaths=-/run/cryptsetup
    --property=RuntimeMaxSec=30000ms
    ```

=== "Hook"

    The floor, then the settings of `chalkosLib.sandbox.hardened` with the address families of
    acmedb's `leader-transfer`. The settings that repeat a shared property are left out:

    ```text
    --unit=chalkos-hook-leader-transfer-7f3a91c2-0a1b2c3d.service
    --property=PrivateTmp=yes
    --property=CapabilityBoundingSet=
    --property=AmbientCapabilities=
    --property=DevicePolicy=closed
    --property=TemporaryFileSystem=/state:ro
    --property=CapabilityBoundingSet=
    --property=PrivateDevices=yes
    --property=PrivateTmp=yes
    --property=RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
    --property=RestrictNamespaces=yes
    --property=RestrictSUIDSGID=yes
    --property=RuntimeMaxSec=30000ms
    ```

=== "Diagnostic"

    ```text
    --unit=chalkos-diagnostic-ping-0123456789ab.service
    --property=DynamicUser=yes
    --property=PrivateTmp=yes
    --property=PrivateDevices=yes
    --property=RestrictNamespaces=yes
    --property=RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
    --property=InaccessiblePaths=-/state -/var/lib
    --property=MemoryMax=256M
    --property=CapabilityBoundingSet=CAP_NET_RAW
    --property=AmbientCapabilities=CAP_NET_RAW
    --property=RuntimeMaxSec=30000ms
    ```

=== "Image checker"

    ```text
    --unit=chalkos-check.service
    --property=DynamicUser=yes
    --property=CapabilityBoundingSet=
    --property=AmbientCapabilities=
    --property=TemporaryFileSystem=/tmp:size=128M,mode=1777
    --property=PrivateDevices=yes
    --property=PrivateNetwork=yes
    --property=IPAddressDeny=any
    --property=RestrictNamespaces=user net
    --property=RestrictAddressFamilies=AF_UNIX AF_NETLINK
    --property=InaccessiblePaths=-/state -/var
    --property=MemorySwapMax=0
    --property=LimitFSIZE=33554432
    --property=DefaultDependencies=no
    --property=BindReadOnlyPaths=/run/chalkos/upgrade-store:/nix/store
    --property=BindReadOnlyPaths=/run/chalkos/upgrade-store/y-chalkd/bin/chalkd:/run/chalkos-check/chalkd
    --property=ExecPaths=/run/chalkos-check/chalkd
    --property=BindPaths=/run/chalkos/check/facts.sock:/run/chalkos-check/facts.sock
    --property=MemoryMax=512M
    --property=TimeoutStartSec=120000ms
    --property=StandardInput=file:/run/chalkos/check/input
    --property=StandardOutput=truncate:/run/chalkos/check/result
    --property=StandardError=journal
    ```

## Read

Read these sections in this order. They take about 20 minutes. Each one comes with something to
look for.

1. [Programs run from the store alone](../node/security.md#programs-run-from-the-store-alone) and
   [Units keep the capabilities they need](../node/security.md#units-keep-the-capabilities-they-need),
   2 minutes. Look for the units that get a mount namespace, and for the one that cannot.
2. [Why nodes have no shell](../../build/shell-free.md#why-nodes-have-no-shell), 2 minutes. Look
   for what the build cannot see, and for where such a program fails.
3. [What the unit leaves out](../../contribute/internals/sandbox.md#what-the-unit-leaves-out),
   [What the unit keeps](../../contribute/internals/sandbox.md#what-the-unit-keeps) and
   [Hook units](../../contribute/internals/sandbox.md#hook-units), 2 minutes. Look for the
   setting that would hide chalkd's mounts from the host, and for what a hook's sandbox sets to
   read a directory of STATE.
4. [Shared sandbox](../../reference/extension-runtime.md#shared-sandbox) and
   [Command fact sandbox](../../reference/extension-runtime.md#command-fact-sandbox), 3 minutes.
   Look for what hides the credentials of the node's services, and for what a command fact still
   reads as root.
5. [Check environment](../../reference/extension-runtime.md#check-environment) and
   [Sandbox and limits](../../reference/extension-runtime.md#sandbox), 3 minutes. Look for the
   namespaces a check may create, and for what keeps a renderer from filling `/run`.
6. [Declare it in the image](../../build/write-a-hook.md#declare-it-in-the-image), 2 minutes.
   Look for the default of `sandbox`, and for why `leader-transfer` widens it.
7. [The run gets a sandbox of its own](../../build/add-a-diagnostic.md#the-run-gets-a-sandbox-of-its-own),
   2 minutes. Look for the capabilities a reader's diagnostic cannot take, and for how many
   diagnostics run at a time.
8. [Limits](../node/security.md#limits), 4 minutes. Look for the lines about chalkd, about a unit
   that runs as root without capabilities, and about a privileged container.

## In the code

A hook's unit shows how a sandbox is put together. The order of three lists is the mechanism: the
shared properties, the floor, then the settings the image gives the hook.

```go title="pkg/hook/runner/runner.go"
--8<-- "pkg/hook/runner/runner.go:order"
```

Each sandbox is built in one place, and a test beside it holds the list:

| Sandbox | Built in | Held by |
| --- | --- | --- |
| `chalkd.service`, `chalkos-config.service` | `modules/node/chalkd.nix` | `nix/checks/hardening.nix` |
| The shared list | `pkg/command/unit.go` | the tests of the five below |
| Renderers, validators, checks | `pkg/outputs/runner.go` | `TestSandboxArgs` in `pkg/outputs` |
| Command facts | `pkg/facts/sandbox.go` | `TestSandboxed` |
| Hooks | `pkg/hook/runner/runner.go` | `TestSystemdArgv` |
| Diagnostics | `pkg/diagnostics/sandbox.go` | `TestSandboxArgs` in `pkg/diagnostics` |
| Image checker | `pkg/imagecheck/sandbox.go` | `TestUnitArgs` |
| An extension's units | `lib/chalkos.nix`, `sandbox` | the extension's own tests |
| Effect commands | `pkg/effects/apply.go` | none: they have no sandbox |
| The outer ring | `modules/node/base` | `nix/checks/hardening.nix` |

## Check yourself

Answer each question before you open it.

??? question "A renderer has a bug: a crafted document makes it run a command of the attacker's choice. What does the attacker gain?"

    Little. The command runs as `chalkos-render` without capabilities, and only if it is a
    program of the store, because nothing else runs and the image has no shell. It reads the
    documents with their Secret values hashed, and neither STATE, `/var` nor anything below
    `/run/chalkos` but its `$OUT`. It has no network to send anything out. It can write wrong
    files into `$OUT`, within 16 MiB and 30 seconds, and the output's check sees them next.

??? question "A hook must read a certificate that its flavor keeps below `/state/acmedb`. Its author sets `InaccessiblePaths = [ ]` in the hook's sandbox. Does the hook read the file?"

    No. The floor does not hide STATE with `InaccessiblePaths`. It mounts an empty read-only tmpfs
    over `/state`, so the directory is absent whatever that setting holds. The author binds the
    directory back with `BindReadOnlyPaths = [ "/state/acmedb" ]`, which systemd mounts into the
    tmpfs. That is why the floor uses a tmpfs: systemd cannot bind a path below an inaccessible
    one.

??? question "An effect's `run` names a program that has a memory safety bug. Which sandbox contains it?"

    None of its own. chalkd starts the command as its child, so the program runs as root with
    every capability, in the host's mount namespace, with the few settings of `chalkd.service`.
    The outer ring still holds: the program cannot run a file it wrote or call a shell. Its
    arguments are fixed in the image, so only what the program reads by itself can reach the
    bug.

??? question "A staged image's renderer tries to send the node's config to a server on the internet during an upgrade. What stops it?"

    Three things. The checker's unit has a network namespace of its own with no interface but
    loopback, `IPAddressDeny=any`, and Unix and netlink sockets alone. The config it holds has
    hashes where the Secret values were. And its only socket to chalkd serves facts and nothing
    else.

??? question "A diagnostic of the reader role names `CAP_DAC_READ_SEARCH`, so that it can list a directory only root reads. When does its author learn that this does not work?"

    When the image builds. The capability reaches past the sandbox, because it reads every file
    whatever its mode, so only a diagnostic of the admin role may take it. The build refuses the
    declaration and names the capability and the role. On a node, chalkd would have given the
    unit exactly the capabilities the declaration names, so the build is where the rule holds.

## Homework

Each exercise stands alone and needs a checkout of chalkos and Nix. None needs a virtual machine.

### Observe: three units of one image

About 15 minutes. The image of `examples/extensions` has chalkd's unit, the unit that loads the
config at boot, and `rack-location.service`, which the example module `rack.nix` declares. Write
down, before you run anything: which of the three has `NoExecPaths`, which has
`RestrictAddressFamilies`, and which sandbox settings the example's unit has. Then evaluate their
settings, and the helper an extension starts from. Nothing is built:

```sh
cd examples/extensions
for unit in chalkd chalkos-config rack-location; do
  nix eval --json --override-input chalkos ../.. \
    .#nixosConfigurations.node-metal.config.systemd.services.$unit.serviceConfig
done
nix eval --json ../..#lib.sandbox.hardened
```

??? success "What the units hold"

    The store paths differ with the commit:

    ```text
    {"ExecStart":"/nix/store/kxzadmkp86vbl1q0d3chkdvsxmd3shnl-chalkd-0.40.0/bin/chalkd serve","LockPersonality":true,"NoNewPrivileges":true,"ProtectClock":true,"Restart":"always","RestartSec":5,"RestrictAddressFamilies":["AF_UNIX","AF_INET","AF_INET6","AF_NETLINK","AF_ALG"],"RestrictRealtime":true,"StandardError":"journal","StandardOutput":"journal","SystemCallArchitectures":"native","TimeoutStopSec":90}
    {"ExecPaths":["/nix/store"],"ExecStart":"/nix/store/kxzadmkp86vbl1q0d3chkdvsxmd3shnl-chalkd-0.40.0/bin/chalkd load-config","NoExecPaths":["/"],"RemainAfterExit":true,"Type":"oneshot"}
    {"ExecStart":"/nix/store/wh13ah96s2aa8b24wcx7pkks6f79xpd9-chalkcfg-0.40.0/bin/chalkcfg get Rack rack -o 'jsonpath={.spec.location}'","LoadCredential":["secret:/run/chalkos/credentials/rack-location"],"RemainAfterExit":true,"SetCredential":["secret:none"],"Type":"oneshot"}
    {"CapabilityBoundingSet":[""],"ExecPaths":["/nix/store"],"LockPersonality":true,"MemoryDenyWriteExecute":true,"NoExecPaths":["/"],"NoNewPrivileges":true,"PrivateDevices":true,"PrivateTmp":true,"ProtectClock":true,"ProtectControlGroups":true,"ProtectHome":true,"ProtectHostname":true,"ProtectKernelLogs":true,"ProtectKernelModules":true,"ProtectKernelTunables":true,"ProtectSystem":"strict","RestrictAddressFamilies":["AF_UNIX"],"RestrictNamespaces":true,"RestrictRealtime":true,"RestrictSUIDSGID":true,"SystemCallArchitectures":"native","SystemCallFilter":["@system-service"]}
    ```

    chalkd's unit has no setting that needs a mount namespace, so it has no `NoExecPaths`.
    `chalkos-config.service` runs `chalkd load-config` once at boot. It keeps every capability
    and gets a mount namespace in which only the store runs programs. The example's unit has no
    sandbox setting at all: it runs as root with every capability, and its `chalkos.kinds` alone
    gave it the two credential lines. Merging `chalkosLib.sandbox.hardened` into its `serviceConfig`
    would give it the last line.

### Read: two runners

About 30 minutes. Read `pkg/command/unit.go`, then `pkg/outputs/runner.go`, and answer:

1. Why does the shared list hide `/run/chalkos` with a tmpfs and `/run/credentials` with nothing?
2. A hook's unit is started with `--pipe --wait`, and a renderer's is not. Why, and how does
   chalkd get a renderer's report then?
3. A check of an nftables ruleset runs `unshare --map-root-user --net nft --check`. Which three
   properties allow that, and what does it reach?
4. `outputs.Direct` runs a program with no unit. Who uses it, and how does it keep a check from
   writing `$OUT`?

??? success "Answers"

    1. A unit must bind one path below `/run/chalkos` back, such as a renderer's `$OUT`, and
       systemd cannot bind a path below an `InaccessiblePaths=` path. systemd already hides
       `/run/credentials` from every unit with a mount namespace and shows a unit its own
       credentials there. A property would hide those from the unit too.
    2. Renders at boot run before the system bus is up, so `systemd-run` uses the manager's
       private socket, and it cannot follow a unit over that socket. The unit is a oneshot, whose
       start job ends with the program. Standard input comes from a file, and a report goes to a
       file of mode 0600 that systemd opens before the unit changes its user.
    3. `SystemCallFilter=@system-service` includes `unshare` and `setns`.
       `RestrictNamespaces=user net` allows those two kinds of namespace and no other.
       `RestrictAddressFamilies=AF_UNIX AF_NETLINK` lets the check talk netlink. It reaches the
       empty network namespace it created, and the kernel's nf_tables there, which loads the
       modules a ruleset uses.
    4. The image's build, its tests and the image checker, which already runs inside a unit.
       `Direct` removes the write permission from `$OUT` and everything below it while a program
       that may not write runs, and restores the modes afterwards. Its comment says what that
       does not stop: root, or a program that restores the permission itself.

### Change: widen a hook

About 20 minutes. `TestSystemdArgv` in `pkg/hook/runner/runner_test.go` holds the whole command
line of one hook call. Give the hook of `program()` two more sandbox settings, as its image would:

```go
"CapabilityBoundingSet":   []any{"CAP_NET_ADMIN"},
"PrivateTmp":              false,
```

Predict where the two properties land in the command line, and add them to `want` in the test.
Then answer: which capabilities does the unit hold, and is its `/tmp` private? Run the test:

```sh
nix develop --command go test ./pkg/hook/runner
```

The exercise is done when the test passes with your two lines.

??? note "A hint"

    `argv` sorts the settings by name. A wrong prediction fails the test and prints both command
    lines, the real one first.

??? success "The two lines"

    Both land after the floor, among the hook's settings in the order of their names:

    ```go
    want = append(want,
    	"--property=CapabilityBoundingSet=CAP_NET_ADMIN",
    	"--property=MemoryMax=268435456",
    	"--property=PrivateNetwork=no",
    	"--property=PrivateTmp=no",
    	"--property=RestrictAddressFamilies=AF_UNIX AF_INET",
    ```

    ```text
    ok  	github.com/chalkos-dev/chalkos/pkg/hook/runner	0.007s
    ```

    The command line now sets `CapabilityBoundingSet` twice and `PrivateTmp` twice. The floor's
    empty assignment resets the bounding set and the later one adds to it, so the unit holds
    `CAP_NET_ADMIN` alone. A later bool replaces an earlier one, so the unit shares the host's
    `/tmp`. The floor is a default that an image widens on purpose. It is no limit on the image.

## Next

- [Secure Boot and TPM sealing](secure-boot-and-tpm-sealing.md) is the deep dive on what the
  outer ring rests on: the keys that sign an image and its module policy.
- [How chalkos is tested](how-chalkos-is-tested.md) is the deep dive on the checks that hold
  these lists, among them `nix/checks/hardening.nix`.
- [Write a hook](../../build/write-a-hook.md) and
  [Add a diagnostic](../../build/add-a-diagnostic.md) are the guides for the two programs whose
  sandbox an author shapes.
