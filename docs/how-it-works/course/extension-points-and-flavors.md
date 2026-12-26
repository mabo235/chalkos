---
title: "Extension points and flavors"
description: "Chapter 8 of the course: where an image extends chalkos, and how a flavor uses each point"
---

# Extension points and flavors

Chapter 8 of [the course](../index.md), and the last one. It takes about 45 minutes: 15 for this
page and 30 for its readings. The homework is optional.

## The problem

A database, a Kubernetes node and a router differ in what matters to a cluster: the config they
take, the services they run, and which node may go down while the others carry on. chalkd,
chalkctl and the engine know none of it. No program of chalkos names a database or a kubelet, and
every image runs the same chalkd. Yet the run of chapter 7 moved a leader away before it rebooted
a node.

That knowledge enters somewhere. This chapter shows where it enters, who calls it and when, and
what keeps an extension's mistake from reaching a node. The Kubernetes and router flavors are built
from these points alone.

## The picture

Everything an image adds to chalkos is an option of its NixOS modules. Five ideas connect the
options:

- An extension is a module, and its results are files of the image. The build turns the options
  into the kinds' schemas, `/etc/chalkos/hooks.json`, `/etc/chalkos/orchestration.json` and
  `/etc/chalkos/secrets.json`. The programs of the base read these files and call the programs
  they name. They link no code of an extension.
- Each extension point has one caller and one moment. The config pipeline calls five of them at a
  delivery. chalkd runs five on the node. The engine reads three from the image.
- The base uses its own extension points. chalkos declares its kinds, the outputs `networkd` and
  `chrony` and their effects with the options a flavor uses.
- A flavor is the extension that names itself. One module sets `chalkos.flavor`, declares hooks
  and an orchestration descriptor, and an image carries one flavor at most.
- A program that an extension brings runs in a sandbox, and a mistake surfaces before a node
  changes: at evaluation, at the image's build, in the image's tests, or in the check a delivery
  passes first.

Choose a part to read what it is, which option declares it, who calls it, and what chalkos-k8s
and chalkos-router put there.

<figure class="course-figure" id="fig-points">
--8<-- "docs/how-it-works/course/figures/extension-points.svg"
<figcaption>The base and its extension points. A dotted frame groups the points one part of the base calls.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-points" markdown>

Engine { data-part="engine" data-lit="f-read f-api descriptor operations materials" }
:   Plans and runs upgrades, reboots and deliveries, inside chalkctl and the chalkos controller.
    It reads a flavor's descriptor and hook table from the image's files and follows them. It
    holds no rule of any flavor.
    [Runs from a descriptor](../node/upgrades.md#runs-from-a-descriptor) describes what it does
    with them.

chalkd { data-part="chalkd" data-lit="f-run f-hooks hooks delivery-check health diagnostics status" }
:   Serves the node API and the hook service, and decides whether a boot is healthy. It reads the
    flavor's name from `/etc/chalkos/flavor` and reports it. Every image runs the same chalkd.
    [An image carries the base and at most one flavor](../node/architecture.md#an-image-carries-the-base-and-at-most-one-flavor)
    says what that leaves to a flavor.

Config pipeline { data-part="pipeline" data-lit="f-pipeline kinds rules outputs effects units" }
:   The part of chalkd that checks a delivery and applies it, which chapter 5 follows. Schemas,
    rules, validators and outputs can each refuse a delivery before it changes anything. Effects
    and units act once it is applied.
    [The config pipeline](../node/config-pipeline.md) describes every stage.

Kinds { data-part="kinds" data-lit="pipeline f-pipeline" }
:   `chalkos.kinds.<Name>` declares a config kind: its API group, its version and the options of
    its `spec`. The build converts the options into a JSON Schema that travels with the image, and
    chalkctl and chalkd check every document against it.
    [chalkos-k8s](https://k8s.chalkos.dev/reference/kinds/) adds seven kinds, such as `Cluster`
    and `Node`. [chalkos-router](https://router.chalkos.dev/how-it-works/overview/) adds a kind
    for each feature, such as `FirewallZone` and `VRF`.

Rules and facts { data-part="rules" data-lit="pipeline f-pipeline kinds" }
:   A rule is a CEL expression that holds for every change a node accepts, declared on a field
    with `chalkosLib.mkOption` or on a kind with `rules` and `specRules`. `chalkos.facts` names
    what a rule reads of the node, from a file or a command. chalkctl runs the rules that read no
    facts, and the node runs every rule. chalkos-k8s keeps the settings a node registered with,
    such as its labels, once the node holds Kubernetes materials, with rules that read the fact
    `materials`. chalkos-router declares what must not repeat, such as two zones for one
    interface.

Outputs { data-part="outputs" data-lit="pipeline f-pipeline kinds" }
:   `chalkos.outputs.<name>` names a renderer and a check. The renderer writes a service's files
    from the node's documents, and chalkd runs both before a delivery changes anything and again
    at boot. A program of `chalkos.validators` runs before the renderers, for what no schema or
    rule sees. chalkos-k8s renders the output `k8s-cluster`, which its units read. chalkos-router
    renders nearly every feature, such as `router-nftables` and `frr`, and its renderers refuse
    what spans documents.

Effects { data-part="effects" data-lit="pipeline f-pipeline outputs units" }
:   `chalkos.effects.<name>` says what a delivery does to units once it is applied. An effect is
    due when one of its outputs changed, when the documents of one of its kinds changed, or when
    its `when` holds. It reloads units, runs a command and restarts units. chalkos-k8s restarts
    its agent when `k8s-cluster` changes. chalkos-router reloads `router-firewall.service` when
    `router-nftables` changes.

Units { data-part="units" data-lit="pipeline f-pipeline effects materials" }
:   A flavor's lasting work runs in its own systemd units, from its own binary. A unit lists the
    kinds it reads in `systemd.services.<unit>.chalkos.kinds`, and `chalkos.secrets.grantTo` gives
    it materials as systemd credentials. A grant never restarts a unit. An effect does.
    chalkos-k8s runs an agent, `k8s-agent.service`, beside the kubelet. chalkos-router has no
    agent: its units load the firewall and run FRR.

Hooks { data-part="hooks" data-lit="chalkd f-hooks engine f-api descriptor" }
:   A hook is a step that a flavor writes itself: a gate, an action, facts, a health check or a
    plan. `chalkos.hooks.<name>` names its program, built with `pkg/hook`, and the role a caller
    needs. The image's build asks the program to describe its hooks and writes the hook table.
    chalkd runs each call in a transient unit, after it checked the caller's role. The hooks of
    chalkos-k8s are thin clients of its agent's socket. Those of chalkos-router read FRR through
    `vtysh`.

Delivery check { data-part="delivery-check" data-lit="chalkd f-hooks hooks pipeline" }
:   `chalkos.nodeHooks.deliveryCheck` names the one hook chalkd calls itself before a delivery
    changes the node. `OK` lets the delivery go on, `DENIED` refuses it with the hook's reason,
    and `RETRY` refuses it as busy, so chalkctl delivers again after the delay. chalkos-k8s
    declares one, `check-delivery`. chalkos-router declares none.

Boot health { data-part="health" data-lit="chalkd f-hooks hooks units" }
:   The health check of chapter 7 takes two additions. `chalkos.upgrade.healthUnits` names units
    a boot needs active, and the descriptor's `health.node` names hooks that chalkd asks last. A
    hook that answers `DENIED` fails the boot at once, and the node falls back. chalkos-k8s names
    `k8s-agent.service`, `k8s-prepare.service` and the hook `node-health`. chalkos-router adds
    nothing: a router's boot is healthy whatever its BGP sessions do.

Diagnostics { data-part="diagnostics" data-lit="chalkd f-hooks" }
:   `chalkos.diagnostics.<name>` declares a read-only command with typed parameters, which
    `chalkctl node diag` runs. chalkd checks the caller's role and each argument, then runs the
    command in a transient unit under a dynamic user. The base declares ten of them, such as
    `ping` and `routes`. chalkos-k8s adds `k8s-registry`.
    [chalkos-router](https://router.chalkos.dev/reference/operations/) adds one for most
    features, such as `bgp-summary` and `nat64-sessions`.

Status { data-part="status" data-lit="chalkd f-hooks hooks descriptor" }
:   The descriptor's `status.hook` names a read hook whose facts become the flavor's section of
    `chalkctl status` and its tab on the console. `chalkos.certificates` and `chalkos.trusts` add
    a service's certificates and trusted keys to the node's status. Both flavors name a status
    hook, and chalkos-k8s also reports the API server's certificate.

Orchestration descriptor { data-part="descriptor" data-lit="engine f-read hooks" }
:   `chalkos.orchestration` tells the engine how a flavor's nodes change: roles, waves, the gates
    and actions of each phase, and the cluster's health. The image's build checks it against the
    hooks and writes `/etc/chalkos/orchestration.json`.
    [chalkos-k8s](https://k8s.chalkos.dev/how-it-works/upgrades/) changes its control planes
    first, one at a time, behind the gate `etcd-quorum`. chalkos-router changes one router at a
    time, once the gate `peer-carries` says another router carries its routes.

Operations and rotations { data-part="operations" data-lit="engine f-read descriptor hooks materials" }
:   Both are parts of the descriptor. An operation is a chalkctl command the flavor adds from
    hook calls, under the names of `commands.names`. `rotations.<target>` says what
    `chalkctl rotate` does in each phase of a rotation of a material.
    [chalkos-k8s](https://k8s.chalkos.dev/reference/operations/) adds `chalkctl k8s kubeconfig`
    and commands for etcd, and rotations of its CAs and keys. chalkos-router adds
    `chalkctl router routes` and `release-hold`, and no rotation.

Materials { data-part="materials" data-lit="engine f-read units" }
:   `chalkos.secrets` declares the CAs, keys and random values a flavor's clusters hold, the
    certificates issued from them for each node, and which nodes receive what.
    `chalkctl secrets sync` generates each material once for a cluster, in the secrets file, and
    chalkctl delivers each node its share with the node's config. chalkos-k8s declares four CAs,
    the service-account key and the encryption key. chalkos-router declares none.

Tests { data-part="tests" data-lit="kinds rules outputs effects descriptor hooks" }
:   `chalkos.tests.<name>` is a config and what the image makes of it: the files its outputs
    render, its refusals and its effects. `chalkosLib.simulation` adds scenarios that run the
    engine over the image's descriptor, as in chapter 7. `nix flake check` runs both in the Nix
    sandbox, without a node. Both flavors test their refusals and simulate their descriptors.

chalkctl plugin { data-part="plugin" data-lit="engine" }
:   A flavor may add Go code to chalkctl: an SDK flavor against `pkg/sdk/flavor`, and a plugin
    with compiled commands, built into a chalkctl of the flavor's own. Nothing in a run needs
    one. Neither chalkos-k8s nor chalkos-router has a plugin, and the stock chalkctl drives both.

</div>

### A flavor in one upgrade

The trail of chapter 7 again, by who calls what. `acmedb` is the example database flavor of
chalkos's tests, with three voters of which `db-2` leads. Step through the upgrade of `db-2`.
Before each step, name the part that acts next. Two lines of the figure change as you go: the
element of the descriptor the engine used last, and the hook that answered last.

<figure class="course-figure" id="fig-run">
--8<-- "docs/how-it-works/course/figures/extension-points.svg"
<figcaption>The same figure, lit by what one upgrade of an acmedb node touches.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-run" markdown>

1. `chalkctl upgrade` reads the descriptor and the hook table of the image the nodes get. Both
   are files of the image, so the engine plans before any node runs it.
   { data-lit="engine f-read descriptor" data-text="descriptor-note='orchestration.json of acmedb-2'" }
2. The engine calls the hook `facts` on every node, through the node API. chalkd checks the
   caller's role, starts the hook program in a transient unit and returns its answer. The
   descriptor's `roles` turn the answers into roles: `db-2` is a voter and the leader.
   { data-lit="engine f-api chalkd f-hooks hooks descriptor" data-text="descriptor-note='roles: voter and leader' hooks-note='facts on db-2: member, leader'" }
3. `order` makes the waves from the roles: the voters that do not lead, one at a time, then the
   leader. The first three lines of the trail are this plan.
   { data-lit="engine descriptor" data-text="descriptor-note='order: db-1, db-3, then db-2'" }
4. Before the first wave and after each one, the cluster must stay healthy for the `settle` time
   of 1 minute. The hook `health` answers for the cluster, on any voter.
   { data-lit="engine f-api chalkd f-hooks hooks descriptor" data-text="descriptor-note='health: settle 1m' hooks-note='health on a voter: OK'" }
5. The last wave reaches `db-2`. chalkd writes the new image, and the image checks the node's
   config for itself before chalkd stages it: its schemas, its rules with the node's facts, and
   every output's renderer and check. A flavor's kinds and renderers refuse here, while the old
   image still runs.
   { data-lit="engine f-api chalkd f-run pipeline f-pipeline kinds rules outputs" }
6. The phase `beforeReboot` starts with its gate. The engine picks another voter, `db-1`, and
   asks its hook `quorum` whether the cluster can spare `db-2`. A gate calls a read hook, so the
   engine may ask as often as it needs.
   { data-lit="engine descriptor f-api chalkd f-hooks hooks" data-text="descriptor-note='beforeReboot: the gate quorum' hooks-note='quorum on db-1: OK'" }
7. The phase's actions run on `db-2`. `leader-transfer` runs only for a leader, and answers
   `RETRY` while the lead moves and `OK` once it has. `drain` follows. Both are write hooks: the
   call carries the run's fencing token, and chalkd keeps the final answer of the step.
   { data-lit="engine descriptor f-api chalkd f-hooks hooks" data-text="descriptor-note='beforeReboot: two actions' hooks-note='leader-transfer, then drain: OK'" }
8. The engine activates the image and reboots `db-2`. The trial boot and the fallback are the
   base's alone. At boot, `chalkos-config.service` renders the new image's outputs before
   services start. chalkd's health check also waits for the units and asks the node health hooks
   that a flavor declares.
   { data-lit="engine f-api chalkd f-run pipeline f-pipeline outputs units f-hooks health" }
9. `db-2` runs the new image and is found healthy. The phase `afterReboot` releases it with the
   action `uncordon`. The action is marked `completion`, so the engine also runs it when the hold
   before a reboot fails halfway, and the node does not stay drained.
   { data-lit="engine descriptor f-api chalkd f-hooks hooks" data-text="descriptor-note='afterReboot: uncordon' hooks-note='uncordon on db-2: OK'" }
10. The cluster's health settles once more, and the run ends. Every line of the trail came from
    a step of the base, an element of the descriptor or a hook's answer.
    { data-lit="engine descriptor hooks" data-text="descriptor-note='health: settle 1m' hooks-note='health on a voter: OK'" }

</div>

The flavor decided when `db-2` went down and what happened around it. Staging, the trial boot,
the fallback, fencing and the run's record stayed the base's, the same for every flavor.

## Read

Read these sections in this order. They take about 30 minutes. Each one comes with something to
look for.

1. [An image carries the base and at most one flavor](../node/architecture.md#an-image-carries-the-base-and-at-most-one-flavor),
   2 minutes. Look for where a flavor's work that holds state between deliveries runs.
2. [How an extension fits together](../../build/index.md#how-an-extension-fits-together),
   3 minutes. Look for the parts that chalkctl runs too, and for the ones that can refuse a
   delivery.
3. [What a hook is](../../build/write-a-hook.md#what-a-hook-is) and
   [The protocol](../../build/write-a-hook.md#the-protocol), 4 minutes. Look for what a write hook
   carries that a read hook does not, and for what `peer` tells a hook.
4. [Declare the hooks and the descriptor](../../build/orchestrate-a-flavor.md#declare-the-hooks-and-the-descriptor)
   and the two sections after it, 5 minutes. Look for the mistakes that fail the evaluation and
   those that fail the image's build.
5. [Runs from a descriptor](../node/upgrades.md#runs-from-a-descriptor), 8 minutes. Look for the
   descriptor a reboot follows, and for what `DENIED` means from a gate and from an action.
6. [What a flavor is made of](../../build/write-a-flavor.md#what-a-flavor-is-made-of) and
   [The flavor's part on the node](../../contribute/internals/flavors.md#the-flavors-part-on-the-node),
   2 minutes. Look for the option behind each need of a flavor.
7. [Declare managed materials](../../build/materials.md#declare-managed-materials), 3 minutes.
   Look for who generates a material, and for what is never stored in the secrets file.
8. [Test orchestration](../../build/test-an-extension.md#test-orchestration), 4 minutes. Look for
   what a scenario scripts and what it leaves to the real engine.

## In the code

One module of the examples declares a kind with a rule, a fact, an effect and a unit that is
granted the kind. It is an extension without a flavor:

```nix title="examples/extensions/rack.nix"
--8<-- "examples/extensions/rack.nix"
```

Each option has a declaration in `modules/node` and a Go package that reads its result:

| Extension point | Option declared in | Read or run by |
| --- | --- | --- |
| Kinds, rules and facts | `modules/node/kinds` | `pkg/schema`, `pkg/rules`, `pkg/facts` |
| Validators, outputs and effects | `modules/node/runtime` | `pkg/check`, `pkg/outputs`, `pkg/effects` |
| Grants and materials | `modules/node/runtime/grants.nix`, `modules/node/secrets.nix` | `pkg/materials`, `pkg/chalkd` |
| Hooks and the delivery check | `modules/node/orchestration.nix` | `pkg/hook`, `pkg/hook/runner`, `pkg/chalkd/hooks.go` |
| The descriptor | `modules/node/orchestration.nix` | `pkg/orchestration`, `pkg/sdk/engine/descriptorpolicy.go` |
| Operations and rotations | `modules/node/orchestration.nix` | `pkg/sdk/operation`, `pkg/sdk/rotation` |
| Boot health | `modules/node/upgrade.nix` | `pkg/chalkd/health.go` |
| Diagnostics and status | `modules/node/diagnostics.nix`, `modules/node/status-files.nix` | `pkg/diagnostics`, `pkg/statusview` |
| Tests | `modules/node/runtime/tests.nix` | `pkg/check`, `pkg/sdk/sim` |
| chalkctl plugin | none: it is Go code | `pkg/sdk/flavor`, `pkg/chalkctl/flavor` |

[Flavors](../../contribute/internals/flavors.md) maps a flavor's Go side to the code, and
[Extension API](../../reference/extension-api.md) lists every option.

## Check yourself

Answer each question before you open it.

??? question "A renderer of a new image has a bug and refuses the config every node runs. An operator starts the upgrade. How far does the first node get?"

    Not to a reboot. chalkd writes the store into the inactive slot and then runs the new image's
    own check from that store, which renders every output. The renderer refuses, so chalkd
    removes the UKI and leaves the slot retired. The node keeps booting the image it runs, and
    the run fails at its first node. A config test of the image with that config would have
    failed `nix flake check` before anyone signed the image.

??? question "`leader-transfer` on `db-2` answers `OK`. The operator's machine loses power before chalkctl saves the step, and the run is resumed. Does the lead move a second time?"

    No. The step has the same name in the resumed run, and chalkd keeps the final answer of a
    write hook by run and step, for 7 days. The node replays the kept answer and does not start
    the program. An answer of `RETRY` is not kept, so the next call runs the hook again. That is
    why an action first looks whether its work is done.

??? question "Two of three acmedb nodes run a new image whose descriptor adds a gate. The upgrade is stopped there, and the operator runs `chalkctl node reboot db-3`. What happens?"

    chalkctl refuses the reboot. A reboot follows the descriptor that the flavor's nodes run, and
    the nodes of this cluster run two. The error names each descriptor's digest with its nodes
    and asks to finish the upgrade first. An upgrade is not refused, because it follows the
    descriptor of the images the nodes get.

??? question "A descriptor passes the argument `exclude` to the hook `quorum`, which takes `excluding`. When does the author learn of it?"

    When the image builds. Nix checks a hook's name at evaluation, because a step names its hook
    through an attribute. The arguments are known only to the hook program. The image's build
    runs the program's description in the build sandbox, checks every step against it, and fails
    with the option's name and the argument the hook takes.

??? question "An image declares a kind, an output and an effect, and no flavor. How does `chalkctl upgrade` order three of its nodes?"

    In batches by name, of the size `--max-unavailable` gives, with no holds and no gates. Without
    a flavor there is no descriptor and no hook, so no node has a role. Each node is still staged,
    booted on trial and found healthy by the base, and its extension's schemas, rules and
    renderers still check its config before the image is staged.

## Homework

Each exercise stands alone and needs a checkout of chalkos and Nix. None needs a virtual machine.

### Observe: the base through its own extension points

About 15 minutes. The image of `examples/extensions` has the base, the modules `rack.nix` and
`hardware.nix`, and no flavor. Write down, before you run anything: which of its kinds, facts,
outputs, effects, hooks and diagnostics exist at all, and which of them the base declares. Then
evaluate the options. Nothing is built:

```sh
cd examples/extensions
for option in kinds facts outputs effects hooks diagnostics; do
  nix eval --json --override-input chalkos ../.. \
    .#nixosConfigurations.node-metal.config.chalkos.$option --apply builtins.attrNames
done
nix eval --json --override-input chalkos ../.. \
  .#nixosConfigurations.node-metal.config.chalkos.effects.rack-location
```

??? success "What the options hold"

    ```text
    ["Endpoint","Hardware","Host","Mirror","Rack","Registry","Secret","SystemDisk","TimeSync","Volume"]
    ["disks","fallback","materials","rackSurvey","recorded"]
    ["chrony","hardware","networkd"]
    ["chrony","chrony-dhcp","hardware-info","links","networkd","rack-location"]
    []
    ["addresses","dns-query","ip-rules","links","neighbours","nft-ruleset","ping","route-get","routes","tcp-connect"]
    {"after":[],"hint":null,"kinds":["Rack"],"outputs":[],"reload":[],"restart":["rack-location.service"],"run":null,"start":false,"waitFor":null,"when":null}
    ```

    The two modules add the kinds `Rack` and `Hardware`, the fact `rackSurvey`, the output
    `hardware` and the effects `hardware-info` and `rack-location`. Everything else is the
    base's, declared with the same options. The image has no hooks, because it has no flavor.
    The last line is what `chalkosLib.restartOn` made of the module's one line.

### Read: follow one hook call

About 30 minutes. Read `runHookOf` in `pkg/chalkd/hooks.go`, then `hookresults.go` beside it, and
answer:

1. In which order does chalkd check a call of a write hook before the program starts?
2. Where does a node keep the answer of a write hook, and for how long?
3. A delivery is changing the node when a write hook is called. What does the caller get, and
   what is recorded?
4. Which hooks may the console run, and why only those?

??? success "Answers"

    1. The hook is in the image's hook table. The caller's role allows the hook's role. The
       caller is not the console. The run and step make a valid key. The call's fencing token is
       still current. No other call holds the step, and no result is recorded for it. The
       arguments match the hook's schema. Last, chalkd takes the node's change lock.
    2. On STATE, below `hooks/results`, in a directory for each run and a file for each step, for
       7 days (`hookResultsKept`).
    3. `RESULT_RETRY` after 5 seconds, with the message `the node is busy with` and the change's
       name. Nothing is recorded, because chalkd records only an answer other than `RETRY`.
    4. Read hooks. The console's calls carry no fencing token, so `runHookOf` refuses a write
       hook from the console.

### Change: give acmedb a ready gate

About 75 minutes. This is the capstone of the course. It adds a hook to a flavor, puts it into the
descriptor and proves the result with the simulator of chapter 7.

acmedb reboots its next voter as soon as the one before is found healthy. A voter fresh from
its boot may still lag behind the leader, and the cluster then runs on one current voter. Give the
test flavor a read hook `caught-up` and make it the gate of the phase `ready`, which the engine
asks after a reboot and before it releases the node.

Work on copies, in a directory of their own:

```sh
mkdir /tmp/capstone
cp -r pkg/sdk/sim/testdata/acmedb pkg/sdk/sim/testdata/db.yaml /tmp/capstone/
```

1. Add `caught-up` to `/tmp/capstone/acmedb/hooks.json`. Decide its effect, its role and the
   reason it may deny with.
2. Add the phase `ready` with the gate to `/tmp/capstone/acmedb/orchestration.json`, with a
   `timeout` of 2 minutes.
3. Write `/tmp/capstone/caught-up.yaml`: the upgrade of chapter 7's three voters, in which
   `caught-up` on `db-1` answers `RETRY` twice and then `OK`. Predict where the gate's lines
   stand in the trail, relative to `found healthy` and to `uncordon`. Then run it with a golden
   file, as in chapter 7.
4. Add expectations that pin what you saw: how often the gate was asked on `db-1`, that `db-3`
   went down only after the gate passed, and how the run ended. Run the scenario again without
   `-update`.
5. Write a second scenario, `behind.yaml`, in which `caught-up` on `db-3` always answers
   `DENIED`. Predict which nodes reboot, which node stays held, and what the leader runs at the
   end. Pin it with expectations too.

The first command writes the golden files of every scenario in the directory. The second checks
the trails and the expectations:

```sh
nix develop --command go test ./pkg/sdk/sim/cmd -run TestChalksim -update -args run /tmp/capstone
nix develop --command go test ./pkg/sdk/sim/cmd -run TestChalksim -args run /tmp/capstone
```

The exercise is done when the second command passes for both scenarios.

??? note "A hint for the hook table"

    Copy the entry of `quorum`, which is a read hook of the reader role that may deny with
    `LAGGING`. The new hook takes no arguments, so its `args` are an object without properties,
    as those of `drain` are. A scenario that scripts a hook the table lacks fails with
    `no hook "caught-up" in the bundles`.

??? note "A hint for the scenario"

    Start from `pkg/sdk/sim/testdata/upgrade.yaml` and drop its `health` and `expect`. An answer
    with a delay and a message is written `"RETRY 5s behind by 2 MiB"`.
    [Simulation files](../../reference/simulation.md#expectations) lists the expectations.

??? success "One solution"

    The gate in the descriptor, before `afterReboot`:

    ```json
    "ready": {
      "gates": [{"hook": "caught-up", "on": "target"}],
      "timeout": "2m"
    },
    ```

    The scripted answers and the expectations of `caught-up.yaml`:

    ```yaml
    hooks:
      - {hook: caught-up, on: db-1, answers: ["RETRY 5s behind by 2 MiB", "RETRY 5s behind by 1 MiB", OK]}
    golden: caught-up.golden
    expect:
      - called: {hook: caught-up, on: db-1, times: 3, after: reboot db-1}
      - order: [reboot db-1, "hook caught-up on db-1: OK", hook uncordon on db-1, reboot db-3]
      - rebooted: [db-1, db-2, db-3]
      - released: [db-1, db-2, db-3]
      - run: {name: upgrade, state: Succeeded}
    ```

    The trail of `db-1` after its reboot:

    ```text
    db-1: rebooting into acmedb-2
    db-1: ready gate caught-up on db-1: RETRY 5s "behind by 2 MiB"
    db-1: caught-up on db-1 answered RETRY 5s: behind by 2 MiB
    db-1: ready gate caught-up on db-1: RETRY 5s "behind by 1 MiB"
    db-1: caught-up on db-1 answered RETRY 5s: behind by 1 MiB
    db-1: ready gate caught-up on db-1: OK ""
    db-1: runs acmedb-2, found healthy
    db-1: afterReboot action uncordon on db-1: OK ""
    ```

    The engine asks the ready gate before it reports the node healthy and before it releases it.
    In `behind.yaml` the gate never passes, and the run ends at `db-3`:

    ```text
    db-3: ready gate caught-up on db-3: DENIED acmedb/LAGGING "db-3 is behind by 4 MiB"
    db-3: caught-up on db-3 denied it: acmedb/LAGGING: db-3 is behind by 4 MiB
    run Failed: waiting for db-3's ready gate: its ready gates did not pass within 2m0s: db-3: deadline_exceeded: context deadline exceeded; it stays held by its flavor; run the command again to wait for it and release it
    ```

    ```yaml
    expect:
      - called: {hook: caught-up, on: db-3, result: DENIED}
      - notCalled: {hook: uncordon, on: db-3}
      - notRebooted: [db-2]
      - released: [db-1]
      - run: {name: upgrade, state: Failed}
    ```

    `db-1` and `db-3` rebooted. `db-3` keeps the new image and stays drained, because a node that
    is not ready is not released. The leader `db-2` was never touched, so the cluster still has
    two voters that serve. A gate that answers `DENIED` is asked again until the phase's `timeout`,
    and then the node fails.

## Next

The course ends here. Two flavors are built on these points, and each explains itself on its own
site:

- [The course on chalkos-k8s](https://k8s.chalkos.dev/how-it-works/#the-course) follows a flavor
  with an agent, materials and rotations. Its first chapter fills in this chapter's figure for
  that flavor.
- [How a router works](https://router.chalkos.dev/how-it-works/overview/) explains chalkos-router,
  a flavor from kinds, outputs, effects and hooks alone.

To go deeper from here:

- [Sandboxes on a node](sandboxes-on-a-node.md) is the deep dive on what confines each program
  an extension brings.
- [How chalkos is tested](how-chalkos-is-tested.md) is the deep dive on the layers of tests and
  on which one catches which mistake.
- [Orchestration descriptor](../../reference/orchestration.md) lists every element, with plan
  hooks, bootstrap and join.
- [Rotations in a flavor](../../build/flavor-rotations.md) covers the phases of a rotation and
  its finish guards.
- [chalkctl's plugins](../../contribute/internals/flavors.md#chalkctls-plugins) covers the Go
  side that neither flavor needs.
- [Write a flavor out of tree](../../build/write-a-flavor.md) builds a flavor in a repository of
  its own.
