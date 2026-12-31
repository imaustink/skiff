# skiff

Manage Macs from a Kubernetes cluster with custom resources.

Argo CD (or `kubectl apply`) puts resources like `HomebrewCask`, `MacDefaults`
or `MacFirewall` in a namespace. A small root daemon on each Mac watches them,
applies the ones that select it, and writes back how it went, per Mac, in the
resource's status. Desired state lives in git, so a Mac that is asleep or away
catches up when it comes back.

```console
$ kubectl get nodes -l skiff.kurpuis.com/managed
NAME             STATUS   ROLES    AGE   VERSION
mac-studio       Ready    <none>   12d   skiff
mac-air          NotReady <none>   12d   skiff      # lid closed

$ kubectl -n mac-system get homebrewcasks
NAME      CASK      ENSURE    AGE
firefox   firefox   present   3d

$ kubectl -n mac-system get homebrewcask firefox -o jsonpath='{.status.nodes}' | jq
[{"name": "mac-studio", "phase": "Applied", "observedGeneration": 1, ...},
 {"name": "mac-air",    "phase": "Applied", "observedGeneration": 1, ...}]
```

Status: every kind below works end to end against a 1.37 cluster in dev
mode (unprivileged). Root mode (what `skiff join` installs) has been run on a
real Mac for packages, files, defaults and launchd; the system, account and
SSH kinds haven't yet. See [managed-macs.md](managed-macs.md)
for the design and the decisions behind it.

## How it works

- **One binary, one launchd daemon** (`com.kurpuis.skiff`, root). It joins
  the cluster with a bootstrap token, as a Node named `mac-<hostname>`, and
  every connection is the Mac dialing out to the API server.
- **A Node, and one pod: skiff's own.** The daemon is a Node built on
  [Virtual Kubelet](https://github.com/virtual-kubelet/virtual-kubelet)
  (registration, labels, the lease), so `kubectl get nodes` shows each Mac
  and a closed lid shows as NotReady. The reconciler is a pod of the `skiff`
  DaemonSet: the Mac runs it while that pod is on it, and stops when it
  goes ([The skiff pod](#the-skiff-pod)). The Node carries a
  `skiff.kurpuis.com/managed=true:NoSchedule` taint, and any other pod
  that lands on it is refused, never run, so nothing in the cluster can get
  a shell on a Mac.
- **Labels describe the Mac** and resources pick Macs with an ordinary
  `nodeSelector` over them:

  | Label | Example |
  |---|---|
  | `kubernetes.io/hostname` | `mac-studio` |
  | `kubernetes.io/os`, `kubernetes.io/arch` | `darwin`, `arm64` |
  | `skiff.kurpuis.com/macos`, `…/macos-major` | `26.6.2`, `26` |
  | `skiff.kurpuis.com/model` | `Mac16-5` |
  | `skiff.kurpuis.com/laptop` | `true` |

  Add your own with `kubectl label node mac-air role=kids`; skiff leaves
  labels it doesn't own alone. A resource with no `nodeSelector` applies to
  every Mac.
- **Annotations say where the Mac is.** `skiff.kurpuis.com/serial` is its
  serial number. `skiff.kurpuis.com/macs` lists the hardware addresses of
  the interfaces that have an IPv4 address now (`aa:bb:cc:dd:ee:ff,…`; not
  tunnels, loopback or VM bridges). skiff checks it every minute, since
  macOS gives each Wi-Fi network a private address of its own. Match it
  against a router's client list to find the Mac on the network even while
  its node address is a tunnel's: the [balsa](https://github.com/imaustink/balsa)
  console does.
- **Status per Mac.** Each resource's `status.nodes` is a list keyed by Mac:
  phase (`Applied`, `Pending`, `Failed`, `Conflict`, `Disabled`,
  `RequiresRoot`), the generation it applied, and a message. Each Mac writes
  only its own entry, with server-side apply, and an admission policy
  enforces that.
- **Drift is corrected.** Everything is reapplied every 15 minutes
  (`resyncMinutes`), and whenever the Mac's labels change. Failures retry
  with backoff from 15 seconds up to 10 minutes.
- **Deleting a resource leaves the Mac as it is**, unless the resource sets
  `removeOnDelete: true`; then skiff undoes it (uninstalls the cask, deletes
  the file, unloads the service). It remembers what to undo on disk, so this
  works after a restart too. The same happens when a Mac stops being selected.

## Kinds

All in `skiff.kurpuis.com/v1alpha1`. One example of each is in
[examples/](examples/).

| Kind | Does |
|---|---|
| `HomebrewTap` | `brew tap`, and `brew trust` for a third-party tap |
| `HomebrewFormula` | install, upgrade or remove a formula; start or stop its `brew services` service |
| `HomebrewCask` | install, upgrade or remove a cask; adopt an app installed by hand |
| `MacAppStoreApp` | install an App Store app with `mas` |
| `MacDefaults` | set or delete `defaults` keys, for a user or system-wide, then restart apps (Dock, Finder…) |
| `MacFile` | a file's content (inline, base64, or from a Secret or ConfigMap), mode and owner |
| `MacLaunchService` | a launchd daemon or per-user agent |
| `MacScript` | a script run on change, once, or on an interval, with `creates`/`unless` guards |
| `MacHostname` | computer, local host and host names |
| `MacTimeZone` | time zone and network time |
| `MacFirewall` | application firewall, stealth mode, signed-app rules |
| `MacRemoteAccess` | Remote Login (SSH) and Screen Sharing |
| `MacPowerSettings` | sleep, display sleep, wake on network, Low Power Mode, per power source |
| `MacSoftwareUpdate` | automatic check, download and install settings |
| `MacSSHServer` | sshd: passwords, root login, allowed users and groups, forwarding, banner, trusted user CAs |
| `MacSSHHostKey` | a fixed sshd host key from a Secret |
| `MacSSHAuthorizedKeys` | a user's authorized keys: inline, from Secrets, or from GitHub |
| `MacSSHKey` | a user's key pair, from a Secret or generated on the Mac |
| `MacSSHConfig` | SSH client Host profiles and options, per user or system-wide |
| `MacSSHKnownHosts` | pinned host keys and host CAs, per user or system-wide |
| `MacWireGuard` | a WireGuard tunnel kept up by a launchd job, with a key made on the Mac |
| `MacUser` | a local account: create it (password from a Secret), or manage one: name, shell, admin, hidden |
| `MacGroup` | a local group and its members; adds without removing unless `exclusive` |
| `MacSudoers` | a `sudoers.d` drop-in, checked with `visudo` before it's installed |
| `MacRosetta` | Rosetta 2 on Apple silicon |
| `MacNVRAM` | firmware variables, like `StartupMute` |
| `MacTimeMachine` | Time Machine destinations (SMB share or disk), exclusions, automatic backups |
| `MacPrinter` | a printer queue, driverless IPP Everywhere by default; default printer, sharing |
| `MacLoginItem` | an app opened when a user logs in |
| `MacUserPackage` | a user's npm, pipx, cargo or go package, or VS Code extension |
| `MacDownload` | a file or app from a URL, pinned by SHA-256, taken out of a .tar.gz or .zip if need be |

Order on each pass: system settings, then users and groups, taps, packages,
WireGuard tunnels, App Store apps and printers, files, downloads and sudoers,
user packages (after files, so a managed `.npmrc` is in place), SSH,
defaults, launch services and login items, and scripts last, so a script can
rely on everything else being in place.

The system kinds (`MacHostname` through `MacSoftwareUpdate`),
`MacSSHServer` and `MacTimeMachine` are one per Mac:
when two select the same Mac, the oldest wins and the other reports
`Conflict` there.

Homebrew always runs as the user who owns its prefix, never as root.
`MacDefaults`, `MacScript` and user-scope `MacLaunchService` take a `user`,
and `$(CONSOLE_USER)` means whoever is logged in at the screen.

## SSH

skiff manages all of a Mac's SSH setup ([examples/ssh.yaml](examples/ssh.yaml)):

- **Server.** `MacSSHServer` writes `/etc/ssh/sshd_config.d/000-skiff.conf`,
  which sshd reads before macOS's own settings, so it wins. skiff checks the
  whole config with `sshd -t` and rolls back anything sshd rejects, so a bad
  value can't lock you out. On macOS, sshd starts for each connection, so a
  change applies at the next login. The port is fixed at 22: launchd owns
  the socket. `MacRemoteAccess` turns Remote Login on or off.
- **Host identity.** `MacSSHHostKey` installs a host key from a Secret, so a
  reinstalled Mac keeps its fingerprint, and `MacSSHKnownHosts` can pin it
  on the other Macs ahead of time, or trust a host CA with
  `@cert-authority`.
- **Who can log in.** `MacSSHAuthorizedKeys` owns a marked block in the
  user's `authorized_keys`. Several resources can add to the same file, and
  keys added by hand stay unless one resource sets `exclusive`. `githubUsers`
  pulls `github.com/<user>.keys`; if GitHub is unreachable, the keys from the
  last fetch stay. `trustedUserCAKeys` on the server accepts user
  certificates instead.
- **Users' keys.** `MacSSHKey` writes a key pair from a Secret, or generates
  an ed25519 key on the Mac, once, so the private key never leaves it. The
  public key shows in the resource's status, ready to paste into GitHub.
- **Client profiles.** `MacSSHConfig` writes Host blocks to
  `~/.ssh/config.d/skiff-<name>.conf`, adding one `Include` line at the top
  of `~/.ssh/config`, or to `/etc/ssh/ssh_config.d/` for everyone. `ssh -G`
  checks the file first.

skiff never writes through a symlink, so a `~/.ssh/config` symlinked from a
dotfiles repo makes the resource fail rather than overwrite your repo.

## WireGuard

`MacWireGuard` keeps a tunnel up to a WireGuard server, such as a UniFi
gateway's, so a Mac away from home still reaches the cluster and home
networks ([examples/wireguard.yaml](examples/wireguard.yaml)).

- **The key is made on the Mac**, once, in `/etc/wireguard/<name>.key`
  (root, 0600), and never leaves it. The public key shows in the resource's
  status; add it as a peer on the server. Taking the tunnel down (`ensure:
  absent`, `removeOnDelete`, or the Mac no longer selected, after a node
  rename say) keeps the key, so the peer still matches when it comes back.
  To rotate it, delete the key file and update the peer.
- **The config** is `/etc/wireguard/<name>.conf`, for `wg-quick`. It loads
  the private key from the key file at `PostUp`, so the config holds no
  secret but an optional pre-shared key, from a Secret.
- **A launchd job** (`com.kurpuis.skiff.wireguard.<name>`) brings the tunnel
  up at boot and whenever it's gone. A changed config restarts the tunnel.
- **Split tunnel by default:** only `allowedIPs` go through it. List
  `0.0.0.0/0` to send everything.
- **Needs `wireguard-tools`**: a `HomebrewFormula` for it applies first.

- **Check it with `sudo wg show`.** On macOS the interface is a `utunN`, not
  the tunnel's name, so `wg show <name>` never finds it; wg-quick records
  which `utunN` in `/var/run/wireguard/<name>.name`. The job logs each time
  it brings the tunnel up in `/var/log/skiff/wireguard-<name>.log`.

skiff can only set up the tunnel once the Mac has joined. To join away from
home, make the key yourself first (skiff keeps a key that's already there),
add the peer on the server, and bring the tunnel up by hand for the join:

```sh
brew install wireguard-tools
sudo mkdir -m 700 -p /etc/wireguard
sudo sh -c 'umask 077; wg genkey > /etc/wireguard/home.key'
sudo sh -c 'wg pubkey < /etc/wireguard/home.key'   # the peer's public key
# write /etc/wireguard/home.conf as the MacWireGuard would, with
#   PostUp = wg set %i private-key /etc/wireguard/home.key
sudo wg-quick up home
```

After the join skiff takes the tunnel over (it may restart it once, for its
own config), and the Mac keeps its connection to the cluster wherever it is.
If the tunnel breaks while it carries the API server's address, skiff can't
hear about a fix: `sudo launchctl bootout system/com.kurpuis.skiff.wireguard.<name>`
and `sudo wg-quick down <name>` on the Mac.

## Install

### The cluster

```sh
kubectl apply -k deploy/
```

That's the namespace `mac-system`, the CRDs, RBAC for Macs and for joining,
the status admission policy, and the `skiff` DaemonSet. Argo CD can sync
`deploy/` as an app, or its parts on their own: `deploy/crds`,
`deploy/access` (namespace, Mac RBAC, status policy), `deploy/bootstrap`
(joining with a k3s token) and `deploy/workload` (the DaemonSet). The
[balsa](https://github.com/imaustink/balsa) `managed-macs` component deploys
the CRDs, access and workload from this repo and makes bootstrap
configurable.

Without the DaemonSet, joined Macs register but manage nothing. Upgrading
from a skiff that ran the reconciler by itself: deploy `deploy/workload`
first, then update the Macs; each picks up its pod as it restarts.

The join RBAC binds the k3s default bootstrap group
(`system:bootstrappers:k3s:default-node-token`) so a k3s bootstrap token can
request a node certificate, and approves those requests automatically. Edit
`deploy/bootstrap/k3s.yaml` if your tokens use another group.

For Argo CD health on these resources, add
[deploy/argocd/health.lua](deploy/argocd/health.lua) to `argocd-cm` for each
kind (instructions in the file). It is Degraded when a Mac failed a resource
and Progressing until every reporting Mac has applied its latest generation.

### Each Mac

```sh
make build                           # bin/skiff, ~29 MB
k3s token create --ttl 1h            # on the server: a K10… token
sudo ./bin/skiff join --server https://k3s.home.arpa:6443 --token K10…
```

`join` gets a client certificate through a CSR, copies itself to
`/usr/local/bin/skiff`, writes `/etc/skiff/config.yaml`, and starts the
daemon. Logs are in `/var/log/skiff/skiff.log`. The certificate renews
itself before it expires. ferry tokens (`F10…`) work too. The node is
`mac-<hostname>`; `--name` picks another, for resources that already select
the Mac by name. Running `join` again over a joined Mac updates the binary
and restarts the daemon.

A Mac that should read Secrets or ConfigMaps (`MacFile.contentFrom`,
`MacScript.scriptFrom`) needs a RoleBinding of its own, so each Mac reads
only what you allow:

```sh
kubectl -n mac-system create rolebinding skiff-mac-studio-content \
  --role=skiff-mac-content --user=system:node:mac-studio
```

`/etc/skiff/config.yaml` also takes `disabledKinds: [MacScript]`, say: the
Mac's own veto, whatever is in git. Those resources report `Disabled`.

To remove skiff: `sudo skiff uninstall --purge`, then
`kubectl delete node mac-<host>`. What skiff applied stays.

### Dev mode

Try it without root and without touching the Mac:

```sh
skiff join --server https://… --token … --dev-root ./devroot
skiff run --config ./devroot/etc/skiff/config.yaml -v
```

Every path is under `./devroot`, nothing is installed, user-level changes
(defaults, user agents, Homebrew) run as you, and anything that needs root
reports `RequiresRoot` with what it would have done.

## The skiff pod

The reconciler runs as a pod of the `skiff` DaemonSet
([deploy/workload](deploy/workload/daemonset.yaml)), one on each Mac:

```sh
kubectl -n mac-system get pods -o wide          # which Macs run skiff
kubectl -n mac-system describe pod skiff-xxxxx  # restarts, events, version
kubectl -n mac-system logs -f skiff-xxxxx       # the Mac's log, live
```

- **Running is managing.** The Mac reconciles while the pod is on it:
  Ready once its caches have synced, a restart when the reconciler fails
  (and when skiff itself restarts, after an update say). Take a Mac out by
  narrowing the DaemonSet's `nodeSelector`, or with a label of your own;
  delete the DaemonSet to stop managing every Mac. Changes made meanwhile
  wait, and apply once the pod is back. What skiff applied stays.
- **One kind of pod.** A Mac runs only a pod in `mac-system` with one
  container, `skiff`, from `ghcr.io/imaustink/skiff` (the Mac's `image`
  setting), and no command. Anything else bound to it fails with `Refused`,
  and a second skiff pod with `Duplicate`. The image is never pulled: the
  Mac runs the skiff it has, and the pod's image ID says which
  (`skiff://<version>`). The tag is only a label for now.
- **`kubectl logs` works through the tunnel.** The API server reaches a
  node's kubelet API through k3s's tunnel: the Mac keeps a websocket open
  to each API server (`/v1-k3s/connect`), so it still only dials out, and
  its kubelet API listens on loopback alone (`127.0.0.1:10260`, the
  `kubeletPort` setting; not 10250, which a Mac running a kubelet such as
  ferry's already has). The k3s supervisor signs its serving certificate
  with the server CA, and only callers with a certificate from the
  cluster's client CA get in. It serves the daemon's recent log, the last
  4 MiB; `--tail` and `-f` work. k3s only: elsewhere, logs are off.
- **No exec, attach or port-forward.** They answer 404.

## Metrics

The same kubelet API serves the Mac's numbers, like a node's kubelet:

| Path | What |
|---|---|
| `/metrics/resource` | The kubelet's resource metrics, with sample timestamps: `node_cpu_usage_seconds_total`, `node_memory_working_set_bytes`, and the `container_*` and `pod_*` series for the skiff pod while it runs. What metrics-server reads. |
| `/stats/summary` | The kubelet's stats summary (`stats/v1alpha1`): the node's CPU, memory and data volume, and the skiff pod. |
| `/metrics` | The Mac and skiff, in the Prometheus format. The Mac: `skiff_mac_info` (macOS version and build, model, kernel), `skiff_mac_cpus`, `skiff_mac_cpu_seconds_total` (busy time, all CPUs), `skiff_mac_memory_{total,used,free,wired,compressed}_bytes` (used is Activity Monitor's Memory Used), `skiff_mac_load{minutes}`, `skiff_mac_boot_time_seconds`, `skiff_mac_filesystem_*` for the data volume, and on a laptop `skiff_mac_battery_percent`, `skiff_mac_battery_charging` and `skiff_mac_power_external`. skiff: `skiff_build_info`, `skiff_start_time_seconds`, `skiff_reconciler_running`, `skiff_resources{kind,phase}` (what selects this Mac, by the phase of its last reconcile), `skiff_reconciles_total{kind,phase}`, `skiff_last_applied_timestamp_seconds{kind}`, and `process_*`. A part that can't be read is left out and named in `skiff_mac_read_error{part}`. |

CPU and memory come from Mach's host statistics (cgo; a build without cgo
leaves them out). The CPU counter carries on past the 32-bit wrap of
Mach's tick counts while skiff runs; a restart starts it over, which
`rate()` treats as a counter reset. Readings are cached for 5 seconds and
the battery (`pmset`) for a minute. There's no `/metrics/cadvisor`: the one
container is skiff itself, and `/metrics/resource` already covers it.

**Read them through the API server.** Prometheus and metrics-server reach a
kubelet by dialling the node's address, and nothing in the cluster can
dial a Mac: the kubelet API is on loopback, and the Mac only dials out.
Only the API server reaches it, through the tunnel, so read the pages at
`/api/v1/nodes/<mac>/proxy/metrics` (`…/metrics/resource`,
`…/stats/summary`):

```sh
kubectl get --raw /api/v1/nodes/mac-studio/proxy/metrics
```

This means `kubectl top node` shows `<unknown>` for a Mac: metrics-server
only dials nodes directly. Leave Macs out of the kube-prometheus-stack
kubelet scrape too, which also dials port 10250 directly
(`prometheusOperator.kubeletService.selector:
skiff.kurpuis.com/managed!=true`), and scrape them through the API server
instead:

```yaml
# Prometheus scrape config (kube-prometheus-stack:
# prometheus.prometheusSpec.additionalScrapeConfigs)
- job_name: skiff
  scheme: https
  tls_config:
    ca_file: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
  authorization:
    credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
  kubernetes_sd_configs:
    - role: node
      selectors:
        - role: node
          label: skiff.kurpuis.com/managed=true
  relabel_configs:
    - target_label: __address__
      replacement: kubernetes.default.svc:443
    - source_labels: [__meta_kubernetes_node_name]
      target_label: __metrics_path__
      replacement: /api/v1/nodes/$1/proxy/metrics
    - source_labels: [__meta_kubernetes_node_name]
      target_label: instance   # every target's address is the API server's
    - source_labels: [__meta_kubernetes_node_name]
      target_label: node
```

The API server checks `nodes/proxy` for that path. On a real kubelet,
`nodes/proxy` also allows exec into any pod on the node, so grant it for
the Macs alone, by name, not for every node:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: skiff-metrics
rules:
  - apiGroups: [""]
    resources: [nodes/proxy]
    verbs: [get]
    resourceNames: [mac-studio, mac-laptop]   # each Mac's node
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: skiff-metrics
roleRef: { apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: skiff-metrics }
subjects:
  - { kind: ServiceAccount, name: <prometheus>, namespace: <monitoring> }
```

On a Mac, exec doesn't exist (it answers 404), so the grant reaches the
metrics, the stats summary and the skiff pod's log. A new Mac needs its name
added. The same grant lets a person run `kubectl get --raw` on a Mac.

## Things to know

- **Quote YAML 1.1 booleans** in `MacDefaults` keys and values: kubectl reads
  a bare `y`, `n`, `yes`, `no`, `on` or `off` as `true`/`false`.
- **Remote Login** can only be switched by a process with Full Disk Access.
  Grant it to `/usr/local/bin/skiff` in System Settings, Privacy & Security.
- **Passwords go in on stdin.** `MacUser.passwordFrom` and Time Machine
  share passwords are given to `sysadminctl` and `tmutil` at their password
  prompt, never on a command line where `ps` would show them.
- **`MacUser` and `MacGroup` never delete what they didn't make**: an
  account or group that already existed is only managed, and accounts below
  uid 501 or logged in at the screen are never deleted (home folders are
  always kept).
- **`MacTimeMachine`** needs Full Disk Access for skiff, like Remote Login.
- **`MacLoginItem`** takes effect at the user's next login, so it never
  opens an app in the middle of someone's session.
- **`MacAppStoreApp`** needs `mas` installed (a `HomebrewFormula` will do)
  and someone signed in to the App Store. An app already in `/Applications`
  is recognized by its App Store receipt, so that doesn't depend on `mas` or
  Spotlight. Installing and uninstalling need root, so skiff runs `mas` as
  root on behalf of the console user, the way `sudo mas` would. `mas` can
  only install an app the signed-in Apple Account already has, and it finds
  the app to uninstall through Spotlight.
- **`MacUserPackage`** runs the user's own package manager as them, with
  the manager's directory first in PATH. skiff looks for it where it
  usually is: npm in nvm's default Node (`~/.nvm/alias/default`, followed
  through aliases), then Homebrew's; pipx in `~/.local/bin` or Homebrew;
  cargo in `~/.cargo/bin`; go from Homebrew or `/usr/local/go`; VS Code's
  `code` inside the app. Anywhere else (volta, fnm, asdf), set `command`.
  The message says which it used. Global npm packages belong to one Node
  version, so a new nvm default starts without them, and skiff installs
  them there. `go` has no list: the binary in `GOBIN` (or `GOPATH/bin`) is
  the record, and one built from a different package is reported, not
  overwritten.
- **A label change on a Mac reapplies everything there**, since which
  resources select it may have changed. Cheap, but not free with many
  packages.
- **`MacFile` refuses** `/System`, `/usr` (except `/usr/local`), `/bin`,
  `/sbin`, `/var/db`, `/Library/Apple` and skiff's own files, and will not
  write through a symlink. `MacDownload` refuses the same.
- **`MacDownload` installs nothing that doesn't match its `sha256`**, and
  downloads only when the version changes or a file's content drifted (an
  app is only checked for being there, so one that updates itself isn't put
  back). Unpacking refuses entries outside the archive, hard links, links
  that lead out of what's installed, and anything written through a link;
  it skips macOS's `._*` and `__MACOSX` files, which would break an app's
  signature. Downloads carry no quarantine flag, so Gatekeeper doesn't
  check them: the sha256 in git is the check.
- **Who can edit `mac-system` has root on every Mac.** Keep write access
  there to Argo CD.

## Development

```sh
make test     # unit tests, including a strict decode of every example
make crds     # regenerate deploy/crds from api/v1alpha1
make build
```

Layout: `api/v1alpha1` (types), `cmd/skiff`, `internal/controller` (watch,
order, status, ledger), `internal/reconcile` (one reconciler per kind),
`internal/node` (Node and facts), `internal/kubeletapi` (logs and the
pages, through the tunnel), `internal/metrics` (the Mac's numbers and the
pages), `internal/bootstrap` (TLS bootstrap and
renewal), `internal/launchd`, `deploy/`, `examples/`.
