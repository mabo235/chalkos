---
title: "A delivery from end to end"
description: "Chapter 5 of the course: how a node takes a config through schemas, rules, outputs and effects"
---

# A delivery from end to end

Chapter 5 of [the course](../index.md). It takes about 35 minutes: 15 for this page and 20 for
its readings. The homework is optional.

## The problem

A node's config changes while the node serves. Nobody can log in to repair a file that a bad
config broke, and a config that takes the network down also takes away the way to deliver its
fix. A delivery therefore has to meet three demands. A mistake is refused before anything on the
node changes. A delivery that passes changes the node in a fixed order, so a failure part way
leaves a state that the next delivery can finish. The config survives every reboot, including a
fallback to the image before.

## The picture

A delivery is one call that carries a node's whole set of documents. chalkd first checks the set
and then changes the node. Five ideas carry the mechanism:

- Four checks run in a row: the schemas, the change rules, the validators, and the renderers with
  their checks. Each needs more of the node than the one before. A refusal in any of them leaves
  the node's config, files and units as they were.
- chalkctl runs the checks it can before it sends anything. It has the image's schemas, but not
  the node's facts or the image's programs. The node runs every check, whatever the client did.
- An output is a directory of files that a renderer writes from the documents. The renderers write
  into a staging directory, so the last check reads the files the services would get.
- The write of the config slot on STATE is the point of no return. One rename replaces the slot.
  From then on the node runs the delivered config, and a later failure leaves work to finish,
  never a config to take back.
- An effect acts on the units that read what changed, and on no others.

The example is the image of `examples/extensions` and its node `server1`. The image adds two
kinds. A `Rack` document says where the node is mounted, and a change rule compares it with the
fact `rackSurvey`, the result of a survey that ran on the node. A `Hardware` document names the
server's vendor, model and asset tag. The image declares an output for it:

```nix title="examples/extensions/hardware.nix"
--8<-- "examples/extensions/hardware.nix:output"
```

The effect `hardware-info` restarts `hardware-info.service` when the files of that output change.

<figure class="course-figure" id="fig-delivery">
--8<-- "docs/how-it-works/course/figures/delivery-pipeline.svg"
<figcaption>A delivery to the node server1. The checks on the left can refuse it. The changes on the right follow in a fixed order.</figcaption>
</figure>

Step through a delivery that changes the node's asset tag from `HL-0001` to `HL-0042`. At each
step, ask what the node holds if the delivery stops there.

<div class="course-steps" data-figure="fig-delivery" markdown>

1. The operator changes `assetTag` in `nodes/server1.yaml` and runs `chalkctl config apply`.
   chalkctl asks the node for its image's contract and for the config it keeps. It checks the
   files against the schemas and runs the change rules that read no facts. A misspelt field stops
   here, and nothing reaches the node.
   { data-lit="chalkctl documents" }
2. chalkctl sends the whole set in one ApplyConfig call. chalkd checks the set against the schemas
   again and fills in their defaults. It refuses an invalid set as a whole, so no client can make
   a node keep config its image does not accept.
   { data-set="schemas=trusted" data-lit="f-send" }
3. chalkd evaluates every change rule against the new set, the running config and the node's
   facts. The `Rack` rule reads `rackSurvey`. The survey found the node at `rack-a/u12`, as the
   document says, so the rule passes. A location that the survey contradicts stops here.
   { data-set="rules=trusted" data-lit="facts" }
4. chalkd runs the image's validators in the renderers' sandbox. A validator is a program of the
   image that reports what it refuses in the set. This image declares none. A validator that
   reports a refusal, or fails, stops the delivery here.
   { data-set="validators=trusted" }
5. chalkd records the effects' baseline: the running config, the facts the effects read and a hash
   of each output's files. It then renders every output into the staging directory and runs each
   output's check on the staged files. The staged `hardware.env` holds the new asset tag. A
   renderer or a check that fails stops the delivery here, and chalkd discards the staged files.
   This is the last step that can refuse.
   { data-set="render=trusted staging=written baseline=written" data-text="staging-note='new files' baseline-note='the state before this delivery'" }
6. chalkd makes the config's storage changes, of which this delivery has none, and applies the
   node's identity, which holds its hostname and network. It then writes the config slot: a new
   directory on STATE, then one rename of the slot's link. The config it replaces stays as the
   slot's previous config. A reboot from here on boots the new config.
   { data-set="slot=active" data-text="slot-note='new config; the old one is kept'" }
7. chalkd writes the documents for the units granted their kinds below `/run/chalkos/config`. It
   then swaps each output's link to the staged files. A swap is one rename, so a unit reads the
   old files or the new ones and never a mix.
   { data-set="live=active staging=inactive" data-text="live-note='new documents and hardware.env' staging-note='swapped in'" }
8. chalkd takes the effects that are due. The files of the output `hardware` changed, so
   `hardware-info` is due. No `Rack` document changed, so `rack-location` is not. chalkd restarts
   `hardware-info.service` and removes the baseline, and chalkctl prints
   `restarted hardware-info.service`. Had the restart failed, the delivery would be applied all
   the same, and the baseline would stay for the next delivery.
   { data-set="effects=trusted unit=active baseline=empty" data-text="effects-note='hardware-info (output hardware)' unit-note='restarted; reads the new file' baseline-note='removed after the last effect'" }
9. Suppose an upgrade had staged a second image before this delivery. That image checks the set
   too, with its own `chalkd check` in a sandbox, before chalkd writes either slot. chalkd writes
   the staged image's slot last, after the effects. Nothing restarts for it.
   { data-set="staged-slot=written" data-text="staged-note='the same config, written last'" }
10. At the next boot, `chalkos-config.service` loads the slot of the image that booted and renders
    every output again, because `/run` is a tmpfs. It runs the outputs' checks and no validators,
    since the slot was checked before it was written.
    { data-lit="slot render live" }

</div>

Steps 1 to 5 change nothing that a service reads. Step 6 changes the node and ends in one
rename. A failure before the rename leaves the old config in the slot, with a storage change or
the identity already applied. A boot then applies the old config whole, and a retry applies the
new one again. Steps 7 and 8 can fail too, and the node then runs the new config with work left
to do.

### Choose what the delivery carries

The steps followed a delivery that passes. In the simulator you choose what the delivery carries:
a mistake in the file, a program of the image that fails, or nothing wrong. The figure marks the
stage that stops the delivery, and the status line is that stage's own message.

The states come from the code a node runs. docgen sends each delivery through `pkg/check`, with
the schemas, rules and renderers of the example image, and takes the effects with `pkg/effects`.
Three things are stand-ins, because only a node has them: the survey's fact, the renderer that
fails and systemctl.

<figure class="course-figure" id="fig-delivery-sim">
--8<-- "docs/how-it-works/course/figures/delivery-pipeline.svg"
<figcaption>The same node, driven by the simulator below.</figcaption>
</figure>

<div class="course-sim" data-figure="fig-delivery-sim">
<p>The simulator needs JavaScript. The steps above follow a delivery that passes, and A delivery
passes four stages names what each stage refuses.</p>
<script type="application/json">
--8<-- "docs/how-it-works/course/figures/delivery.json"
</script>
</div>

Try the restart that fails, then deliver the same files again. The slot already holds the config
and no rendered file changes, yet the unit restarts, because the effects compare with the
baseline. After a delivery that was applied whole, the same command sends nothing: chalkctl
prints `server1 runs config <version> already`.

### One config slot for each image

The slot in the figure belongs to the image the node runs. STATE holds it as
`/state/config/<root-hash>`, named by the root hash of that image's store. A node that holds a
second image holds a second slot. Three rules keep each image with its config:

- chalkd writes a slot only after the image that boots it has checked the set. The running image
  checks in chalkd. An image that does not run checks with its own `chalkd check`, which the node
  runs from that image's store.
- An upgrade writes the new image's slot and leaves the slot of the image before alone. A fallback
  or a rollback therefore boots the image before with the config it ran.
- A boot loads the slot of the image that booted and no other.

A delivery to a node with a staged image writes two slots. Both images check the set before either
slot changes, and the running image's slot comes first.

## Read

Read these sections in this order. They take about 20 minutes. Each one comes with something to
look for.

1. [A delivery passes four stages](../node/config-pipeline.md#a-delivery-passes-four-stages),
   2 minutes. Look for the steps a dry run takes, and for what it leaves out.
2. [chalkctl and chalkd both run the rules](../node/config-pipeline.md#chalkctl-and-chalkd-both-run-the-rules),
   2 minutes. Look for the rules chalkctl cannot run, and for whose chalkd evaluates the rules of
   an image that does not run.
3. [chalkd takes the due effects in one order](../node/config-pipeline.md#chalkd-takes-the-due-effects-in-one-order),
   3 minutes. Look for what a restart does to a unit that never started, and for what happens to
   the effects when chalkctl goes away.
4. [The baseline survives a failed delivery](../node/config-pipeline.md#the-baseline-survives-a-failed-delivery),
   2 minutes. Look for what a delivery of the old config does after a delivery that failed part
   way.
5. [Every boot renders the outputs again](../node/config-pipeline.md#every-boot-renders-the-outputs-again),
   1 minute. Look for the reason a renderer must read nothing but its input.
6. [A node keeps one config slot per image](../node/config.md#a-node-keeps-one-config-slot-per-image),
   3 minutes. Look for the writes that keep a previous config, and for the slot that no boot
   loads.
7. [Every slot is checked by the image that boots it](../node/config.md#every-slot-is-checked-by-the-image-that-boots-it),
   4 minutes. Look for the four steps of a delivery to a node with a staged image, and for what a
   failure in the last one leaves.
8. [An image that does not run checks its own config](../node/config-pipeline.md#an-image-that-does-not-run-checks-its-own-config),
   2 minutes. Look for where the checker gets the node's facts, and for what the sandbox denies
   it.

## In the code

The checks are one package, which chalkd, an image's own checker and an image's tests all call:

| Mechanism | Code |
| --- | --- |
| The four checks as methods of an image, the stage that refused, the plan of effects | `pkg/check` |
| Change rules and the facts they read | `pkg/rules`, `pkg/facts` |
| Renderers and validators in their sandbox, the staging directory, the swap | `pkg/outputs`, `cmd/chalkos-render` |
| An image's `chalkd check`, run from its own store | `pkg/imagecheck`, `pkg/chalkd/imagecheck.go` |

The changes are chalkd's:

| Mechanism | Code |
| --- | --- |
| A delivery: `planDelivery` checks, `apply` changes | `pkg/chalkd/apply.go` |
| The baseline, the due effects, publishing and swapping in `consume` | `pkg/chalkd/effects.go`, `pkg/chalkd/baseline.go` |
| The order of reloads, commands and restarts | `pkg/effects` |
| A slot's write and its previous config | `pkg/config/slot` |
| The documents below `/run/chalkos/config`, the render at boot | `pkg/nodeconfig` |
| The staged image's slot, written second | `pkg/chalkd/staged.go` |
| chalkctl's checks, the diff and the lines it prints | `pkg/chalkctl/apply.go` |

[A delivery writes the staged slot second](../../contribute/internals/staging.md#a-delivery-writes-the-staged-slot-second)
follows that write call by call, and
[Packages and programs](../../contribute/packages.md#config-pipeline) describes each package.

## Check yourself

Answer each question before you open it.

??? question "A script calls ApplyConfig directly, without chalkctl, with `model` misspelt as `modle`. What does the node keep?"

    Everything it had. chalkd checks every set against the schemas of the running image and
    refuses an invalid one as a whole, with `the config does not suit the image:` and the schema's
    error. chalkctl's check exists so that the error shows before anything is sent. The node does
    not depend on it.

??? question "One file moves the rack to a location the survey contradicts and also fixes the asset tag. Does the node take the asset tag?"

    No. A delivery is the node's whole set, and chalkd accepts or refuses it as one. The rule of
    the `Rack` refuses, so chalkd renders nothing, writes no slot and restarts nothing. The asset
    tag arrives with the next delivery that passes every check.

??? question "Power fails after chalkd wrote the config slot and before it restarted anything. Which config does `hardware-info.service` run after the boot?"

    The new one. The slot was replaced by one rename, so STATE holds the new config whole. The
    boot loads that slot, renders `hardware.env` from it and starts the unit with the new file.
    No effect is owed, because no unit of this boot ever read the old files. The baseline was a
    file below `/run`, so it is gone as well.

??? question "A renderer writes the address it reads from a network interface into its output. Every delivery passes. What can go wrong later?"

    A boot can render a file that no delivery checked. Every boot renders the outputs again from
    the slot, and the interface may have another address then, or none. If the output's check
    fails at boot, `chalkos-config.service` fails and so does the boot's health check. A boot that
    the boot loader counts falls back to the image before. A blessed boot comes up degraded, and
    the output holds no files.

??? question "A node holds a staged image whose extension declares a new kind. The operator adds a document of that kind and runs `chalkctl config apply`. What happens, and how does the document reach the node?"

    The delivery is refused and nothing changes. `config apply` checks the set against the image
    the node runs, whose schemas do not know the kind, and both images must accept a set before
    chalkd writes either slot. `chalkctl config apply --staged` writes the staged image's slot
    alone, after that image checked the set. The running image keeps its config, so a fallback
    still boots with a config it accepts.

## Homework

The first and the third exercise share a copy of the example. All three need a checkout of chalkos
and Nix, and no virtual machine. Run the commands from the root of the checkout.

### Observe: refuse a change with a fact

About 20 minutes. An image's tests run a config through the checks chalkd runs for a delivery, in
the Nix sandbox. A test with `before` checks a change, and `facts` gives the facts the rules read.
Copy the example and write a config that changes two things in the node's file, the rack and the
asset tag:

```sh
mkdir -p /tmp/course
cp -r examples/extensions /tmp/course/extensions
sed 's|rack-a/u12|rack-b/u03|; s|HL-0001|HL-0042|' examples/extensions/nodes/server1.yaml \
  > /tmp/course/extensions/tests/delivery.yaml
```

Add this test to the attribute set in `/tmp/course/extensions/default.nix`, after `imports`:

```nix
chalkos.tests.course-delivery = {
  before = ./nodes/server1.yaml;
  config = ./tests/delivery.yaml;
  facts.rackSurvey.location = "rack-a/u12";
};
```

Write down, before you run it: which stage refuses the config, what the message says, whether
`hardware.env` is rendered, and which effects are planned. Then build what each test got. The
first build compiles chalkos's tools and takes some minutes:

```sh
nix build "path:/tmp/course/extensions#nixosConfigurations.node-metal.config.system.build.chalkosTestResults" \
  --override-input chalkos "git+file://$PWD" --no-write-lock-file -o /tmp/course/result
cat /tmp/course/result/summary.txt
ls /tmp/course/result/course-delivery
cat /tmp/course/result/course-delivery/effects.json
```

??? success "What the test got"

    ```text
    PASS chrony-empty
    PASS chrony-servers
    FAIL course-delivery: refusals differ: expected [], got [{"kind":"Rack","name":"rack","path":"spec.location","message":"the survey found the node at rack-a/u12, not at rack-b/u03; fix the location, or survey the node again"}]
    PASS hardware-server
    PASS networkd-none
    PASS networkd-static
    PASS networkd-vlan
    ```

    The test expects no refusal and gets the rule's, so it fails. The directory of the test holds
    `effects.json` and `refusals.json` and no `outputs`: the rules refused before any renderer
    ran. `effects.json` holds `[]`. The asset tag in the same file changed nothing.

### Read: where a delivery stops being refusable

About 30 minutes. Read `apply`, `planDelivery` and the method `apply` of `delivery` in
`pkg/chalkd/apply.go`, then `consume` in `pkg/chalkd/effects.go`, and answer:

1. Which call of `planDelivery` is the last that can refuse a delivery? What does `apply` do with
   the baseline when the staged image refuses after it?
2. Which line of the delivery's `apply` makes the rest of the delivery independent of the client,
   and why does it stand before the write of the slot?
3. `consume` removes the baseline in one place. Where, and what follows for a delivery whose
   restart fails?
4. `consume` publishes the documents when `stored || e.baselined`. What is the second condition
   for?

??? success "Answers"

    1. `renderOutputs`, which renders every output into the staging directory and runs the checks.
       When `planSecond` returns the staged image's refusal, `apply` calls `refused`. It removes
       the baseline that this delivery recorded, or takes this delivery's attempt out of an older
       one.
    2. `deliveryContext` replaces the request's context. Once the slot holds the config, the node
       runs it, and effects left out would leave units on the old one. A client that disconnects
       therefore no longer cancels the delivery. chalkd stopping does, and so does a bound of 10
       minutes.
    3. After `schedule.Apply` returned without an error, `consume` calls `dropBaseline`. A failed
       restart returns before that line, so the baseline stays, and the next delivery compares
       with the state from before the failure.
    4. A delivery that failed part way may have written the slot without publishing the
       documents. A later delivery of the same config writes no slot, so `stored` is false, and
       the baseline is what tells chalkd to publish them.

### Change: make the delivery pass and pin its effects

About 20 minutes. Put the rack back where the survey found it, and keep the new asset tag:

```sh
sed -i 's|rack-b/u03|rack-a/u12|' /tmp/course/extensions/tests/delivery.yaml
```

The image has the effects `hardware-info` and `rack-location` and four built-in ones. Predict
which of them the change takes, and add your prediction to the test as a list of names, such as
`effects = [ "rack-location" ];`. Then run the image's tests as `nix flake check` runs them:

```sh
nix build "path:/tmp/course/extensions#checks.x86_64-linux.node-metal" \
  --override-input chalkos "git+file://$PWD" --no-write-lock-file --no-link
```

The exercise is done when the build succeeds.

??? note "What a wrong prediction prints"

    ```text
    > FAIL course-delivery: effects differ: expected ["rack-location"], got ["hardware-info"]
    ```

??? success "What the change takes"

    `effects = [ "hardware-info" ];` passes. The `Rack` document is the same before and after, so
    `rack-location` is not due. The files of the output `hardware` differ, which fires
    `hardware-info`. Build the results again as in the first exercise to read the file the unit
    would get:

    ```console
    $ cat /tmp/course/result/course-delivery/outputs/hardware/hardware.env
    VENDOR="Supermicro"
    MODEL="SYS-E300-9D"
    ASSET_TAG="HL-0042"
    ```

## Next

[The node API](the-node-api.md) is chapter 6. It covers the call that carried this delivery: who
may make it, and how a node knows.

To go deeper from here:

- [Change a node's config](../../operate/change-config.md) covers the operator's side: the diff,
  the dry run on the node, a trial and a rollback.
- [A trial rolls a config back unless it is confirmed](../node/config.md#a-trial-rolls-a-config-back-unless-it-is-confirmed)
  covers `config apply --try`.
- [Test an extension](../../build/test-an-extension.md) covers the tests the homework uses.
