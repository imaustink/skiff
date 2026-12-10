# Managed Macs: plan

Manage the personal Macs (laptops included) from the k3s cluster on the Pis,
with root on each Mac, through **custom resources** that Argo CD syncs from
git and a small daemon on each Mac reconciles.

Status:
- Design agreed on 2026-12-05.
- Phase 0 spike was done the same day. Its results are below; the code is in
  git history (`spike/` at 694e988).
- Phase 1 (this repo) works end to end in dev mode, and in root mode on a real
  Mac for the package, file, defaults and launchd kinds.

## Decision and why

| Option | Verdict |
|---|---|
| KubeEdge | **No.** Its latest release, v1.23.1, pins its own fork of Kubernetes 1.32. That is outside the kubelet skew allowed against our 1.37 control plane, and forward-porting means maintaining a fork of a fork. |
| OpenYurt (YurtHub) | Not needed. It exists to keep nodes working offline, and management doesn't need that (see below). |
| ferry joining k3s as a full node | Keep it **for workloads** on an always-on Mac. It runs as the user, not root, so it can't do system management. |
| Pods as launchd jobs (the first design) | **Dropped 2026-12-05.** It meant a Virtual Kubelet pod provider, the k3s agent tunnel, kubelet serving certs with a CSR approval per Mac per year, the client CA, kubelet-API auth and a command allowlist. All of that existed only to run pods, and a pod on a Mac is root on that Mac. |
| **CRDs plus a reconciler on each Mac** | **Chosen.** Argo CD applies resources (`HomebrewCask`, `MacDefaults`, `MacFirewall`…) to `mac-system`. Each Mac's daemon watches them, applies the ones that select it, and reports per Mac in `status.nodes`. Nothing is pushed to the Mac. |
| The reconciler as skiff's own pod | **Added 2026-12-10 (phase 6).** One fixed pod, not a pod provider: a `skiff` DaemonSet decides which Macs reconcile, and shows them as a workload (`get pods`, `describe`, `logs`). The Mac runs the skiff it has for that pod and refuses any other, so a pod still can't run anything on a Mac. `kubectl logs` uses k3s's agent tunnel and supervisor certificates (no CSR approvals), on a loopback-only kubelet API. |

**Why keep a Node at all?** For `kubectl get nodes`,
NotReady when a lid closes, and labels that resources select on with an
ordinary `nodeSelector`. skiff runs only Virtual Kubelet's node half
(v1.14.1, k8s.io v0.37.1 libraries): registration, labels and the lease.
The Node also gives each Mac a `system:node:mac-<host>` identity that the
Node authorizer and NodeRestriction already know how to limit, and the
TLS-bootstrap path k3s already has.

**Why offline doesn't matter:** desired state only changes when someone pushes
to git, and a Mac can only get that change once it's online. While it's
offline, the last applied state stays on disk. A closed lid costs a NotReady
node and nothing else.

## Architecture

```
Pis (k3s 1.37, Argo CD)                       each Mac
┌─────────────────────────────┐  Mac dials   ┌───────────────────────────────┐
│ CRDs skiff.kurpuis.com/*    │◄─────────────│ skiff run (root, launchd)     │
│ ns mac-system: resources    │ :6443 watch, │  node: Node, labels, lease    │
│ Node mac-<host> (pods: 0,   │ status SSA,  │  controller: watch, order,    │
│   NoSchedule taint)         │ lease        │   apply, report, ledger       │
│ VAP skiff-status-owner      │              │  /etc/skiff /var/lib/skiff    │
└─────────────────────────────┘              │  /var/log/skiff               │
                                             └───────────────────────────────┘
```

- Every connection is the Mac dialing out to `:6443`. No kubelet port, no
  tunnel, no serving cert. The InternalIP is informational.
- Node `mac-<hostname>`. Labels: `kubernetes.io/{hostname,os=darwin,arch}`,
  `skiff.kurpuis.com/managed=true`, and facts: `…/macos`, `…/macos-major`,
  `…/model`, `…/laptop`. Annotation `…/serial`. Taint
  `skiff.kurpuis.com/managed=true:NoSchedule`. `os=darwin` keeps the
  `os=linux` DaemonSets off; the taint keeps off the ones with no selector
  (Q6). A pod that lands anyway is never run.
- **Status.** `status.nodes` is a `listType=map` keyed by `name`. Each Mac
  writes only its own entry by server-side apply, field manager
  `skiff-<node>`. The `skiff-status-owner` ValidatingAdmissionPolicy denies a
  `system:node:*` user any status update that changes another entry.
- **Access.** ClusterRole `skiff-mac` (bound to `system:nodes`): read every
  skiff kind, update their status. Secrets and ConfigMaps only through a
  per-Mac RoleBinding to `skiff-mac-content` in `mac-system`.
- **Controller.** Dynamic informers on each kind in one namespace, one
  worker. Order: system kinds, taps, formulae/casks, App Store, files,
  defaults, launch services, scripts. Backoff 15 s to 10 min. Full resync
  every 15 min and on any change of the Node's labels. One-per-Mac kinds:
  the oldest resource wins, the others report `Conflict`.
- **Ledger** (`/var/lib/skiff/ledger.json`): per resource, the undo record
  for `removeOnDelete` and reconciler state (a script's last hash and run).
  Deleting a resource, or a Mac no longer matching it, runs the undo if
  `removeOnDelete` is set, and otherwise leaves the Mac as it is.
- **Local veto.** `disabledKinds` in `/etc/skiff/config.yaml`. Those report
  `Disabled`.
- **Dev mode** (`--dev-root DIR`): unprivileged, every path under DIR,
  root-only changes report `RequiresRoot` with what they would do. This is
  how Phase 1 was tested.

## Work, in order

### Phase 0: spike on a disposable cluster (done)

Run on a disposable ferry 1.37.0 cluster, then on a throwaway k3s
v1.37.3+k3s1 control plane. The live cluster was not touched. It was built
for the pod design. **What still applies to the CRD design:** TLS bootstrap
from K10 and F10 tokens (item 8), lease and NotReady behaviour, VK's
`kubernetes.io/role` label being refused (3), and size. **What no longer
applies:** the placement VAP, the tunnel (5), serving certs (6) and the
client CA (7). skiff serves nothing.

#### Phase 0 results (2026-12-05), as recorded

Run on a disposable ferry 1.37.0 cluster, then on a throwaway k3s
v1.37.3+k3s1 control plane (`server --disable-agent`, egress mode `agent`)
running as a pod inside it. Both are gone now. The live cluster was not
touched. Code: `spike/` at 694e988.

What works:

| Check | Result |
|---|---|
| Register with its own `system:node:<name>` cert | ✓ NodeRestriction accepts the labels and taint |
| Lease renewal; lid closed (SIGSTOP) | `Ready=Unknown` after ~46s, `unreachable` NoExecute taint added |
| Lid opened (SIGCONT) | `Ready` again in ~3s, taints removed |
| 6 min closed | DaemonSet pod stays (tolerates unreachable with no time limit). Bare pods evicted at 5 min, and the delete is carried out when the lid opens |
| Restart with stored identity, no token | ✓ Pods already bound get `CreatePod` again |
| `kubectl logs` via kubelet port | ✓ ferry: direct. k3s: **only through the tunnel** |
| Kubelet-port auth (mTLS + TokenReview/SAR) | anonymous 401, an ordinary SA token 403 |
| `kubectl exec` | 501 (not implemented, as intended) |
| Pod outside `mac-system` | Provider marks it `Failed/NotAllowed` |
| Secret/ConfigMap env | ✓ by GET with the node identity. The Node authorizer allows exactly what the pod references |
| Placement VAP | ✓ after a fix (next list): direct `nodeName`, a scheduler bind of a tolerate-everything pod, and a hand-made Binding are all denied outside mac-system |

What changes in the plan:

1. **The VAP as first written would have broken the cluster.**
   `request.subResource` is absent on a plain pod create, so the variable
   errored and `failurePolicy: Fail` denied every pod create in every
   namespace except mac-system. Fixed in Phase 2 below with `has(...)`.
2. **Don't use `nodeutil.NewNode`.** It starts cluster-wide Secret and
   ConfigMap informers, which a node identity can't list. Wire
   `node.NewPodController` with a pod informer only (filtered to the node),
   leave the Secret, ConfigMap and Service informers unstarted, set
   `SkipDownwardAPIResolution`, and resolve references by GET. That needs
   no extra RBAC for the node.
3. Don't set VK's default `kubernetes.io/role` label. NodeRestriction
   refuses it.
4. **CreatePod has to be idempotent.** After a restart, VK calls it for every
   pod already bound. skiff has to adopt a launchd job that is already
   loaded, not restart it.
5. **k3s needs the agent tunnel for logs** (Q3). skiff implements it
   (`spike/tunnel.go`, `rancher/remotedialer` **v0.6.1**; v0.6.2 needs Go
   1.27). It refuses any dial except TCP to its own port on loopback.
6. **k3s verifies kubelet serving certs** (`--kubelet-certificate-authority`
   = server CA), so self-signed won't do. Each Mac needs a
   `kubernetes.io/kubelet-serving` CSR approved, and again when the cert
   renews (KCM signs for a year). Either approve by hand (Phase 4) or ship a
   narrow approver: only `system:node:mac-*`, with IP SANs equal to the
   node's InternalIP. kubelet-csr-approver does this.
7. **On k3s, the client CA for mTLS isn't the CA in the token.** `/cacerts`
   is the server CA. The API server's kubelet-client cert is signed by
   `client-ca.crt`. skiff needs that file (the spike's `--client-ca`).
   Options: have the balsa component let bootstrappers read
   `kube-system/extension-apiserver-authentication` (`client-ca-file`), or
   copy it at join.
8. k3s token `K10<hash>::<id>.<secret>`: the hash is sha256 of the raw
   `/cacerts` bytes, not of the SPKI (ferry's F10). The spike handles both.
9. **Size:** 54 MB stripped (`-s -w`), down from 67 MB once VK's
   `nodeutil` was dropped. Its webhook auth pulled in ~190
   `k8s.io/apiserver` packages. `spike/auth.go` does the kubelet's auth
   directly (client cert or TokenReview, then a SubjectAccessReview on
   `nodes/proxy|log|stats|metrics`), retested: anonymous 401, bad token 401,
   SA without RBAC 403, with `system:kubelet-api-admin` 200. The rest is the
   floor while skiff uses VK: VK's `node` package imports the whole client-go
   clientset and all 56 API groups. Going lower means replacing VK with our
   own lease, node-status and pod-watch loop.
10. VK v1.14.1 resolves to k8s.io **v0.37.1** libraries here, not 1.37.3.
    That's within skew and not a problem.

### Phase 1: skiff (this repo, done except root testing)

- [x] `skiff join` (TLS bootstrap, config, binary copy, LaunchDaemon),
  `run`, `uninstall [--purge]`, `version`. Cert renewal below 30% of its
  lifetime, then exit for launchd to restart.
- [x] Node registration with fact labels, pods 0, taint.
- [x] 29 CRDs, one per thing managed (see README). Generated with
  controller-gen v0.23.0 (`make crds`).
- [x] Controller: informers, ordering, backoff, resync, conflicts, ledger,
  per-Mac status by SSA.
- [x] Reconcilers for every kind.
- [x] SSH, all of it (2026-12-05): `MacSSHServer` (sshd drop-in, checked by
  `sshd -t` and rolled back if rejected), `MacSSHHostKey`,
  `MacSSHAuthorizedKeys` (marked blocks, Secrets, GitHub with a cache,
  `exclusive`), `MacSSHKey` (from a Secret, or generated on the Mac),
  `MacSSHConfig` (user `config.d` plus an Include, or system), and
  `MacSSHKnownHosts`. Tested in dev mode against a cluster: every kind
  applied; drift corrected; undo; conflict hand-over. Rendered sshd config
  accepted by the real `sshd -t`.
- [x] `MacWireGuard` (2026-12-05): a wg-quick tunnel with the key made on
  the Mac (only the public key leaves it, in status), the private key
  loaded at `PostUp` so the config holds no secret, and a launchd watchdog
  that brings it up at boot and when it drops. For remote access through
  the home gateway's WireGuard server; the gateway side is the
  unifi-operator's `WireGuardPeer`. Unit-tested and in dev mode; untested
  as root.
- [x] `deploy/`: namespace, CRDs, RBAC (Macs, content Role, bootstrap and
  auto-approval), status VAP, Argo CD health Lua. `kubectl apply -k deploy/`.
- [x] e2e in dev mode on a disposable ferry 1.37 cluster, as a real
  `system:node:` identity: every kind reports; edits reapply; drift is
  corrected; `removeOnDelete` undoes (file, launch agent) and is skipped
  without it; label reselection and conflicts work; the status VAP refuses a
  forged entry, SSA under another Mac's manager, and deleting another entry,
  and allows the Mac's own entry and an admin; a restart keeps the ledger (no
  script rerun).
- [x] **Root mode on a real Mac** (2026-12-05, MacBook Pro Mac16,5, macOS
  26.6.2, disposable ferry cluster, F10 token): `sudo skiff join` (CSR
  auto-approved, LaunchDaemon running as root); Homebrew install and
  `removeOnDelete` uninstall, run as the prefix owner; system-wide
  `defaults`; a root:wheel 0640 file and its removal; a LaunchDaemon loaded,
  run, then unloaded and removed; time zone; a restart re-checking without
  rewriting. Found and fixed: the own-label guard refused
  `com.kurpuis.skiff-test` (now only `com.kurpuis.skiff` and
  `com.kurpuis.skiff.*`).
- [ ] Root mode, still untested: `MacHostname`, `MacFirewall`,
  `MacPowerSettings`, `MacRemoteAccess` (Full Disk Access), the SSH kinds
  (the `sshd -t` check and rollback only run as root), `MacWireGuard`,
  `MacSoftwareUpdate`, `MacAppStoreApp`, user-scope `MacLaunchService` and
  `MacDefaults` for the console user, certificate renewal.
- Size: 29 MB stripped, down from 54 MB in the spike (no pod controller,
  tunnel or kubelet auth).

### Phase 2: balsa component `managed-macs` (off by default, generic)

**Done: imaustink/balsa#79 (v0.35.0), fixed in #83 (v0.35.1: one Argo CD
health key per kind; a key with a wildcard isn't a valid ConfigMap key).** Apps `skiff-crds` and
`skiff-access` from this repo's `deploy/crds` and `deploy/access`, plus a
chart: bootstrap groups and auto-approve/renew, `secretReaders` (per-Mac
RoleBindings), and the node alerts with Macs left out (monitoring disables
kube-prometheus-stack's two) plus `MacNotSeen`. With it on, Argo CD gets
the health check for every skiff kind. The plan as first written:


- Ship `deploy/` from this repo: CRDs, namespace, RBAC, the status VAP.
  Values: the bootstrap group, the namespace.
- The bootstrap RBAC is required (Q4: k3s ships none, so a bootstrap token
  can't even create a CSR). Prefer a dedicated group, if
  `k3s token create --groups` takes one, so ordinary k3s tokens don't get it.
- RBAC: only Argo CD writes to `mac-system`. Whoever can write there has
  root on every Mac.
- Alerts: keep `KubeNodeNotReady`/`KubeNodeUnreachable` quiet for nodes
  labelled `skiff.kurpuis.com/managed=true`. Optionally alert on a Mac not
  seen for N days, and on resources with a `Failed` entry.
- Argo CD health for the skiff kinds (`deploy/argocd/health.lua`).

Run `tools/check-balsa` before the PR. Nothing from this cluster goes into
balsa.

### Phase 3: this repo's Mac config

**Done: imaustink/homelab#359, #368, #369 (2026-12-05).** balsa v0.35.1 with
the component on, the `macs` tenant app (homelab SSH profiles on the admin
Mac, a WireGuard tunnel), and the UDM's WireGuard server through
unifi-operator 0.10.0's `WireGuardPeer`. No Mac has joined yet.


- Bump balsa and turn on `managed-macs` in `balsa/cluster.d/`.
- An Argo CD app for the Mac resources themselves (Q2), from `examples/` as a
  start.
- A per-Mac content RoleBinding for each Mac that reads Secrets.
- A route from each Mac to the API server when it's away from home (Q5).

### Phase 5: more kinds (in review)

Eight kinds from Q8, the same frame as the rest:

- `MacUser` (sysadminctl, dscl): create with a password from a Secret, or
  manage an existing account's name, shell, admin and hidden flags. Never
  deletes an account it didn't create, one below uid 501, or the console
  user; home folders are kept.
- `MacGroup` (dseditgroup): create, add members, `exclusive` to remove the
  rest. Membership is checked with `dseditgroup checkmember`, which counts a
  user's primary group (GroupMembership doesn't list it).
- `MacSudoers`: `/etc/sudoers.d/skiff-<name>`, 0440, after `visudo -c`.
- `MacRosetta`, `MacNVRAM`, `MacTimeMachine` (one per Mac; tmutil, Full Disk
  Access), `MacPrinter` (lpadmin, IPP Everywhere), `MacLoginItem` (a user
  LaunchAgent skiff owns, active from the next login).

Tested: unit tests; every example accepted by the CRDs on a disposable
ferry cluster, and bad specs refused; a dev-mode daemon joined to it
reported on all eight kinds, and `removeOnDelete` undid the sudoers drop-in
and the login item. Untested as root: everything that writes (creating
users and groups, lpadmin, nvram, tmutil, softwareupdate), and whether
`sysadminctl -password -` and `tmutil setdestination -p` read the password
from stdin when there's no terminal. If they don't, those two report
Failed and nothing is created.

### Phase 6: the reconciler as a workload (in review)

- [x] The Mac runs skiff's DaemonSet pod: the reconciler starts with it and
      stops when it goes. Status: Running, Ready once synced, restarts (also
      when skiff itself restarts), the running version as the image ID.
- [x] Any other pod bound to a Mac is refused (`Refused`, `Duplicate`).
- [x] `kubectl logs` (and `-f`, `--tail`): a kubelet API on loopback,
      reached through k3s's agent tunnel; serving certificate and client CA
      from the k3s supervisor. No exec, attach or port-forward.
- [x] `deploy/workload`: the DaemonSet.
- [x] Tested against a real k3s (in a disposable ferry cluster): scheduling,
      logs through the tunnel, follow, deschedule and reschedule, a foreign
      pod refused, exec refused, node-password cleanup on node delete.
- [ ] balsa: deploy `deploy/workload` in `managed-macs`.
- [ ] Later: the image tag picks the skiff binary (download, verify, swap),
      so a DaemonSet rollout updates the Macs.

### Phase 4: roll out

A desktop Mac or Mac mini first, then the laptops one at a time:
`k3s token create --ttl 1h`, `sudo skiff join …`, grant Full Disk Access if
Remote Login is managed. The client CSR approves itself with the Phase 2 RBAC.
Nothing to approve by hand afterwards.

## Open questions

1. ~~nix-darwin, or Homebrew bundle plus `defaults`?~~ **Decided:** neither as
   a dependency. skiff's own kinds cover Homebrew, `defaults`, files, launchd
   and scripts, with status per resource. nix-darwin could still be driven
   with a `MacScript`.
2. ~~Where does the Mac config live?~~ **Decided:** the cluster repo,
   `kubernetes/workloads/macs/` in homelab, as a tenant app.
3. ~~k3s `egress-selector-mode`~~ Moot: skiff serves nothing.
4. ~~Does k3s auto-approve~~ **Answered:** no, add the bootstrap RBAC
   (Phase 2).
5. ~~Tailscale, or a VPN we already have?~~ **Decided:** WireGuard on the
   UDM. `MacWireGuard` on each Mac (key made there), a `WireGuardPeer` per
   Mac in unifi-operator. Split tunnel to the homelab VLAN and the VIPs.
6. ~~Do Longhorn and node-ssh-agent tolerate every taint?~~ **Answered:** no.
   And with pods 0 and nothing to run them, a pod that lands anyway stays
   Pending harmlessly.
7. ~~Does the provider live in the ferry repo?~~ **Decided:** no. skiff is
   its own project with no dependency on ferry.
8. ~~More kinds?~~ **Done (Phase 5):** `MacLoginItem`, `MacSudoers`,
   `MacRosetta`, `MacNVRAM`, `MacPrinter`, `MacUser`, `MacGroup`,
   `MacTimeMachine`.

## Not in scope

- What only MDM can do (FileVault escrow, remote wipe, configuration
  profiles, TCC grants such as Full Disk Access). Pair it with NanoMDM or
  Fleet later if wanted.
- Workloads on the Macs. That's ferry joining k3s, tracked separately. A Mac
  can be both: `mac-<host>` (skiff, management) and its ferry node
  (workloads).
