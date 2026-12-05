# skiff

Manage Macs from a Kubernetes cluster, with root on each Mac, through a
[Virtual Kubelet](https://github.com/virtual-kubelet/virtual-kubelet)
provider.

Each Mac runs one small binary as a root launchd daemon. It joins the cluster
as a node (`mac-<hostname>`), and pods bound to it run as launchd jobs from a
local allowlist. Desired state lives in git, so a Mac that is asleep or away
just catches up when it comes back.

Status: design and a working spike. See [managed-macs.md](managed-macs.md)
for the plan, the decisions behind it, and the Phase 0 results.

## Layout

- `managed-macs.md`: plan, decisions, spike results, open questions.
- `spike/`: Phase 0 spike. A Virtual Kubelet node with a mock provider: TLS
  bootstrap from a k3s (`K10`) or ferry (`F10`) bootstrap token, the k3s agent
  tunnel, and kubelet-API auth. `cd spike && go build`.
