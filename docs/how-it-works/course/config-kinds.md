---
title: "Config kinds"
description: "Chapter 4 of the course: how a module declares a config kind, and how its schema checks every document twice"
---

# Config kinds

Chapter 4 of [the course](../index.md). It takes about 35 minutes: 15 for this page and 20 for
its readings. The homework is optional.

## The problem

An image is the same on every node that runs it. What makes a node this node is data: its disk,
its addresses, the values its services take. On most systems such data is a file that a program
parses when it starts. A misspelled key is then a value that nothing reads, and it shows weeks
later as a service that runs with a default nobody chose.

chalkos has two more reasons to check the data early. Nobody can log in to a node to look at the
file. And two people write it: the image author knows which values a service takes, and the
operator sets them, on a workstation without Nix. The description of the data has to reach the
operator's check and the node's own check from the author's module, with no second copy that can
drift.

## The picture

A config kind is that description. Four ideas carry it:

- A kind is declared once, as NixOS options under `chalkos.kinds.<Kind>`, in the module that
  holds the service that reads it.
- The image build converts the options into a JSON Schema. One build output holds the schemas of
  an image, and it lands in two places: `schemas/` of the image directory, for chalkctl, and
  `/etc/chalkos/schemas` inside the image, for chalkd.
- A node's config is a set of documents. Cluster files name the files that form each node's set.
  Documents never merge: a document is in a node's set or it is not.
- A set is checked twice against the schemas of the image it is for. chalkctl checks before it
  sends anything. chalkd checks again on arrival and refuses a set as a whole.

Choose a part to read what it does.

<figure class="course-figure" id="fig-kinds">
--8<-- "docs/how-it-works/course/figures/kinds-path.svg"
<figcaption>The kind Hardware, from its declaration to the config slot of the node server1.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-kinds" markdown>

Kind declaration { data-part="declaration" data-lit="f-declare" }
:   `chalkos.kinds.<Kind>` in a NixOS module: a group, a version and the fields of `spec` as
    options. A field without a default is required. An extension declares a kind next to the unit
    that reads its documents.
    [Declare a config kind](../../build/declare-a-kind.md) shows every attribute.

Image build { data-part="build" data-lit="f-declare f-build" }
:   Converts each kind's options into a JSON Schema, draft 2020-12. An option type without a
    mapping fails the evaluation and names the field, so a schema accepts what the options
    declare and nothing else.
    [Field types](../../reference/extension-runtime.md#field-types) lists the mappings.

schemas/ { data-part="dir-schemas" data-lit="f-schemas" }
:   A directory of the image directory with one file for each kind, named after the kind's
    group, version and name. chalkctl reads it beside `metadata.json`, which is why the
    workstation needs no Nix to check a config.
    [Image and partition layout](../../reference/image-layout.md#outputs-of-an-image-build) lists
    the image directory's files.

Raw disk image { data-part="image" data-lit="f-image node-schemas" }
:   Carries the same schemas at `/etc/chalkos/schemas`, in the store that dm-verity checks. A
    node accepts other kinds only with another image.

Cluster files { data-part="cluster-files" data-lit="f-files" }
:   Name each cluster's nodes and, for each node, its image and the files whose documents form
    its set. They stay on the workstation and never reach a node.
    [Cluster files give each node a set of files](../node/config.md#cluster-files-give-each-node-a-set-of-files)
    describes the levels.

A node's set { data-part="documents" data-lit="f-files" }
:   Every document of the files of the node's cluster, its pool and the node itself. Each
    document has an `apiVersion`, a `kind`, a `metadata.name` and a `spec`. Here the set of
    `server1` holds a `SystemDisk`, a `Rack` and a `Hardware`.

chalkctl { data-part="chalkctl" data-lit="f-schemas f-api" }
:   Checks a set before anything reaches a node. `chalkctl validate` does only that, offline.
    `chalkctl install`, `config apply` and `upgrade` run the same check first, each against the
    image the config is for.

chalkd { data-part="chalkd" data-lit="f-api f-node-check f-keep" }
:   Checks a set again when it arrives and refuses an invalid set as a whole. It fills in the
    schemas' defaults in the set it keeps, so the operator's files stay as short as they were
    written.

/etc/chalkos/schemas { data-part="node-schemas" data-lit="f-node-check" }
:   The schemas of the image the node runs. `chalkctl config apply` asks the node for them
    through the Contract method, so it checks a set against the image the node runs and not
    against a directory that may be older.

Config slot { data-part="slot" data-lit="f-keep" }
:   Where chalkd keeps the set, on STATE, one slot for each image the node can boot.
    [A node keeps one config slot per image](../node/config.md#a-node-keeps-one-config-slot-per-image)
    explains why.

</div>

### One kind in four forms

The example kind `Hardware` records a server's vendor and model. The tabs show it as its author
declares it, as the build converts it, as an operator writes it and as chalkctl refuses it.

=== "Declaration"

    ```nix title="examples/extensions/hardware.nix"
    --8<-- "examples/extensions/hardware.nix:kind"
    ```

=== "Schema"

    The build writes the file `hardware.example.org_v1alpha1_Hardware.json`. This is its `spec`,
    without the descriptions and examples:

    ```console
    $ jq '.properties.spec | del(.properties[].description, .properties[].examples)' \
      schemas/hardware.example.org_v1alpha1_Hardware.json
    {
      "additionalProperties": false,
      "properties": {
        "assetTag": {
          "anyOf": [
            {
              "minLength": 1,
              "type": "string"
            },
            {
              "type": "null"
            }
          ],
          "default": null
        },
        "model": {
          "minLength": 1,
          "type": "string"
        },
        "vendor": {
          "minLength": 1,
          "type": "string"
        }
      },
      "required": [
        "model",
        "vendor"
      ],
      "type": "object"
    }
    ```

=== "Document"

    ```yaml title="examples/extensions/nodes/server1.yaml"
    --8<-- "examples/extensions/nodes/server1.yaml"
    ```

=== "Refusal"

    With `model` misspelled as `modle` in the `Hardware` of `nodes/server1.yaml`:

    ```console
    $ chalkctl validate
    chalkctl: the config of 1 node is invalid:
    node server1: Hardware "hardware": - at '/spec': additional properties 'modle' not allowed
    - at '/spec': missing property 'model'
    ```

Compare the first two tabs. `vendor` and `model` have no default, so the schema requires them.
`additionalProperties: false` is what turns a misspelled field into an error, and the one typo
gives two: a field the kind does not declare, and a required field that is missing.

### A misspelled field on its way to a node

The same figure again, in the order things happen. Before step 6, decide which program refuses
the document and what it has read by then.

<figure class="course-figure" id="fig-check">
--8<-- "docs/how-it-works/course/figures/kinds-path.svg"
<figcaption>One document of server1 is checked on the workstation and again on the node.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-check" markdown>

1. An image author declares `Hardware` in a module of the image. `vendor` and `model` have no
   default, and `assetTag` defaults to null.
   { data-lit="declaration" }
2. The image build converts the options into a JSON Schema. The fields without a default become
   required, and the schema refuses every field the kind does not declare.
   { data-lit="declaration f-declare build" }
3. One build output holds the schemas, and the build links it into two places: `schemas/` of the
   image directory and `/etc/chalkos/schemas` inside the image. The two cannot differ.
   { data-lit="build f-build dir-schemas image" }
4. The image directory reaches the workstation as files, and the image reaches the node at
   install. From here on nothing runs Nix.
   { data-lit="dir-schemas image f-image node-schemas" }
5. The operator writes the documents of `server1`. The cluster files give the node the file
   `nodes/server1.yaml`, so its set is three documents. The `Hardware` says `modle` where it
   means `model`.
   { data-lit="cluster-files f-files" data-set="documents=bad" data-text="documents-note='Hardware says modle'" }
6. `chalkctl validate` builds the set and checks each document against `schemas/` of the node's
   image. It refuses the set and names the node, the document and the path. Nothing is sent.
   { data-lit="documents dir-schemas f-schemas" data-set="chalkctl=refused" data-text="chalkctl-note='refuses the set'" }
7. The operator corrects the field. chalkctl accepts the set and delivers all of it, as
   written, over the node API.
   { data-lit="f-api" data-set="documents=trusted chalkctl=trusted" data-text="documents-note='SystemDisk, Rack, Hardware' chalkctl-note='accepts and delivers'" }
8. chalkd checks the set again, against the schemas of the image the set is for, here the one
   it runs. Then it fills in the schemas' defaults: the `SystemDisk` gains
   `encryption.mode: tpm2`.
   { data-lit="node-schemas f-node-check" data-set="chalkd=trusted" data-text="chalkd-note='accepts; adds defaults'" }
9. chalkd keeps the set in the image's config slot on STATE, as delivered and with its defaults.
   In the operator's file, the `SystemDisk` still holds only its disk's path.
   { data-lit="chalkd f-keep" data-set="slot=active" data-text="slot-note='the whole set of server1, with the defaults'" }

</div>

The node never saw the misspelled document. A client that skipped step 6 would have met the same
refusal at step 8, because both programs run the same check on the same schemas. Between steps 8
and 9, chalkd also runs the image's rules, renders its outputs and plans its effects.
[A delivery from end to end](a-delivery-from-end-to-end.md) follows a set through them.

## Read

Read these sections in this order. They take about 20 minutes. Each one comes with something to
look for.

1. [A config document is an object of one kind](../node/config.md#a-config-document-is-an-object-of-one-kind)
   and the section after it, 3 minutes. Look for the column of the table that a kind's
   `multiple` decides, and for the groups an extension's kind may not use.
2. [Declare the kind in a module](../../build/declare-a-kind.md#declare-the-kind-in-a-module)
   and the two sections after it, 5 minutes. Look for what each part of a schema comes from, and
   for the build output that holds the schemas without the rest of the image.
3. [Cluster files give each node a set of files](../node/config.md#cluster-files-give-each-node-a-set-of-files),
   3 minutes. Look for the order in which a node's set is built, and for why that order decides
   no value.
4. [A valid set holds each kind as often as the kind allows](../node/config.md#a-valid-set-holds-each-kind-as-often-as-the-kind-allows),
   2 minutes. Look for the checks that no single schema can make, because they span documents.
5. [A pool names the image its nodes run](../node/config.md#a-pool-names-the-image-its-nodes-run),
   2 minutes. Look for what `metadata.json` holds, and for why a new build of an image changes no
   node's config.
6. [chalkctl and chalkd both check the config](../node/config.md#chalkctl-and-chalkd-both-check-the-config),
   up to the subsection on the report, 3 minutes. Look for the image each command checks
   against, and for the checks that only chalkd runs.
7. [Field types](../../reference/extension-runtime.md#field-types), 2 minutes. Look for the
   option types the converter knows, and for a type you would reach for that it refuses.

## In the code

The Nix side declares kinds and converts them:

| Mechanism | Code |
| --- | --- |
| The option `chalkos.kinds`, and the checks of a kind's name and group | `modules/node/kinds/default.nix` |
| chalkos's own kinds, declared through the same option | `modules/node/kinds/builtin/`, `modules/node/kinds/networkd.nix` |
| The conversion of each option type into JSON Schema | `lib/kinds/schema.nix`, `lib/kinds/types.nix` |
| The schemas in the image directory | `modules/node/base/image-directory.nix` |

The Go side reads the schemas and checks documents. chalkctl and chalkd link the same packages:

| Mechanism | Code |
| --- | --- |
| Reading schemas, checking one document, filling in defaults | `pkg/schema` |
| Documents and the rules of a set: counts, names, references, unique values | `pkg/config`, above all `set.go` |
| Cluster files and the set they give each node | `pkg/fleet` |
| The check as chalkctl runs it, and `chalkctl validate` | `pkg/sdk/check.go`, `pkg/chalkctl/validate.go` |
| The check as an image runs it on a node | `pkg/check`, `pkg/chalkd/apply.go` |

[The extension API](../../reference/extension-api.md#chalkoskinds) lists every attribute of a
kind's declaration, and [Packages and programs](../../contribute/packages.md) describes each
package.

## Check yourself

Answer each question before you open it.

??? question "A shared file gives every node a TimeSync. One node needs other servers, so its own file gets a second TimeSync under another name. What does chalkctl validate report?"

    It refuses that node: `more than one TimeSync: the image accepts one TimeSync per node`.
    `TimeSync` is declared without `multiple`, and documents never merge, so a second document
    cannot override the first. The node's own file keeps its `TimeSync`, and the shared one
    moves to files that only the other nodes get, such as a pool's.

??? question "The image of one pool lacks the Hardware extension. A file that every node of the cluster gets holds a Hardware document. Which nodes are refused?"

    The nodes of that pool, each with
    `does not accept kind "Hardware" of apiVersion "hardware.example.org/v1alpha1"`. A set is
    checked against the schemas of its own node's image, and an image declares only the kinds
    its modules bring. The nodes whose image has the extension pass.

??? question "The image directory on the workstation is last week's build. The node runs today's build, which adds a required field to a kind. chalkctl validate passes. Does chalkctl config apply deliver the set?"

    No. `chalkctl validate` reads the schemas of the directory. `chalkctl config apply` checks
    against the image the node runs, whose schemas the node returns through the Contract method,
    so chalkctl refuses the set before it sends it. chalkd would refuse it as well.

??? question "A client other than chalkctl sends the set with the misspelled field straight to the node API. What does the node hold afterwards?"

    The config it held before. chalkd checks every set that arrives against the schemas of the
    image the set is for and refuses an invalid set as a whole, so nothing of it is kept.
    chalkctl's check gives the operator an answer early and offline. chalkd's check is the one
    that guards the node.

??? question "An author gives a field of a kind the option type lib.types.path. When does the mistake show, and to whom?"

    At the image's evaluation, to the author. The converter has no JSON Schema for the type, so
    the build fails and names the field. For `assetTag` of `Hardware` it starts
    `chalkos.kinds.Hardware.spec.assetTag: the option type absolute path has no JSON Schema mapping`.
    No image is built, so no operator meets a schema that accepts more than its options do.

## Homework

The first two exercises stand alone, and the third builds on the first. All three need a
checkout of chalkos and Nix, and no virtual machine. Run the commands from the root of the
checkout.

### Observe: predict a schema

About 15 minutes. It also needs `jq`. Read `examples/extensions/rack.nix`, which declares the
kind `Rack`. Write down, before you build anything: the name of the schema's file, the fields its
`spec` requires, and what the schema holds for `location` beyond its type.

Then copy the example and build the schemas of its image. They are a build output of their own
and need no image. The override builds the example against your checkout instead of the release
its flake pins:

```sh
mkdir -p /tmp/course
cp -r examples/extensions /tmp/course/
nix build --no-write-lock-file --override-input chalkos "git+file://$PWD" \
  -o /tmp/course/schemas \
  /tmp/course/extensions#nixosConfigurations.node-metal.config.system.build.chalkosSchemas
ls /tmp/course/schemas
jq .properties.spec /tmp/course/schemas/rack.example.org_v1alpha1_Rack.json
```

??? success "The schema of Rack"

    The directory holds a file for each kind the image accepts, chalkos's own among them. The
    `spec` of `rack.example.org_v1alpha1_Rack.json` reads:

    ```json
    {
      "additionalProperties": false,
      "properties": {
        "location": {
          "description": "Rack and height unit the node is mounted in.",
          "examples": [
            "rack-a/u12"
          ],
          "minLength": 1,
          "type": "string",
          "x-chalkos-rules": [
            {
              "description": "A Rack's location is the one the rack survey found.",
              "messageExpression": "\"the survey found the node at \" + facts.rackSurvey.location + \", not at \" + self + \"; fix the location, or survey the node again\"",
              "rule": "facts.rackSurvey == null || self == facts.rackSurvey.location",
              "takes": "refuse"
            }
          ]
        }
      },
      "required": [
        "location"
      ],
      "type": "object"
    }
    ```

    The field's rule travels in the schema too, as `x-chalkos-rules`, so a rule reaches chalkctl
    and chalkd the same way a type does. Chapter 5 starts from that rule.

### Read: follow a document through the check

About 25 minutes. Start at `Translate` in `pkg/config/translate.go`, follow it to `newSet` in
`pkg/config/set.go`, and from there to `Fill` in `pkg/schema/default.go`. Answer:

1. In which order do these happen to one document: the defaults, the check against its schema,
   the count of its kind?
2. A set holds two `Hardware` documents, and the first one is misspelled. Which of the two errors
   does the operator see?
3. Two files of a node's set each hold a `Hardware` called `hardware`, and chalkctl's error
   names both files. `newSet` knows no files. Where does that message come from, and what would
   chalkd say of the same set?
4. `explain` in `pkg/schema/schema.go` sorts its lines. What would break without the sort?

??? success "Answers"

    1. The check, then the defaults, then the count. `Fill` calls `Validate` and then `Default`,
       and `newSet` counts the kind only after `Fill` returned.
    2. The schema's refusal of the first document. `newSet` returns at the first error, and it
       reaches the first document's `Fill` before it counts the second document.
    3. From `Node` in `pkg/fleet/node.go`, which builds a node's set from the cluster files and
       still knows which file each document came from. chalkd gets documents and no files. Its
       `newSet` refuses the same set with
       `more than one Hardware: the image accepts one Hardware per node`.
    4. The order of the lines. The schema library walks maps in random order, so one refusal
       would read differently from run to run, and a test that pins a refusal's message would
       fail at random.

### Change: add a field and pin its refusal

About 40 minutes. It builds on the copy in `/tmp/course/extensions` from the first exercise.

Give `Hardware` a field `formFactor` that takes `rack`, `tower` or `blade` and defaults to
`rack`. Predict its schema, build the schemas again and compare. Then write
`hardware-examples/desk.yaml`, a copy of `server.yaml` whose `spec` also sets `formFactor: desk`,
and declare a test of it next to `hardware-server` that expects the config to be accepted. Run
the image's tests:

```sh
nix build --no-write-lock-file --override-input chalkos "git+file://$PWD" \
  -o /tmp/course/tests /tmp/course/extensions#checks.x86_64-linux.node-metal
```

The build fails, and its last line shows the refusal the test got. Pin that refusal in the test.
The exercise is done when the build passes and `cat /tmp/course/tests` lists the new test.
[Test an extension](../../build/test-an-extension.md#refusals-name-the-document-the-field-and-the-message)
describes a test's fields.

??? note "A hint for the field"

    ```nix
    formFactor = lib.mkOption {
      type = lib.types.enum [
        "rack"
        "tower"
        "blade"
      ];
      default = "rack";
      description = "Shape of the server's chassis.";
    };
    ```

??? success "What the build shows"

    The schema of `formFactor` holds the default, the description and
    `"enum": ["rack", "tower", "blade"]`, and `required` does not list the field. The first run
    of the tests fails with:

    ```text
    FAIL hardware-desk: refusals differ: expected [], got [{"kind":"","name":"","path":"","message":"Hardware \"hardware\": - at '/spec/formFactor': value must be one of 'rack', 'tower', 'blade'"}]
    ```

    A schema's refusal names no field of its own, so the test gives the message alone:

    ```nix
    chalkos.tests.hardware-desk = {
      config = ./hardware-examples/desk.yaml;
      refusals = [
        {
          message = "Hardware \"hardware\": - at '/spec/formFactor': value must be one of 'rack', 'tower', 'blade'";
        }
      ];
    };
    ```

    The tests then pass, `hardware-server` among them: its document sets no `formFactor`, takes
    the default and renders the same file as before.

    ```text
    PASS chrony-empty
    PASS chrony-servers
    PASS hardware-desk
    PASS hardware-server
    PASS networkd-none
    PASS networkd-static
    PASS networkd-vlan
    ```

## Next

[A delivery from end to end](a-delivery-from-end-to-end.md) is chapter 5. It starts where step 9
ends: a set that the schemas accept still passes the image's rules, its outputs and its effects
before a service sees it.

To go deeper from here:

- [Declare a config kind](../../build/declare-a-kind.md#name-a-document-of-another-kind) covers
  fields that name another document, and values that must be unique.
- [Write a node's config](../../operate/node-config.md) walks through cluster files with a second
  pool.
- [Config kinds](../../reference/kinds.md) lists every field of chalkos's own kinds, generated
  from their schemas.
