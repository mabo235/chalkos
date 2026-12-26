---
title: "The node API"
description: "Chapter 6 of the course: mutual TLS, the cluster CA, the node issuer and what each client role may call"
---

# The node API

Chapter 6 of [the course](../index.md). It takes about 40 minutes: 15 for this page and 25 for
its readings. The homework is optional.

## The problem

Nobody logs in to a node, so chalkd's API is the only way to install, configure and upgrade it.
Whoever may call the API as an admin holds the node: its config, its secrets and its disks. On
every call the API must decide who is calling and what that caller may do, with no user database
on the node and no server beside the cluster. It must also serve a machine that has no
certificate yet, because every node starts as one.

## The picture

chalkd reads everything it knows about a caller from the caller's certificate. Four ideas carry
the mechanism:

- A cluster has two CAs, and the secrets file holds both keys. The cluster CA issues the client
  certificates and the node issuer, and its key never reaches a node. The node issuer issues node
  certificates and nothing else.
- A certificate is a caller's whole identity. chalkd takes the role from the chain: the
  Organization of a certificate that the cluster CA issued, or `node` for one that chains through
  the node issuer. A node keeps no list of users.
- chalkd runs in one of two modes, and the file `installed` on STATE decides which. In maintenance
  mode it offers the install. In normal mode it serves an installed node.
- One table gives each method its modes and its least role, and says whether the method changes
  the node. Every call passes the same checks in the same order.

Choose a credential to see what it may call, or a group of methods to see who may call it.

<figure class="course-figure" id="fig-access">
--8<-- "docs/how-it-works/course/figures/api-access.svg"
<figcaption>The credentials of a cluster and the groups of methods of the node API. A dashed arrow issues a certificate, and a solid arrow calls chalkd.</figcaption>
</figure>

<div class="course-explore" data-figure="fig-access" markdown>

Cluster CA { data-part="cluster-ca" data-lit="t-issuer t-clients node-issuer client-admin client-operator client-reader" }
:   The root of a cluster's node API. `chalkctl gen secrets` makes it once, and it lives ten
    years. It issues the client certificates, with the role in their Organization, and one
    intermediate, the node issuer. Its key never reaches a node. A node holds its certificate
    alone, to verify clients with.
    [Certificates](../node/certificates.md) describes both CAs.

Node issuer { data-part="node-issuer" data-lit="t-issuer t-node node-cert" }
:   An intermediate of the cluster CA that lives five years and issues node certificates. Its path
    length of 0 forbids a CA below it. chalkd gives every certificate that chains through it the
    role `node`, whatever its Organization says. A flavor may let some nodes hold its key, so that
    nodes renew their certificates without the operator. Whoever takes over such a node can issue
    node certificates of its cluster, and no certificate of another role.

Secrets file { data-part="secrets" data-lit="cluster-ca node-issuer f-secrets g-read g-operate g-config g-install g-hooks" }
:   Holds the keys of both CAs. A command that reads it issues itself an admin certificate that
    lives one hour and exists only in memory. `chalkctl install`, `config apply`, `client new` and
    rotations need the file itself, because they issue certificates or deliver keys.

Admin { data-part="client-admin" data-lit="f-admin g-read g-operate g-config g-install g-hooks" }
:   A client file with one certificate whose Organization is `admin`, its key and the cluster CA
    certificates. It may call every method but the node's own renewal. It holds no CA key, so it
    issues nothing. A node in maintenance mode accepts it only when the image's Bootstrap CA is
    the cluster CA, or when the image carries none.

Operator { data-part="client-operator" data-lit="f-operator g-read g-operate g-hooks" }
:   The role for running a cluster from day to day: a reader's access, and reboots, upgrades and
    image rollbacks. An operator's upgrade carries no config, because config needs the admin role.
    With Secure Boot enforced, an operator rolls out only images that the holder of the db key
    signed.

Reader { data-part="client-reader" data-lit="f-reader g-read g-hooks" }
:   Reads a node's information, status, disks and logs, and runs the diagnostics of readers. It
    changes nothing, so it is the file to hand to monitoring.

Node certificate { data-part="node-cert" data-lit="node-issuer t-node f-node g-renew g-hooks" }
:   What chalkd serves in normal mode. The node issuer issues it for the node's name in the
    cluster files, and chalkctl delivers the first one at install. It is on STATE, as
    `/state/chalkd/node.pem`. A node also presents it to other nodes of its cluster, as a client
    with the role `node`. That role allows `IssueNodeCertificate` and the hooks a flavor gives it,
    and nothing else.

Console { data-part="console" data-lit="f-console g-read g-hooks" }
:   The program on the machine's screen. It calls the same API through the socket
    `/run/chalkd/console.sock`, which only root can open, without TLS and without a role. Each
    method says instead whether the console may call it. The console reads what a reader reads
    and runs the image's read hooks. While the image allows its actions, it also calls `Reboot`,
    `Shutdown`, `RollbackImage` and `RollbackConfig`, and clears the fence.

Read { data-part="g-read" data-lit="client-reader client-operator client-admin secrets console f-reader f-operator f-admin f-secrets f-console" }
:   The methods that change nothing: `Info`, `Disks`, `Contract`, `Logs`, `Diagnostics` and
    `RunDiagnostic` in both modes, `Status` in normal mode and `SecureBootDrivers` in maintenance
    mode. A reader may call them all. `RunDiagnostic` also needs the role the diagnostic names,
    which its handler checks.

Operate { data-part="g-operate" data-lit="client-operator client-admin secrets f-operator f-admin f-secrets" }
:   The methods that take a node down or give it another image. `Reboot` and `Shutdown` are served
    in both modes, and `Upgrade`, `ActivateImage`, `DeactivateImage`, `RollbackImage` and `Fence`
    in normal mode. Each of them changes the node, so on an installed node each call carries a
    fencing token. An `Upgrade` that carries config needs the admin role.

Configure { data-part="g-config" data-lit="client-admin secrets f-admin f-secrets" }
:   The methods that deliver, read, confirm and roll back config, reset a volume and update the
    trust, in normal mode alone. They need the admin role for what they carry or reveal: config
    names a node's networks, volumes and secrets. All but `GetConfig` are fenced.

Install { data-part="g-install" data-lit="secrets client-admin f-secrets f-admin" }
:   `Install` and `EnrollSecureBoot`, in maintenance mode alone. In that mode chalkd trusts no
    cluster CA yet. It accepts the clients of the Bootstrap CA its image carries, or any client
    as an admin when the image carries none. On an installed node both methods fail with
    `the node is installed`.

Hooks { data-part="g-hooks" data-lit="client-reader client-operator client-admin secrets node-cert console f-reader f-operator f-admin f-secrets f-node f-console" }
:   `HookService.Run` runs one hook of the image's flavor, in normal mode. The table admits a
    reader, and the handler then checks the role that the hook itself declares. A hook of the role
    `node` admits the node certificates of the node's own cluster alone.
    [Extension points and flavors](extension-points-and-flavors.md), chapter 8, covers hooks.

Renew { data-part="g-renew" data-lit="node-cert f-node t-node" }
:   `IssueNodeCertificate`, in normal mode, for the role `node` alone. A node that holds the node
    issuer signs a new certificate for a calling node of its cluster. It signs for the names of
    the caller's current certificate, whatever the request names. No admin may call it.

</div>

### One request through chalkd

An operator's `chalkctl node reboot` of the installed node `node1` ends in one call of `Reboot`.
Step through that call, and then through two calls that chalkd refuses. Before each step, ask what
chalkd knows about the caller so far.

<figure class="course-figure" id="fig-request">
--8<-- "docs/how-it-works/course/figures/api-request.svg"
<figcaption>A call of Reboot on its way through chalkd, and the files on STATE that each check reads.</figcaption>
</figure>

<div class="course-steps" data-figure="fig-request" markdown>

1. chalkctl opens a TLS 1.3 connection to port 50000 and presents the certificate of the client
   file, issued for the name `alice`. chalkd serves its node certificate. chalkctl verifies it
   with the cluster CA certificates in the client file, and chalkd verifies the client's with the
   cluster CAs on STATE.
   { data-lit="chalkctl client f-call node-pem f-pem trust f-trust" data-set="s-tls=trusted" data-text="s-tls-note='both chains lead to the cluster CA'" }
2. chalkctl sends the request `Reboot`, with the fencing token of its command in a header. chalkd
   verifies the client's chain again, against the cluster CAs it trusts at this moment, and checks
   the name `alice` against the revocation lists. A connection that stays open keeps no access
   past a rotation or a revocation.
   { data-lit="chalkctl token trust f-trust" data-set="s-verify=trusted" data-text="s-verify-note='verifies now; alice is not revoked'" }
3. chalkd takes the role from the chain. The cluster CA issued the certificate directly, so the
   role is its Organization, `operator`.
   { data-lit="client s-verify" data-text="s-verify-note='issued by the cluster CA: operator'" }
4. The table says that `Reboot` is served in both modes. STATE holds the file `installed`, so this
   chalkd runs in normal mode, and the call passes.
   { data-lit="installed f-installed" data-set="s-mode=trusted" data-text="s-mode-note='normal mode serves Reboot'" }
5. The table says that `Reboot` needs the operator role. The caller has it, and an admin would
   pass too.
   { data-set="s-role=trusted" data-text="s-role-note='needs operator; the caller has it'" }
6. `Reboot` changes the node, so on an installed node chalkd admits it by its token. chalkctl
   raised `node1` to `site/7` before this call. The call carries the same token from the same
   executor, and passes.
   { data-lit="token fence-file f-fence" data-set="s-fence=trusted" data-text="s-fence-note='site/7 is the newest token'" }
7. The handler runs. chalkd answers first, and then reboots the node.
   { data-lit="f-reply" data-set="s-handler=trusted reply=trusted effect=active" data-text="s-handler-note='Reboot' reply=OK reply-note='the node reboots'" }
8. Someone else sends the same request with a reader's client file. The handshake, the
   certificate and the mode pass as before. The role check refuses the call with
   `PERMISSION_DENIED` and `/chalkos.node.v1.NodeService/Reboot needs the operator role`. chalkd
   never looks at the token.
   { data-lit="client f-reply" data-set="s-role=refused s-fence=inactive s-handler=inactive reply=refused effect=absent" data-text="client='reader client file' s-verify-note='issued by the cluster CA: reader' s-role-note='needs operator; the caller is a reader' s-fence-note='not reached' s-handler-note='not reached' reply=PERMISSION_DENIED reply-note='needs the operator role'" }
9. A third call comes from an operator's older command, which took the token `site/6`. Every
   check passes up to the fence. `site/6` is older than the token the node holds, so chalkd
   refuses the call with `FAILED_PRECONDITION` and the reason `STALE_FENCE`.
   [Upgrades, rollback and runs](upgrades-rollback-and-runs.md), chapter 7, shows two runs that
   meet this way.
   { data-lit="client token fence-file f-fence f-reply" data-set="s-role=trusted s-fence=refused" data-text="client='operator client file' token=site/6 s-verify-note='issued by the cluster CA: operator' s-role-note='needs operator; the caller has it' s-fence-note='site/6 is older than site/7' reply=FAILED_PRECONDITION reply-note='the reason STALE_FENCE'" }

</div>

The order of the checks is part of the design. The certificate comes before the mode, so a client
that the node refuses does not learn whether the node is installed. The role comes before the
fence, so a caller without the role cannot raise a node's fence and stop someone else's run.

### A node that is not installed

Both figures show an installed node. A machine that is not installed has no node certificate and
trusts no cluster CA, so neither side can verify a chain. chalkd serves a self-signed certificate
and prints its fingerprint on the console, and chalkctl compares the fingerprint before it sends
anything. chalkd in turn accepts the clients of the Bootstrap CA that its image carries, or any
client when the image carries none. `Install` then delivers the node certificate and the trust
bundle. An installed node never returns to maintenance mode: a chalkd that cannot read STATE
fails and restarts instead.

## Read

Read these sections in this order. They take about 25 minutes. Each one comes with something to
look for.

1. [The installed marker decides chalkd's mode](../node/architecture.md#the-installed-marker-decides-chalkds-mode),
   2 minutes. Look for the three outcomes of a start that are not normal mode.
2. [The cluster CA issues clients and the cluster's node issuer](../node/certificates.md#the-cluster-ca-issues-clients-and-the-clusters-node-issuer)
   and the two sections after it, 3 minutes. Look for the two limits on the node issuer that keep
   a stolen one from issuing an admin.
3. [chalkd checks the role of every request](../node/security.md#chalkd-checks-the-role-of-every-request),
   3 minutes. Look for why an upgrade sometimes needs the admin role, and for what a reader still
   sees of a node's config.
4. [Clients authenticate with the secrets file or a client file](../node/security.md#clients-authenticate-with-the-secrets-file-or-a-client-file),
   2 minutes. Look for what a command that reads the secrets file leaves behind.
5. [A node in maintenance mode is trusted by its fingerprint](../node/security.md#a-node-in-maintenance-mode-is-trusted-by-its-fingerprint),
   3 minutes. Look for what `--insecure` still protects, and for what an image without a Bootstrap
   CA does not.
6. [The trust bundle names the node's cluster](../node/trust.md#the-trust-bundle-names-the-nodes-cluster),
   2 minutes. Look for the part of the bundle that the image's services may read.
7. [Who renews a node certificate](../node/certificates.md#who-renews-a-node-certificate),
   3 minutes. Look for the three ways, in order, and for the node that no way reaches.
8. [The console acts for whoever sits at the machine](../node/security.md#the-console-acts-for-whoever-sits-at-the-machine),
   2 minutes. Look for the one thing only the console may do.
9. [Methods](../../reference/access.md#methods), 3 minutes. Find `Fence`, `GetConfig` and
   `SecureBootDrivers` in the table, and say why each has the role it has.
10. [Fencing tokens order the executors](../../contribute/internals/node-api.md#fencing-tokens-order-the-executors),
    up to "Fences are per node", 3 minutes. Look for why an equal token passes from one executor
    alone, and for the second time a call's token is checked.

## In the code

One table and the authoriser that walks it make every decision. The other packages issue, store
and present the credentials:

| Mechanism | Code |
| --- | --- |
| The CAs, what each one issues, a client's role and what a role allows | `pkg/pki`, above all `roles.go` |
| The secrets file, client files and where chalkctl finds them | `pkg/clustersecrets`, `pkg/clientfile`, `pkg/chalkctl/credentials.go` |
| chalkctl's connection to a node in either mode, and the token's headers | `pkg/client` |
| The mode a starting chalkd picks | `loadCredentials` in `pkg/chalkd/daemon/daemon.go` |
| Each method's modes, least role, console access and fencing | `permissions` in `pkg/chalkd/server.go` |
| The role of each request and the order of the checks | `Handler` and `authorizer` in `pkg/chalkd/server.go` |
| Fencing tokens on the node | `pkg/chalkd/fence.go`, `pkg/fencefile` |
| The node certificate, its renewal and the revocation lists | `pkg/chalkd/nodecert.go`, `renew.go`, `issue.go`, `revocation.go`, `pkg/trustlists` |
| The console's socket | `pkg/chalkd/console.go` |
| The API's methods and messages | `api/chalkos/node/v1/node.proto` |

[The node API in code](../../contribute/internals/node-api.md) follows a new method from the proto
file to its permission entry, and [Packages and programs](../../contribute/packages.md) describes
each package.

## Check yourself

Answer each question before you open it.

??? question "A reader's client file calls Install on an installed node. Does the refusal name the role or the mode?"

    The mode. chalkd checks the mode before the role, and `Install` is served in maintenance mode
    alone, so the call fails with `the node is installed`. An admin gets the same answer. Only a
    client whose certificate does not verify is refused earlier, and learns nothing about the
    mode.

??? question "A node that holds its cluster's node issuer is taken over. The attacker signs a certificate whose Organization is admin. What may that certificate call?"

    What any node certificate may call: `IssueNodeCertificate` and the hooks of the role `node`,
    on the nodes of that cluster. chalkd gives a certificate that chains through the node issuer
    the role `node` and never reads its Organization. The attacker cannot sign a CA either,
    because the node issuer's path length is 0. A rotation of the cluster's `node-issuer` ends
    the access.

??? question "A dashboard reads a node's logs over one connection that stays open for weeks. The operator revokes the dashboard's name. When does the stream end?"

    When the node receives the new revocation list. chalkd verifies the certificate of every
    request, but a stream of `Logs` is one request that never ends. So when a node's trust
    changes, chalkd checks every open connection again and closes those that a list now refuses.
    A node that was unreachable keeps serving the stream until its next delivery brings the list.

??? question "An image built without a Bootstrap CA boots on a network that other people can reach. What can a stranger do before the operator installs it?"

    Everything an admin can do in maintenance mode. chalkd checks no client certificate and
    treats every client as an admin, so the stranger can install the node with a config and a CA
    of their own, run every diagnostic, and enrol Secure Boot keys in firmware that is in Setup
    Mode. Nothing stops this until the node is installed. An image with a Bootstrap CA accepts
    only the clients of that CA.

??? question "The console has no certificate. Why may a person at the keyboard reboot the node, but not read its config?"

    A call on the console's socket has no role, so the role column of the table does not apply.
    Each method says instead whether the console may call it. `Reboot` is one of the console's
    actions, and `GetConfig` is not open to the console at all. Whoever reaches the keyboard
    also reaches the machine's reset button, so the action gives them nothing new. A node's
    config would: it names the node's networks, volumes and secrets.

## Homework

Each exercise stands alone and needs a checkout of chalkos and Nix, and no virtual machine.

### Observe: issue a client file and read it

About 20 minutes. Run it in the development shell, which `nix develop` opens and which has jq and
openssl. The commands make a cluster's secrets in a scratch directory and reach no node.

```sh
mkdir -p /tmp/course
nix run .#chalkctl -- gen secrets --cluster=site --plaintext --out=/tmp/course
nix run .#chalkctl -- client new --name=alice --role=reader \
  --secrets=/tmp/course/site.json --out=/tmp/course/alice.json
```

Write down, before you look: the subject and the issuer of alice's certificate, the first and the
last moment it is valid, and which keys `alice.json` holds. Then predict two properties of the
node issuer's certificate: whether it may sign a CA, and what a certificate it signs may be used
for. Now read both:

```sh
jq -r .certificate /tmp/course/alice.json | openssl x509 -noout -subject -issuer -dates
jq -c keys /tmp/course/alice.json
jq -r '.nodeIssuer[0]' /tmp/course/site.pub.json |
  openssl x509 -noout -subject -issuer -ext basicConstraints,extendedKeyUsage
```

??? success "What the files hold"

    The dates are those of the run that wrote this page, at 10:43:23 UTC on 23 December 2026:

    ```text
    subject=O=reader, CN=alice
    issuer=CN=chalkos cluster CA site 2026-12
    notBefore=Dec 23 09:43:23 2026 GMT
    notAfter=Dec 23 10:43:23 2027 GMT
    ["certificate","cluster","clusterCA","key","name","role","version"]
    subject=CN=chalkos node issuer site 2026-12
    issuer=CN=chalkos cluster CA site 2026-12
    X509v3 Extended Key Usage:
        TLS Web Server Authentication, TLS Web Client Authentication
    X509v3 Basic Constraints: critical
        CA:TRUE, pathlen:0
    ```

    The role is the Organization of the subject, and the cluster CA is the issuer, with no
    intermediate. The certificate starts an hour before it was issued, for nodes whose clocks run
    behind, and ends a year after it was issued. The file holds one key, the client's own, and
    the cluster CA's certificate without its key. The node issuer is a CA with a path length of 0,
    so it signs no CA, and what it signs serves TLS servers and clients alone.

### Read: follow a refused call

About 30 minutes. Read `Handler`, `authorizer.check` and `authorizer.intercept` in
`pkg/chalkd/server.go`, and `TestAuthorisation` in `pkg/chalkd/server_test.go`. Answer:

1. In `TestAuthorisation`, a node of another cluster calls `Install` on an installed node and gets
   `unauthenticated`, not `the node is installed`. Which lines of `check` decide that, and what
   would the other order reveal?
2. `Handler` sets the header `Connection: close` when a client's certificate does not verify.
   The call is refused anyway. What is the header for?
3. `RunDiagnostic` needs the reader role in the table, and yet a reader cannot run the diagnostic
   `ping`. Where is that decided, and why not in the table?
4. `ApplyConfig` is fenced, but its dry run passes without a token. `intercept` runs before the
   request is read. How does it decide?
5. Change the role of `Logs` in `permissions` to `pki.RoleOperator` and run
   `go test ./pkg/chalkd -run TestNodeAPIPermissions`. What does the test compare the table with,
   and why does chalkos keep the two in step? Undo the change afterwards.

??? success "Answers"

    1. The two lookups of `unverifiedKey` and `refusedPeerKey`, which come before the comparison
       with `a.s.Mode`. In the other order, anyone who reaches port 50000 with any certificate
       could tell an installed node from one that waits for an install.
    2. The certificate will not verify on that connection again. The header makes the client open
       a new connection, whose handshake uses the cluster CAs the node trusts now.
    3. In the handler, `pkg/chalkd/diagnostics.go`, which refuses with
       `the diagnostic ping needs the operator role`. The table is keyed by the method alone and
       cannot see which diagnostic a request names. `Upgrade` checks the admin role for a header
       with config in its handler for the same reason.
    4. It cannot, so it defers. A permission with `Unfenced` makes `intercept` wrap the stream in
       `admitOnReceive`, which admits the call by its token once the first request is read, and
       lets a dry run pass.
    5. With the comment of each method in `node.proto`:

        ```text
        server_test.go:927: the comment of Logs says "Available in maintenance and normal mode to readers.", the permission is [MODE_MAINTENANCE MODE_NORMAL] to operator of the flavor ""
        ```

        The API reference is generated from those comments, so the test keeps the published
        role of a method equal to the one chalkd enforces.

### Change: pin three refusals

About 30 minutes. `TestAuthorisation` holds, for each mode and role, the result of a call to each
method. Three cases are missing. Predict the result of each: `connect.CodePermissionDenied`,
`connect.CodeFailedPrecondition` or `0` for a call that passes.

- In the case `normal`, an operator calls `Install`.
- In the case `maintenance with cluster CA`, a reader calls `Reboot`.
- In the same case, a reader calls `Fence`.

Add each as an entry to the map of its role, in the form of the entries beside it, such as
`"Status": 0`, and run the test:

```sh
nix develop --command go test ./pkg/chalkd -run TestAuthorisation
```

The exercise is done when the test passes with your three entries.

??? note "A hint"

    Walk each call through `authorizer.check` in order. The first check that fails names the
    result, and the later ones never run.

??? success "The three results"

    A wrong prediction fails the test with the real result, as here for three wrong ones:

    ```text
    server_test.go:683: Install as "operator": code failed_precondition, want permission_denied
    server_test.go:683: Fence as "reader": code failed_precondition, want permission_denied
    server_test.go:683: Reboot as "reader": code permission_denied, want failed_precondition
    ```

    `Install` is not served in normal mode, and `Fence` is not served in maintenance mode, so the
    mode refuses both before the role is looked at. `Reboot` is served in both modes and needs the
    operator role, so the role refuses the reader.

## Next

[Upgrades, rollback and runs](upgrades-rollback-and-runs.md) is chapter 7. It uses the methods of
the group Operate to give a node a new image, and fencing tokens to keep two runs apart.

To go deeper from here:

- [Rotation and revocation](rotation-and-revocation.md) is the deep dive on replacing a CA and
  on taking access away.
- [A rotation replaces a CA in four phases](../node/certificates.md#a-rotation-replaces-a-ca-in-four-phases)
  covers how a cluster CA is replaced while every node stays reachable.
- [Revocation lists refuse certificates by name](../node/trust.md#revocation-lists-refuse-certificates-by-name)
  covers the two lists and how chalkd enforces them.
- [What each attacker position reaches](../node/security.md#what-each-attacker-position-reaches)
  lists what each credential gives an attacker and what stops them.
