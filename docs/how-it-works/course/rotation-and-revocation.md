---
title: "Rotation and revocation"
description: "A deep dive of the course: how a cluster replaces a CA in phases and refuses a certificate by name"
---

# Rotation and revocation

A deep dive of [the course](../index.md), to read after chapter 6. It takes about 50 minutes: 25
for this page and 25 for its readings. The homework is optional.

## The problem

A cluster's access rests on two keys, the cluster CA's and the node issuer's. A key can leak, a
CA expires, and a person who holds a client file leaves. So a cluster must replace a CA, and take
one holder's access away.

Every party keeps its own copy of what it trusts: each node a trust bundle on STATE, each client
file the cluster CA certificates. No moment exists at which all copies change together, and no
command reaches a file on someone's laptop. The node API is the only way into a node, so a node
that stops trusting its operator is out of reach. A node also decides about a caller with no
server to ask, so whatever refuses a certificate must already be on the node.

## The picture

Four ideas carry both mechanisms:

- A rotation orders its changes in four phases. In the accept every node trusts the new value.
  In the switch the new value issues. In the refresh whatever the old value issued is issued
  again. The finish removes the old value. Every node confirms a phase in its status before the
  next one starts.
- The old cluster CA signs a cross certificate of the new one, so a client that trusts the old CA
  alone still verifies what the new CA issues. The node issuer keeps its key.
- The secrets file records the phase. chalkctl brings every node to it and then records the next
  one, so a rotation can stop anywhere and resume.
- Access is taken away by name. Two lists, signed with the cluster CA's key, travel in the trust
  bundle, and chalkd checks them on every request.

### A rotation of the cluster CA

The cluster `lab` has two nodes and one client file. Step through `chalkctl rotate lab/ca`, and
ask before each step which certificate each side presents next and whether the other side trusts
it already.

<figure class="course-figure" id="fig-rotation">
--8<-- "docs/how-it-works/course/figures/rotation-trust.svg"
<figcaption>What the secrets file, each node and each client file hold during a rotation of the cluster CA. An arrow from chalkctl delivers to a node, and an arrow from a client file calls the nodes.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-rotation" markdown>

1. Before the rotation the cluster has one cluster CA, called the old CA from here on. Both
   nodes trust it. Each node serves its certificate and the node issuer's, which the old CA
   signed. The client file carries the old CA's certificate and a certificate that the old CA
   issued. No CA is replaced on its own: the status warns in a cluster CA's last year, and an
   operator rotates.
   { data-lit="s-ca s-issuer n1-trust n1-cert n2-trust n2-cert old-client f-old" }
2. chalkctl makes the new cluster CA. The old CA's key signs a cross certificate of it, and the
   new CA signs the node issuer anew, for the same key. All of it goes into the secrets file
   beside the current values, with the record of a rotation in its accept phase. The file from
   before the rotation stays beside it as `<file>.prev`. No node has heard of the rotation.
   { data-lit="chalkctl" data-set="s-ca=staged s-issuer=staged s-record=written prev=inactive" data-text="ctl-phase='lab/ca: the accept phase' s-ca-also='next: new CA, with its key' s-issuer-note='next: signed by the new CA' s-record-note='ca: accept'" }
3. The accept phase delivers the trust bundle of the secrets to node1: both cluster CAs and the
   cross certificate. chalkd checks the bundle before it trusts it. Both CAs must be roots of its
   cluster, the cross certificate must be one of them signed by the other, and the node's own
   certificate must still verify. Then chalkd writes the bundle to STATE. From now on it serves
   the cross certificate after its chain, where no client needs it yet. chalkctl reads the node's
   status until it reports both CAs, and prints `node1 trusts the 2 cluster CAs and the 1 node
   issuer of the secrets`. node1 now trusts a CA that node2 has never seen. Nothing that the new
   CA issued exists yet, so the difference harms nobody.
   { data-lit="f-n1" data-set="n1-trust=trusted" data-text="n1-cas='cluster CAs: old and new' n1-cross='cross certificate: held' n1-serves='serves: certificate, issuer, cross'" }
4. node2 takes the same bundle. chalkctl prints `lab/ca: every node applied the accept phase`
   and records it in the secrets file, with the time. The file moves to a phase only from one it
   records as applied on every node. Had node2 not answered, the phase would have stopped with
   an error that names the node and the command that continues. From this moment
   `chalkctl client new` issues from the new CA and puts both CAs into the file it writes. A
   client file issued from then on therefore works before and after the finish. One issued
   earlier in the rotation still comes from the old CA, and ends with it.
   { data-lit="f-n2" data-set="n2-trust=trusted new-client=trusted f-new=trusted" data-text="n2-cas='cluster CAs: old and new' n2-cross='cross certificate: held' n2-serves='serves: certificate, issuer, cross' s-record-note='ca: accept, applied'" }
5. The switch changes the secrets file alone. The new CA becomes the one that issues. Of the old
   CA the file keeps the certificate and drops the key, which only `<file>.prev` still holds. The
   node issuer's certificate is the one the new CA signed. Both revocation lists are signed anew
   with the new key, at the versions they have. A node that holds the node issuer would get it
   now. No node of `lab` does, so chalkctl prints `no node renews node certificates itself;
   chalkctl node renew issues them from the new node issuer`. The admin certificate that chalkctl
   issues itself for each command now comes from the new CA, which every node has trusted since
   step 4.
   { data-lit="chalkctl prev" data-set="s-ca=trusted s-issuer=trusted" data-text="ctl-phase='lab/ca: the switch phase' s-ca-issues='issues: new CA' s-ca-also='accepts: old CA, no key' s-issuer-note='by the new CA, same key' s-record-note='ca: switch, applied'" }
6. The refresh issues each node a new certificate and key from the node issuer and delivers
   them. The chain a node serves now leads to the new CA: its certificate, the node issuer's
   certificate that the new CA signed, and the cross certificate. chalkctl prints `node1 serves
   a certificate of the new node issuer`, and the same for node2. Between rotations a node gets
   its next certificate by renewal, after two thirds of the lifetime. The refresh does not wait
   for that.
   { data-lit="chalkctl f-n1 f-n2" data-set="n1-cert=trusted n2-cert=trusted" data-text="ctl-phase='lab/ca: the refresh phase' n1-chain='node issuer signed by the new CA' n2-chain='node issuer signed by the new CA' s-record-note='ca: refresh, applied'" }
7. Every party still reaches every other. The client file from before the rotation trusts the
   old CA alone. It follows a node's chain through the cross certificate, which the old CA
   signed, up to the root it holds. The node accepts the file's certificate, because its bundle
   still holds the old CA. The file issued after the accept trusts both CAs and stops at the new
   one.
   { data-lit="n1-cert n2-cert n1-trust n2-trust new-client f-new" data-set="old-client=trusted f-old=trusted" }
8. The finish would remove the old CA, and the client file from before would stop working. So
   chalkctl asks the guard `clientCertificates` first. It prints `rotation lab/ca: the finish
   waits for 1 guard:` with the time the guard waits for, and exits. The time is the switch
   plus the longest lifetime of a certificate, a year here, plus one hour.
   `chalkctl rotate lab/ca --resume` finishes once it has passed. `--finish-now` passes the
   guard, for a rotation that answers a leak of the old key.
   { data-lit="chalkctl old-client f-old" data-set="s-record=staged" data-text="ctl-phase='the finish waits for 1 guard' s-record-note='ca: refresh; finish waits'" }
9. The finish drops the old CA and the cross certificate from the secrets file and delivers the
   bundle again, now with one CA. A node refuses a bundle whose cluster CAs fail to verify its
   own certificate or the caller's. It takes this one because the refresh gave it a chain to the
   new CA. The nodes refuse the certificate of the client file from before, and that file can
   no longer verify a node. The file issued after the accept works on. It still trusts the
   old CA when it verifies a node, so after a leak of the old key it is issued again too. The
   record of the rotation is removed.
   { data-lit="chalkctl f-n1 f-n2 n1-cert n2-cert" data-set="old-client=refused f-old=absent s-record=empty" data-text="ctl-phase='rotation lab/ca is finished' s-ca-also='accepts: nothing else' s-record-note='none' n1-cas='cluster CAs: new' n2-cas='cluster CAs: new' n1-cross='cross certificate: none' n2-cross='cross certificate: none' n1-serves='serves: certificate, issuer' n2-serves='serves: certificate, issuer' old-reach='refused by every node'" }

</div>

??? note "The whole run on two simulated nodes"

    chalkctl's tests run rotations against simulated nodes. This is what `chalkctl rotate lab/ca`
    and then `chalkctl rotate lab/ca --finish-now` printed for two of them. `<dir>` is the
    test's own directory:

    ```text
    <dir>/secrets.json records rotation lab/ca; the previous version is <dir>/secrets.json.prev; <dir>/lab.pub.json holds the new public half
    lab/ca: the accept phase
      node1 trusts the 2 cluster CAs and the 1 node issuer of the secrets
      node2 trusts the 2 cluster CAs and the 1 node issuer of the secrets
    lab/ca: every node applied the accept phase
    lab/ca: the switch phase
      no node renews node certificates itself; chalkctl node renew issues them from the new node issuer
    lab/ca: every node applied the switch phase
    lab/ca: the refresh phase
      node1 serves a certificate of the new node issuer
      node2 serves a certificate of the new node issuer
    lab/ca: every node applied the refresh phase
    rotation lab/ca: the finish waits for 1 guard:
      clientCertificates: the finish waits until 2027-12-23T12:01:21Z, when the last client certificate of the old cluster CA expires (longest certificate lifetime 8760h0m0s)
    chalkctl rotate lab/ca --resume finishes the rotation once they pass; --finish-now finishes it now.
    ```

    ```text
    rotation lab/ca: --finish-now passes 1 guard without waiting for it:
      clientCertificates: the finish waits until 2027-12-23T12:01:21Z, when the last client certificate of the old cluster CA expires (longest certificate lifetime 8760h0m0s)
    lab/ca: the finish phase
      node1 trusts the 1 cluster CA and the 1 node issuer of the secrets
      node2 trusts the 1 cluster CA and the 1 node issuer of the secrets
    lab/ca: every node applied the finish phase
    rotation lab/ca is finished: every node trusts the new value alone; the version from before the rotation is <dir>/secrets.json.prev; <dir>/lab.pub.json holds the new public half
    Client files issued before the switch whose certificates have not expired, as after a finish forced before then, are refused now; those issued during the rotation still trust the old cluster CA besides the new one when they verify the nodes, so whoever holds the old CA's key could pose as a node to them. After a leak of the old CA's key, issue them again with chalkctl client new --cluster lab.
    ```

### The node issuer's rotation

`chalkctl rotate lab/node-issuer` moves through the same phases one level down:

| Phase | Cluster CA | Node issuer |
| --- | --- | --- |
| Accept | Every node trusts both cluster CAs | Every node accepts node peers of both node issuers |
| Switch | The new CA issues | The new node issuer issues, and its holders get it |
| Refresh | Every node's chain leads to the new CA | Every node gets a certificate of the new node issuer |
| Finish | After the guard, every node trusts the new CA alone | Every node accepts node peers of the new node issuer alone |

It has no guard and runs in one go, because its refresh replaces every certificate that the old
node issuer signed. A flavor's own CAs and keys rotate through the same phases, with the hooks
and guards that [Rotations in a flavor](../../build/flavor-rotations.md) describes.

### Taking access away

A rotation cuts off everyone who holds a certificate of the old CA. To cut off one holder, the
cluster refuses a name. Choose a part to see what it does in a revocation.

<figure class="course-figure" id="fig-lists">
--8<-- "docs/how-it-works/course/figures/rotation-lists.svg"
<figcaption>The two lists in the secrets file, their copies on each node, and the client file of alice. An arrow from chalkctl pushes the lists, and an arrow from a client file calls a node.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-lists" markdown>

Revocations { data-part="revocations" data-lit="alice f-a1 f-a2" }
:   One cutoff for each revoked name, with an optional reason. A node or client certificate of
    the name that was issued before the cutoff is refused, and one issued later passes. So a
    node reinstalled under its name is let in again. The list has a version and a signature of
    the cluster CA's key, which never reaches a node. Neither a node that holds the node issuer
    nor anyone on the network can add or drop an entry. The list knows names, so no single
    certificate can be revoked.

Retired names { data-part="retired" }
:   Names that never get a certificate again. A certificate of a retired name is refused
    whenever it was issued, and chalkctl and every other issuer refuse to sign one. A retired
    name is never restored, so a replacement machine takes a new name.

Trust generation { data-part="generation" data-lit="n1-trust n2-trust" }
:   A counter that rises with every change of what the nodes trust or refuse: each change of a
    list and each phase of a rotation of either CA. A node keeps the highest generation it has
    seen. Before a command changes anything, chalkctl compares the secrets file's generation
    with each node's and refuses a file that is behind.

chalkctl node revoke { data-part="revoke" data-lit="revocations retired generation f-push1 f-push2" }
:   Takes the cluster's run lock, writes the cutoff or the retired name, signs the list, raises
    the trust generation and pushes the trust bundle to every node that answers, with the method
    `UpdateTrust`. `node unrevoke` and `node prune-revoked` work the same way. A name needs no
    entry in the cluster files, so the command also revokes the name of a client file.

Trust on STATE { data-part="n1-trust" data-lit="n2-trust f-push1 f-push2" }
:   A node's copy of the lists, in `/state/chalkd/trust.json`. The node takes a list only when
    the signature verifies under a cluster CA it trusts. Of each list it keeps the higher
    version, so an older copy of the secrets file takes no revocation back. It refuses a list
    with the version it holds and other contents. The file lies outside the config slots and the
    image, so no rollback restores an older list.

chalkd { data-part="n1-chalkd" data-lit="n2-chalkd f-a1 f-a2" }
:   Verifies the caller's certificate on every request and then asks the lists about its name. A
    stream that was admitted earlier would outlive that check. So when the node's trust changes,
    chalkd makes the same checks for every open connection and closes those it now refuses.

A client file { data-part="alice" data-lit="f-a1 f-a2" }
:   The lists read two things from a certificate: the common name of its subject, and the time
    it was issued. No certificate stores that time. Every chalkos issuer backdates `notBefore`
    by exactly one hour, so the issue time is `notBefore` plus one hour.

</div>

### A lost client file

Alice's laptop is lost, with an operator's client file on it, and node2 does not answer the
workstation. Step through the revocation, and ask before each step which node still serves the
laptop.

<figure class="course-figure" id="fig-revoke">
--8<-- "docs/how-it-works/course/figures/rotation-lists.svg"
<figcaption>A revocation of the name alice on a cluster of two nodes, one of which does not answer.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-revoke" markdown>

1. The file's certificate was issued last week and is valid for 90 days, the default for an
   operator. Whoever holds the laptop reaches both nodes. One stream of `Logs` is open on node1.
   { data-lit="alice f-a1 f-a2 n1-chalkd" }
2. The operator runs `chalkctl node revoke alice --reason "laptop lost"`. The command takes the
   cluster's run lock and checks that the secrets file is not behind the nodes. It sets the
   cutoff to the second after the current one on the workstation's clock, gives the list the
   version 2 and signs it. It prints `revocations v2: certificates of alice issued before
   2026-12-23T11:01:22Z are revoked` and `trust generation 9 → 10`.
   { data-lit="revoke" data-set="revocations=written generation=written" data-text="revoke-note='alice, laptop lost' rev-version='version 2' rev-entry='alice, before 11:01:22' gen-note=10" }
3. chalkctl pushes the trust bundle to node1. chalkd verifies the list's signature under its
   cluster CAs, keeps the higher version of each list and the higher generation, and writes its
   trust to STATE before it uses it.
   { data-set="f-push1=active n1-trust=trusted" data-text="n1-lists='revocations v2, retired v1' n1-gen='trust generation 10'" }
4. node1's trust has changed, so chalkd checks every open connection again. It closes the
   stream of `Logs` and logs the name, the issue time, the cutoff and the list's version. The
   laptop's next call still completes its TLS handshake, because the certificate chains to the
   cluster CA and has not expired. chalkd then refuses the request as unauthenticated and logs
   `rejected peer alice`.
   { data-lit="alice" data-set="f-a1=absent n1-chalkd=active" data-text="n1-conn='closed the stream of alice'" }
5. node2 did not answer. chalkctl prints `pushed to 1 of 2 nodes (node2: unreachable; it gets
   the lists with its next delivery)` and succeeds. node2 holds the list at version 1, so it
   still serves the laptop until a push reaches it.
   { data-lit="alice f-a2 n2-chalkd" data-set="f-push2=absent n2-trust=staged" data-text="n2-gen='trust generation 9, behind'" }
6. node2 answers again. The next command that runs over the cluster first gives every node that
   reports an older generation the lists of the secrets file, and prints `node2 gets trust
   generation 10, which it lacked`. No node serves the laptop any more.
   { data-lit="n2-chalkd" data-set="f-push2=active n2-trust=trusted f-a2=absent alice=refused" data-text="n2-lists='revocations v2, retired v1' n2-gen='trust generation 10' alice-reach='refused by every node'" }
7. Alice gets a new client file under her name. Its certificate is issued after the cutoff, so
   both nodes accept it. A cutoff refuses certificates and leaves the name usable.
   `chalkctl node revoke --retire` is the command that ends a name.
   { data-lit="revocations" data-set="alice-new=trusted f-new=trusted" }
8. A colleague still has a copy of the secrets file from before the revoke, at generation 9.
   Their next command is refused before it delivers anything: `the secrets file is stale: trust
   generation 9 is older than 10, which node1 and node2 hold.` A bundle from that copy would
   change nothing either, because each node keeps the higher version of a list.
   { data-lit="n1-trust n2-trust" data-set="generation=refused" data-text="gen-note='10; a copy at 9 is refused'" }

</div>

### Three clocks

Each decision reads a different clock. A node checks a certificate's dates against its own
clock. A cutoff comes from the clock of the workstation that revokes, and a certificate's issue
time from its issuer's clock. So a certificate issued shortly before a revoke passes the cutoff
when its issuer's clock runs far enough ahead of the workstation's. The guard of a finish counts
from the switch on the workstation's clock, and adds an hour for an issuer whose clock ran
ahead.

## Read

Read these sections in this order. They take about 25 minutes. Each one comes with something to
look for.

1. [A rotation replaces a CA in four phases](../node/certificates.md#a-rotation-replaces-a-ca-in-four-phases),
   5 minutes. Look for what a node added during a rotation gets, and for the node that keeps a
   finish from being applied.
2. [A rotation leaves client files behind](../node/certificates.md#a-rotation-leaves-client-files-behind),
   1 minute. Look for what besides a client file carries the cluster CA.
3. [Follow a rotation](../../operate/rotations.md#follow-a-rotation) and
   [If it fails](../../operate/rotations.md#if-it-fails), 4 minutes. Look for the file that
   knows the phase, and for what a rotation does with a revoked node.
4. [What does the finish wait for?](../../operate/rotations.md#what-does-the-finish-wait-for),
   2 minutes. Look for the three kinds of guard.
5. [Revocation lists refuse certificates by name](../node/trust.md#revocation-lists-refuse-certificates-by-name)
   with its two subsections, 4 minutes. Look for chalkd's two log lines, and for who else checks
   the lists.
6. [The trust generation refuses a stale secrets file](../node/trust.md#the-trust-generation-refuses-a-stale-secrets-file),
   1 minute. Look for the case in which chalkctl proceeds although a node's generation differs.
7. [Choose between revocation and a rotation](../../operate/revocation.md#choose-between-revocation-and-a-rotation)
   and [Retire a name](../../operate/revocation.md#retire-a-name), 3 minutes. Look for what a
   flavor adds to a revocation.
8. [The clock decides whether a certificate is valid](../node/certificates.md#the-clock-decides-whether-a-certificate-is-valid)
   and [Limits](../node/certificates.md#limits), 2 minutes. Look for how a node shows that its
   clock is off.
9. [CAs and keys](../../reference/certificates.md#cas-and-keys) and
   [Certificates](../../reference/certificates.md#leaf-certificates), 3 minutes. Find the path length
   of the cluster CA, and say which chain needs it.

## In the code

The secrets file's package holds the state of a rotation and of the lists. A driver moves the
nodes, and chalkd guards each node's own trust:

| Mechanism | Code |
| --- | --- |
| The record of a rotation, the lists and the trust generation in the secrets file | `pkg/clustersecrets/rotation.go`, `revocation.go` |
| The lists' types and the rule that refuses a certificate | `pkg/trustlists` |
| The CAs, the cross certificate and a certificate's issue time | `pkg/pki` |
| The driver of a rotation and the guards of a finish | `pkg/sdk/rotation`, with both CAs in `ca.go` |
| chalkctl's commands | `pkg/chalkctl/rotate.go`, `revoke.go` |
| The push of the lists and the refusal of a stale secrets file | `pkg/sdk/runsetup`, `pkg/sdk/engine/fence.go` |
| A node's checks on a trust bundle and the chain it serves | `pkg/chalkd/nodecert.go` |
| The lists on a node and the closing of connections | `pkg/chalkd/revocation.go`, `updatetrust.go`, `daemon/conns.go` |

The whole rule of a revocation is one function, which chalkd calls for every request:

```go title="pkg/trustlists/trustlists.go"
--8<-- "pkg/trustlists/trustlists.go:refuses"
```

## Check yourself

Answer each question before you open it.

??? question "A rotation of the cluster CA stops in its refresh, because the workstation cannot reach node2 for a week. What works during that week, and what waits?"

    Every call works. node1 serves a certificate whose chain leads to the new CA and node2 one
    whose chain leads to the old CA, and both nodes trust both CAs. A client file from before
    the rotation verifies node1 through the cross certificate. The two nodes accept each other
    as node peers, because the node issuer kept its key. Two things wait: the finish, which
    follows a refresh that every node applied, and any other rotation of the cluster, which
    chalkctl refuses with `rotation lab/ca is in its refresh phase; finish it first`.
    `chalkctl rotate lab/ca --resume` continues once node2 answers.

??? question "Last month an operator issued a client file with a --ttl of two years. Today the cluster CA is rotated. When does --resume finish the rotation?"

    Two years and one hour after the switch. `chalkctl client new` recorded the lifetime in the
    secrets file as `longestClientLifetime`, and the guard waits for the longest lifetime of any
    certificate, which is that one instead of the year of a default. The guard cannot know that
    this file's certificate was issued a month earlier, so it counts from the switch.

??? question "The key of the old cluster CA has leaked, and the operator finishes the rotation with --finish-now. Who is cut off, and what is still exposed?"

    Every client file that the old CA issued is cut off, also those of honest holders, and
    whatever the thief issued with the old key. The old CA issued until every node had applied
    the accept. The client files issued after that still work. They are the exposed part: each
    trusts the old CA besides the new one when it verifies a node, so the thief could pose as a
    node to it. chalkctl says so when the rotation ends, and those files are issued again.

??? question "A node that holds the node issuer renews w1's certificate. One minute later the operator revokes w1, on a workstation whose clock runs two minutes behind that node's. Does the fresh certificate pass?"

    Yes. The cutoff is the second after the revoke on the workstation's clock, which is about one
    minute before the issue time that the node's clock gave the certificate. The lists refuse a
    certificate issued before the cutoff, and this one was issued after it by their reckoning.
    With the clocks the other way round, the name gets no certificate that passes until two
    minutes after the revoke. Nodes keep time with chrony, and the workstation's clock is the
    operator's to keep.

??? question "A node that holds its cluster's node issuer is taken over. The operator sets a cutoff for its name. Why is the cluster still open to the attacker?"

    The attacker holds the node issuer's key and signs a certificate of the same name with a
    later issue time, or of any other name. The lists cannot be forged with that key, but a
    cutoff only refuses what was issued before it. Retiring the name refuses it for good, and a
    rotation of `node-issuer` makes every node refuse, as a node peer, whatever the old node
    issuer signed. [Choose between revocation and a rotation](../../operate/revocation.md#choose-between-revocation-and-a-rotation)
    gives the whole sequence.

## Homework

Each exercise needs a checkout of chalkos and Nix, and no virtual machine. Run the commands in
the development shell, which `nix develop` opens.

### Observe: rotate the cluster CA of a cluster without nodes

About 25 minutes. The cluster of this exercise has no node, so every phase is applied at once
and the secrets file shows what a rotation changes. Make the directory `/tmp/course-rotation`
and save this cluster file in it as `site.yaml`:

```yaml
apiVersion: fleet.chalkos.dev/v1alpha1
kind: Cluster
metadata: {name: site}
spec:
  secrets: {file: {path: site.json}}
```

Issue a client file before the rotation and one during it:

```sh
nix run .#chalkctl -- gen secrets --cluster=site --plaintext \
  --file=/tmp/course-rotation/site.yaml --out=/tmp/course-rotation
nix run .#chalkctl -- client new --name=before --role=reader \
  --file=/tmp/course-rotation/site.yaml --out=/tmp/course-rotation/before.json
nix run .#chalkctl -- rotate site/ca --file=/tmp/course-rotation/site.yaml
nix run .#chalkctl -- client new --name=during --role=reader \
  --file=/tmp/course-rotation/site.yaml --out=/tmp/course-rotation/during.json
```

Write down, before you look: the phase the secrets file records, whether it still holds the old
cluster CA's key, how many cluster CA certificates each client file carries, whether the node
issuer's key changed, and which CA issued the certificate of `during.json`. Then read the files:

```sh
(
cd /tmp/course-rotation
jq '.rotation | del(.crossSigned)' site.json
jq -c '.ca | {current: (.current | keys), accepted: (.accepted | map(keys))}' site.json
jq -r .clusterCA before.json | grep -c BEGIN
jq -r .clusterCA during.json | grep -c BEGIN
for f in site.json.prev site.json; do
  jq -r .nodeIssuer.current.certificate $f | openssl x509 -noout -pubkey |
    openssl sha256
done
jq -c '[.trustGeneration, .revocations.version, .revocations.signature[0:12]]' \
  site.json.prev site.json
jq -r .ca.current.certificate site.json > new-ca.pem
jq -r .certificate during.json | openssl verify -CAfile new-ca.pem
jq -r .certificate before.json | openssl verify -CAfile new-ca.pem
)
```

The parentheses keep the shell in the checkout, where the later commands run.

??? success "What the rotation printed and what the files hold"

    The times are those of one run, at 10:57:07 UTC on 23 December 2026:

    ```text
    /tmp/course-rotation/site.json records rotation site/ca; the previous version is /tmp/course-rotation/site.json.prev; /tmp/course-rotation/site.pub.json holds the new public half
    site/ca: the accept phase
    site/ca: every node applied the accept phase
    site/ca: the switch phase
      no node renews node certificates itself; chalkctl node renew issues them from the new node issuer
    site/ca: every node applied the switch phase
    site/ca: the refresh phase
    site/ca: every node applied the refresh phase
    rotation site/ca: the finish waits for 1 guard:
      clientCertificates: the finish waits until 2027-12-23T11:57:07Z, when the last client certificate of the old cluster CA expires (longest certificate lifetime 8760h0m0s)
    chalkctl rotate site/ca --resume finishes the rotation once they pass; --finish-now finishes it now.
    ```

    ```text
    {
      "target": "ca",
      "phase": "refresh",
      "applied": true,
      "begun": "2026-12-23T10:57:07.307310935Z",
      "accepted": "2026-12-23T10:57:07.308868386Z",
      "switched": "2026-12-23T10:57:07.311018581Z",
      "refreshed": "2026-12-23T10:57:07.313118056Z"
    }
    {"current":["certificate","key"],"accepted":[["certificate"]]}
    1
    2
    SHA2-256(stdin)= a02bae1c838656fe7516f626f33fcbe7f0bf330049731f67beaf0e21a55b83d7
    SHA2-256(stdin)= a02bae1c838656fe7516f626f33fcbe7f0bf330049731f67beaf0e21a55b83d7
    [1,1,"MEYCIQC+Sh+h"]
    [3,1,"MEYCIQDRHKgC"]
    stdin: OK
    O=reader, CN=before
    error 20 at 0 depth lookup: unable to get local issuer certificate
    error stdin: verification failed
    ```

    The record is in the refresh phase, applied, and the guard's time is the `switched` time
    plus 8760 hours plus one hour. The old CA is kept as a certificate without a key. The file
    from before the rotation carries one CA and the file issued during it two. The node issuer
    has the key it had, under a certificate that the new CA signed. The trust generation rose
    twice, at the begin and at the switch. The revocation list kept its version and got a new
    signature. The new CA issued the certificate of `during.json`, although the old CA is still
    trusted. Both CAs carry the same subject here, because a cluster CA's subject names the
    month it was made in.

Now ask for the finish twice, and predict what the file records afterwards:

```sh
nix run .#chalkctl -- rotate site/ca --resume --file=/tmp/course-rotation/site.yaml
nix run .#chalkctl -- rotate site/ca --finish-now --file=/tmp/course-rotation/site.yaml
jq -c '[.rotation, .ca.accepted, .trustGeneration]' /tmp/course-rotation/site.json
```

??? success "The finish"

    `--resume` prints the guard again and changes nothing. `--finish-now` passes it:

    ```text
    rotation site/ca: --finish-now passes 1 guard without waiting for it:
      clientCertificates: the finish waits until 2027-12-23T11:57:07Z, when the last client certificate of the old cluster CA expires (longest certificate lifetime 8760h0m0s)
    site/ca: the finish phase
    site/ca: every node applied the finish phase
    rotation site/ca is finished: every node trusts the new value alone; the version from before the rotation is /tmp/course-rotation/site.json.prev; /tmp/course-rotation/site.pub.json holds the new public half
    Client files issued before the switch whose certificates have not expired, as after a finish forced before then, are refused now; those issued during the rotation still trust the old cluster CA besides the new one when they verify the nodes, so whoever holds the old CA's key could pose as a node to them. After a leak of the old CA's key, issue them again with chalkctl client new --cluster site.
    [null,null,5]
    ```

    The record and the old CA are gone. The trust generation rose twice more, when the finish
    began and when the rotation ended. `site.json.prev` still holds the old CA's key.

### Observe: revoke a name and retire another

About 15 minutes, after the exercise above. Revoke the name of `during.json`, and read the list
and the certificate's start:

```sh
nix run .#chalkctl -- node revoke during --reason="laptop lost" \
  --file=/tmp/course-rotation/site.yaml
jq -r .revocations.list /tmp/course-rotation/site.json | base64 -d
jq -r .certificate /tmp/course-rotation/during.json | openssl x509 -noout -startdate
```

Work out from the two times whether a node that holds this list refuses the file. Then predict
which of these four commands succeed:

```sh
nix run .#chalkctl -- client new --name=during --role=reader \
  --file=/tmp/course-rotation/site.yaml --out=/tmp/course-rotation/during-2.json
nix run .#chalkctl -- node revoke w7 --retire --file=/tmp/course-rotation/site.yaml
nix run .#chalkctl -- client new --name=w7 --role=reader \
  --file=/tmp/course-rotation/site.yaml --out=/tmp/course-rotation/w7.json
nix run .#chalkctl -- node unrevoke w7 --file=/tmp/course-rotation/site.yaml
```

??? success "The list and the four results"

    ```text
    revocations v2: certificates of during issued before 2026-12-23T10:57:14Z are revoked
    trust generation 5 → 6
    pushed to 0 of 0 nodes
    {"version":2,"entries":[{"name":"during","issuedBefore":"2026-12-23T10:57:14Z","reason":"laptop lost"}]}
    notBefore=Dec 23 09:57:07 2026 GMT
    ```

    The certificate was issued at `notBefore` plus one hour, 10:57:07, which is before the
    cutoff. A node refuses it. The two commands for `during` and the retiring succeed, and the
    two for `w7` after it fail:

    ```text
    wrote /tmp/course-rotation/during-2.json for during with the reader role; its certificate expires on 2027-12-23
    retired: w7. The name can never be issued again.
    trust generation 6 → 7
    pushed to 0 of 0 nodes
    chalkctl: w7 is retired; a retired name can't be issued again. Give the machine a new name
    chalkctl: w7 is retired, and retired names can't be restored; a replacement node needs a new name
    ```

    The new file for `during` was issued three seconds after the revoke, past the cutoff. Run
    within the second of the revoke, `client new` refuses instead:

    ```text
    chalkctl: during's cutoff 2026-12-23T10:56:41Z lies ahead; it is renewed after it
    ```

### Read: what holds a rotation together

About 30 minutes. Read `TestRotateClusterCA` in `pkg/chalkctl/rotate_test.go`,
`caRotations.Converge` and `FinishGuards` in `pkg/sdk/rotation/ca.go`, `verifyTrust` in
`pkg/chalkd/nodecert.go` and `newer` in `pkg/chalkd/revocation.go`. Answer:

1. The test's cluster has four nodes. Add the line `t.Log("\n" + l.ta.stdout.String())` after
   the first `l.rotate("lab/ca")` and run
   `go test ./pkg/chalkctl -run 'TestRotateClusterCA$' -v`. Which nodes does the switch phase
   name, and why those alone? Undo the change afterwards.
2. `FinishGuards` counts from `Switched` and adds `pki.ClockSkew`. Why not from the begin, and
   what is the hour for?
3. `verifyTrust` checks the node's own certificate against the cluster CAs of a new bundle. If
   chalkctl skipped the refresh, which delivery would a node refuse?
4. `newer` takes the bundle's list when it has the version of the list the node holds. Which
   phase of a rotation depends on that?

??? success "Answers"

    1. The two that hold the node issuer:

        ```text
        lab/ca: the switch phase
          cp1 renews node certificates with the new node issuer
          cp2 renews node certificates with the new node issuer
        lab/ca: every node applied the switch phase
        ```

        `Converge` hands the switch to `switchNodeIssuer`, which asks the test's flavor for the
        nodes that hold the node issuer and delivers their materials. The other nodes hold
        nothing that the switch changes.
    2. `ClientCA` issues client files from the old CA until every node has applied the accept,
       and chalkctl's own admin certificates come from the current CA until the switch. So the
       switch is the last moment at which the old CA issued. The hour covers a host whose clock
       runs ahead: its certificate expires later by that difference.
    3. The trust bundle of the finish, which holds the new CA alone. The node's chain would
       still carry the node issuer's certificate that the old CA signed, so the check fails
       with `the cluster CAs do not verify the node's certificate`. The node keeps both CAs,
       and the phase is not applied. The driver guards against it too: in the finish,
       `refreshLateNodeCertificates` first gives a certificate to a node that serves none of
       the new node issuer.
    4. The finish of a cluster CA's rotation. The switch signed both lists anew with the new
       key, at the versions they had, and the finish's bundle carries them with the new CA as
       the only root. If the node kept its own copies, the bundle's CAs would not verify them,
       and `verifyTrust` would refuse the bundle.

### Change: pin three peers

About 25 minutes. `TestRevokedPeerRefused` in `pkg/chalkd/revocation_test.go` serves a node whose
lists revoke `cp2` at `cutoff` and retire `w7`. A peer that the lists refuse gets
`connect.CodeUnauthenticated`. A node peer that passes has the role `node`, which may not call
`Info`, and gets `connect.CodePermissionDenied`. Add this loop at the end of the test, and
replace each `0` with the code you predict:

```go
for _, peer := range []struct {
	name   string
	issued time.Time
	want   connect.Code
}{
	{"cp2", cutoff, 0},                 // issued in the cutoff's own second
	{"cp1", issued, 0},                 // another name, issued before the cutoff
	{"w7", cutoff.Add(time.Minute), 0}, // a retired name, issued after the cutoff
} {
	conn := dial(t, addr, nodePair(t, c.nodeIssuer, peer.name, peer.issued))
	if got := call(conn, "Info"); got != peer.want {
		t.Errorf("%s issued %s: Info %v, want %v",
			peer.name, peer.issued.Sub(cutoff), got, peer.want)
	}
	conn.Close()
}
```

```sh
nix develop --command go test ./pkg/chalkd -run 'TestRevokedPeerRefused$'
```

The exercise is done when the test passes with your three codes.

??? note "A hint"

    Read the excerpt of `Refuses` above with each certificate in mind. Then read `Revoke` in
    `pkg/clustersecrets/revocation.go` for the second that a cutoff names.

??? success "The three results"

    A wrong prediction fails the test with the real result, as here for three wrong ones:

    ```text
    revocation_test.go:289: cp2 issued 0s: Info permission_denied, want unauthenticated
    revocation_test.go:289: cp1 issued -30m0s: Info permission_denied, want unauthenticated
    revocation_test.go:289: w7 issued 1m0s: Info unauthenticated, want permission_denied
    ```

    A certificate issued in the cutoff's own second passes, because the lists refuse what was
    issued before the cutoff. That is no gap: `Revoke` sets the cutoff to the second after the
    one it runs in, so a certificate of that second was issued after the revoke. `cp1` passes
    whenever it was issued, because the lists go by name. `w7` is refused whenever it was
    issued, because a retired name has no cutoff to pass.

## Next

[Upgrades, rollback and runs](upgrades-rollback-and-runs.md) is chapter 7. Its runs take the run
lock that a rotation and a revocation take.

To go on from here:

- [Rotations](../../operate/rotations.md) and [Revocation](../../operate/revocation.md) are the
  guides for an operator who does either on a cluster.
- [Secure Boot and TPM sealing](secure-boot-and-tpm-sealing.md) is the deep dive on the keys
  that sign an image and seal a disk, which no rotation of this page replaces.
