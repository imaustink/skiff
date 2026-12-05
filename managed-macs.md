# Managed Macs: plan

Manage the personal Macs (laptops included) from the k3s cluster on the Pis,
with root on each Mac, through a **Virtual Kubelet** provider.

Status: design agreed on 2026-12-05. **Phase 0 spike done the same day**
(results below, code in `spike/`). Phase 1 not started.

## Decision and why

| Option | Verdict |
|---|---|
| KubeEdge | **No.** The latest release, v1.23.1, pins its own fork of Kubernetes 1.32. That's outside the kubelet version skew allowed against our 1.37 control plane, pods lose any field added after 1.32, and forward-porting means maintaining a fork of a fork. |
| OpenYurt (YurtHub) | Not needed. It exists to keep nodes working offline, and management doesn't need that (see below). |
| ferry joining k3s as a full node | Keep it **for workloads** on an always-on Mac (Linux and macOS VM pods). It runs as the user, not root, so it can't do system management. |
| **Virtual Kubelet provider** | **Chosen for management.** v1.14.1 (2026-10) is built on k8s.io 1.37.3 libraries, with no fork and no version gap. Pure Go, so it builds for macOS as is. It runs as **root** from a launchd daemon. One small binary per Mac, no VMs. |

**Why offline doesn't matter:** desired state only changes when someone pushes
to git, and a Mac can only get that change once it's online. While it's
offline, the last applied config stays on disk. So the only thing a closed lid
costs is a NotReady node, and the alert exclusions below handle that.

**The agent workflow pods need 1.37, and they don't run on the Macs.** The
Macs only need to join the 1.37 cluster to be managed.

## Architecture

```
Pis (k3s 1.37, Argo CD)                     each Mac
┌───────────────────────────┐  Mac dials   ┌──────────────────────────────┐
│ Node mac-<host> (VK)      │◄─────────────│ skiff (root, launchd)        │
│ ns mac-system             │ :6443 leases,│  VK provider: pod → launchd  │
│  DaemonSet mac-reconcile  │  pod status, │  allowlist /etc/skiff/       │
│ VAP: only mac-system pods │  k3s tunnel  │  logs: /var/log/skiff/       │
│  may land on mac-* nodes  │─────────────►│  kubelet API on loopback     │
└───────────────────────────┘ logs, inside └──────────────────────────────┘
                              the tunnel
```

- Node name: `mac-<hostname>`. Labels: `kubernetes.io/os=darwin`,
  `kubernetes.io/arch=arm64`, `skiff.kurpuis.com/managed=true`. Taint:
  `skiff.kurpuis.com/managed=true:NoSchedule`.
- Setting `os=darwin` keeps `kured`, `metallb-speaker` and
  `kps-prometheus-node-exporter` off (they select `os=linux`). The taint keeps
  off `longhorn-*` and `node-ssh-agent` (no selector), **unless they tolerate
  every taint. Check their tolerations.**
- **Changed by Phase 0:** every connection is the Mac dialing out to
  `:6443`. skiff opens the k3s agent tunnel (`/v1-k3s/connect`), and the
  API server reaches the kubelet port through it. Nothing has to reach the Mac,
  so the InternalIP needn't be routable. It only has to match the IP SAN in
  the serving cert, since k3s verifies that cert. The Mac still needs a route
  to the API server when it's away from home.

## Work, in order

### Phase 0: spike on a disposable cluster (done, `spike/`)

Don't touch the live cluster yet. Run
`ferry -p mac-spike up --disposable` (1.37), then afterwards
`ferry -p mac-spike down --purge` and `ferry profile rm mac-spike`.

1. Build a VK node with a mock provider for `darwin/arm64` and register it.
2. Check that lease renewal, NotReady after the lid closes, recovery after it
   opens, and `kubectl logs` through `:10250` all work.
3. Get its client cert through the CSR flow. ~~ferry's `join` already does
   bootstrap-token TLS bootstrap, so reuse that code.~~ It doesn't, in Go:
   `join` hands bootstrap to the real kubelet (`--bootstrap-kubeconfig`). Only
   the server half is reusable (`ferry token create`: token Secret, RBAC,
   cluster-info). The client half is now `spike/bootstrap.go`.

Then repeat against k3s, with a node approved by hand, and answer the open
k3s questions below.

#### Phase 0 results (2026-12-05)

Run on a disposable ferry 1.37.0 cluster, then on a throwaway k3s
v1.37.3+k3s1 control plane (`server --disable-agent`, egress mode `agent`)
running as a pod inside it. Both are gone now. The live cluster was not
touched. Code: `spike/` (`go build`; flags in `main.go`).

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

### Phase 1: the `skiff` provider (this repo, standalone)

Interface to implement (check it against VK v1.14.1, in
`node.PodLifecycleHandler` and `nodeutil`):

```go
// node.PodLifecycleHandler
CreatePod(ctx context.Context, pod *corev1.Pod) error
UpdatePod(ctx context.Context, pod *corev1.Pod) error
DeletePod(ctx context.Context, pod *corev1.Pod) error
GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error)
GetPods(ctx context.Context) ([]*corev1.Pod, error)
// node.PodNotifier (async status, preferred over polling)
NotifyPods(ctx context.Context, cb func(*corev1.Pod))
// api: logs only in v1
GetContainerLogs(ctx, namespace, pod, container string, opts api.ContainerLogOpts) (io.ReadCloser, error)
```

How each piece maps:

| Pod | macOS |
|---|---|
| container | a launchd daemon `/Library/LaunchDaemons/dev.skiff.<ns>.<pod>.<ctr>.plist` |
| `command[0]` | must be an **absolute path listed in `/etc/skiff/allow.yaml`** (root-owned, local, never sent from the cluster). `image` is ignored; require `image: skiff` as a marker |
| `args`, `env` | ProgramArguments, EnvironmentVariables. Resolve `valueFrom` ConfigMap or Secret through the client |
| `restartPolicy: Always` | `KeepAlive=true` |
| `OnFailure` / `Never` | run once and report the exit code as `Terminated` |
| ConfigMap and Secret volumes | written to `/var/lib/skiff/pods/<uid>/<vol>/`, mode 0700 |
| status | `launchctl print system/<label>` (PID, last exit status) |
| logs | `StandardOutPath`/`StandardErrorPath` under `/var/log/skiff/` |
| exec, attach, port-forward | **not implemented in v1.** A root shell from the cluster isn't worth having |
| probes | skip in v1, Running means the PID is alive |

Checks the provider enforces itself, as a second layer behind the admission
policy:
- refuse any pod outside the `mac-system` namespace, and mark it `Failed`
  with reason `NotAllowed`;
- refuse any `command[0]` not in the allowlist;
- ignore ephemeral containers.

Packaging: `skiff join --server … --token …` installs a launchd daemon
(root) and does the TLS bootstrap. `skiff uninstall` removes the daemon
and every plist it created. It is a single binary with no other install,
and it should stay small
(laptops).

### Phase 2: balsa component `managed-macs` (off by default, generic)

- Namespace `mac-system`. Keep
  `argocd.argoproj.io/sync-options: Prune=false,Delete=false` off it, since it
  holds no data.
- Admission policies, which are the security boundary. A pod that can land on
  a Mac node gets root on that Mac. A taint isn't enough on its own, because
  anyone can add a toleration.

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: managed-macs-placement
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE"]
        resources: ["pods", "pods/binding"]
  variables:
    # pods: set nodeName directly (bypasses the scheduler and taints)
    # pods/binding: what the scheduler sends. Catches tolerate-everything pods
    # has(): subResource is absent (not '') on a plain pod create. Without it
    # the variable errors, failurePolicy Fail denies every pod create in
    # every namespace but mac-system (CEL's || swallows the error there).
    # Found in the Phase 0 spike.
    - name: target
      expression: >-
        has(request.subResource) && request.subResource == 'binding'
          ? object.target.name
          : (has(object.spec.nodeName) ? object.spec.nodeName : '')
  validations:
    - expression: >-
        !variables.target.startsWith('mac-') || request.namespace == 'mac-system'
      message: "only pods in mac-system may run on mac-* nodes (they get root on the Mac)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: managed-macs-placement
spec:
  policyName: managed-macs-placement
  validationActions: [Deny]
```

  Checked in Phase 0: the CEL `object` for `pods/binding` is the Binding, and
  `target.name` works. The node prefix and namespace should be values.
- RBAC: only Argo CD writes to `mac-system`. Nobody gets `pods/exec` there
  (the provider doesn't implement it anyway).
- Values option `excludeNodes`, or a shared node selector or affinity, so
  balsa's DaemonSets (Longhorn, node-exporter, …) stay off non-Linux and
  managed-Mac nodes.
- Alerts: keep `KubeNodeNotReady`/`KubeNodeUnreachable` quiet for nodes
  labelled `skiff.kurpuis.com/managed=true`. Optionally add an alert for "Mac hasn't
  reported in N days".
- **Required, not optional** (Q4: k3s ships none, so a bootstrap token
  can't even create a CSR): bind `system:node-bootstrapper` and
  `…:certificatesigningrequests:nodeclient` to the bootstrap group, and
  `…:selfnodeclient` to `system:nodes`. `k3s token create` puts tokens in
  `system:bootstrappers:k3s:default-node-token`. Prefer a dedicated group,
  if `k3s token create --groups` takes one, so ordinary k3s tokens don't get
  this.
- Something for kubelet-serving CSRs (results item 6) and for the client CA
  (item 7).

Run `tools/check-balsa` before the PR. Nothing from this cluster goes into
balsa.

### Phase 3: this repo

- Bump balsa and turn on `managed-macs` in `balsa/cluster.d/`.
- An app file for the `mac-reconcile` DaemonSet: `nodeSelector:
  skiff.kurpuis.com/managed=true`, toleration for the taint, in `mac-system`. It runs an
  allowlisted reconcile script that pulls the Mac config from git every N
  minutes and applies it. DaemonSet pods tolerate `unreachable`/`not-ready`
  automatically, so a closed lid evicts nothing.
- The Mac config itself (see open questions for where it lives).
- A route from each Mac to the API server when it is away from home (Q5). No route from the Pis to the Macs is needed (Phase 0).
- A README for the component, and docs/architecture.md.

### Phase 4: roll out

A desktop Mac or Mac mini first, then the laptops one at a time. The client
CSR approves itself once the Phase 2 RBAC is in. The **serving** CSR needs a
manual approval for each Mac, and again every year at renewal, unless an
approver is shipped. Record it under
docs/disaster-recovery.md "still by hand".

## Open questions

1. **nix-darwin, or Homebrew bundle plus `defaults`?** This decides what
   the reconcile script runs and what goes in the allowlist.
2. **Where does the Mac config live?** A `macs/` folder here, or its own
   private repo.
3. ~~k3s `egress-selector-mode`~~ **Answered:** in agent/pod/cluster mode, k3s
   sends kubelet-port traffic through the agent tunnel and refuses it if the
   node has none (`pkg/daemons/control/tunnel.go`, `dialBackend`; seen as a
   502 in the spike). `disabled` would dial directly, but for every node.
   Instead, skiff opens the tunnel itself. Any `system:node:*`
   identity may.
4. ~~Does k3s auto-approve~~ **Answered:** no. k3s agents get certs from the
   supervisor, not CSRs, so no bootstrap RBAC ships. Add it (Phase 2). Yes,
   it checks serving certs. See results item 6.
5. **Tailscale or a VPN we already have** for the Macs when they're away from
   home? Now outbound only: the Mac needs to reach `:6443`, and nothing
   needs to reach the Mac.
6. ~~Do Longhorn and node-ssh-agent tolerate every taint?~~ **Answered from the
   manifests:** no. `node-ssh-agent` (homelab `bastion/manifests/agent.yaml`)
   tolerates only the control-plane taint. homelab's Longhorn values set no
   tolerations, and the chart defaults to none. Confirm on the live cluster
   with `kubectl get ds -A -o
   custom-columns=NS:.metadata.namespace,N:.metadata.name,T:.spec.template.spec.tolerations`.
7. ~~Does the provider live in the ferry repo?~~ **Decided 2026-12-05:** no.
   skiff is its own project (this repo), one small binary on Virtual Kubelet,
   with no dependency on ferry. ferry only shows up as an optional,
   separate workload node on the same Mac.

## Not in scope

- What only MDM can do (FileVault escrow, remote wipe, configuration
  profiles). Pair it with NanoMDM or Fleet later if wanted.
- Workloads on the Macs. That's ferry joining k3s, tracked separately. A Mac
  can be both: two Node objects, `mac-<host>` (VK, management) and its ferry
  node (workloads).
