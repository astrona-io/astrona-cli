# Runtimes: kind vs qemu

A lab's `runtime.type` picks which backend astrona spins up. Every command (`run`, `submit`, `destroy`, `test`) works the same way regardless of which one a lab uses — they all resolve to the same `LabEnvironment` shape internally.

```yaml
runtime:
  type: kind   # default — omit the whole `runtime:` block for the same effect
```

## `kind` (default)

A local Kubernetes cluster via [kind](https://kind.sigs.k8s.io/), on whichever container engine (Docker or Podman) astrona finds first on your `PATH`. This is the default and needs no `runtime:` block at all — every pre-existing lab config with no `runtime.type` keeps working unchanged.

### Cluster shape (`runtime.kind`)

By default a lab gets kind's defaults: one control-plane node, the node image bundled with the installed `kind`, and the kindnet CNI. A lab that needs more declares [`runtime.kind`](../reference/lab-config.md#runtimekind):

```yaml
runtime:
  kind:
    version: v1.31.2          # match the exam's Kubernetes version
    nodes:
      workers: 2              # scheduling, taints, drain, DaemonSets
    networking:
      disableDefaultCNI: true # bring your own CNI in bootstrap
      podSubnet: 192.168.0.0/16
```

astrona renders this into a kind cluster config file (a private temp file, removed afterwards) and runs `kind create cluster --config <file> --image <node image>`. The rendered config is printed in the run log (`astrona logs view`), and the step line shows the shape, e.g. `Create kind cluster "astro-my-lab" (podman; kindest/node:v1.31.2, 1 control plane + 2 workers, no default CNI)`.

Things to know:

- **Version vs. kind release.** `version: v1.31.2` boots `kindest/node:v1.31.2`. Node images are built per kind release, so pick one listed in the release notes of the `kind` version your students use — or pin `image:` by digest from those notes for a fully reproducible lab. If creation fails, the error names the image to check.
- **`disableDefaultCNI`.** Nodes stay `NotReady` and pods `Pending` until the lab's own `bootstrap` installs a CNI — that's expected, and it's exactly what a CNI lab wants the student (or bootstrap) to fix.
- **Resources.** Every node is a container. Two workers roughly triples the memory of a single-node lab — keep an eye on Podman/Docker Desktop VM limits. Caps: 3 control planes, 6 workers.
- **Not exposed, on purpose.** kind's own config can also bind-mount host directories into nodes (`extraMounts`), publish node ports on all interfaces (`extraPortMappings`), and patch kubeadm arbitrarily (`kubeadmConfigPatches`). A lab config can come from any URL or git repo, so astrona only accepts the typed fields above — a remote lab can shape its cluster, but can't use it to reach into the student's machine. (The only host port mapping astrona ever generates is the gateway addon's own, always on `127.0.0.1`.)

### Addons (`runtime.kind.addons`)

Common cluster components a lab can switch on instead of installing them in its own bootstrap scripts:

```yaml
runtime:
  kind:
    addons:
      cni: calico            # Calico v3.32.2 instead of kindnet — enforces NetworkPolicy
      certManager: true      # cert-manager v1.21.2
      metricsServer: true    # metrics-server v0.9.0 — kubectl top, HPA
      gatewayAPI: envoy      # Gateway API + Envoy Gateway v1.9.2, GatewayClass "eg"
```

They're installed right after the cluster is created and before `bootstrap`, in a fixed order (CNI first — nothing schedules without one — gateway last), each waited on until it's actually ready, so bootstrap scripts and manifests can rely on them. Adds roughly a minute per addon on a fresh machine, less once images are cached.

**Supply chain.** Each addon is pinned to one upstream release. The manifest's SHA-256 is compiled into astrona; it's downloaded over HTTPS once, verified, cached in `~/.astrona/cache/addons/<sha256>.yaml`, and re-verified on every use — a mismatch is never applied. A lab config chooses *which* addons, never *what* gets applied or from where. New versions arrive with astrona releases.

**Gateway API from the host browser.** With `gatewayAPI: envoy`, every Gateway with `gatewayClassName: eg` shares one Envoy deployment. Listeners on port **80** and **443** are reachable from your machine at `127.0.0.1:8080` / `127.0.0.1:8443` (change with `gatewayPorts`). `*.localtest.me` resolves to `127.0.0.1`, so an HTTPRoute with `hostnames: [web.localtest.me]` is at `http://web.localtest.me:8080`:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: { name: lab }
spec:
  gatewayClassName: eg
  listeners: [{ name: http, protocol: HTTP, port: 80 }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: web }
spec:
  parentRefs: [{ name: lab }]
  hostnames: [web.localtest.me]
  rules: [{ backendRefs: [{ name: web, port: 80 }] }]
```

Under the hood astrona adds a NodePort Service (`envoy-gateway-system/astrona-gateway`, node ports 30080/30443) in front of the shared Envoy and has kind map those node ports to the host — on `127.0.0.1` only. Gateways report `Programmed`, so `waitFor: [{resource: gateway/lab, condition: Programmed}]` works. `astrona test` installs the same addons but skips the host port mapping, so it never clashes with a running `astrona run` of the same lab.

Classic `Ingress` isn't offered: ingress-nginx is retired upstream. Cilium isn't offered yet (it has no plain-manifest release).

- After `kind create cluster`, astrona waits until the `default` ServiceAccount exists before anything else runs — kind returns slightly before the cluster accepts Pods, which used to make a lab's first `kubectl apply` fail intermittently (`serviceaccount "default" not found`).
- `bootstrap.manifests` / `testing.manifests` apply against the cluster via `kubectl --context kind-<cluster-name>`.
- `validation.checks` of type `resourceExists`/`podReady` run against the same context.
- Scripts (`bootstrap.init`, `teardown.init`, `validation.script`) run on the **host** — there's no VM to SSH into — with `KUBECONFIG` set to the lab's own kubeconfig (see below), so a plain `kubectl` in a script always hits the lab.
- Those scripts, and `command` checks, also get the lab's cluster by name, so they never need to hardcode it:

  | Variable | Value |
  | --- | --- |
  | `ASTRONA_KUBE_CONTEXT` | The context in `KUBECONFIG`, `kind-astro-<lab>` |
  | `ASTRONA_KIND_CLUSTER` | The kind cluster, `astro-<lab>`. Its node containers are `$ASTRONA_KIND_CLUSTER-control-plane`, `$ASTRONA_KIND_CLUSTER-worker`, `$ASTRONA_KIND_CLUSTER-worker2`, … |
  | `ASTRONA_CONTAINER_ENGINE` | `docker` or `podman`, whichever runs the cluster: `"$ASTRONA_CONTAINER_ENGINE" exec "$ASTRONA_KIND_CLUSTER-control-plane" …` |

  A script that uses them works unchanged on any cluster that sets them, for example a cluster shared by several labs. Keep a fallback for an older astrona that does not set them: `${ASTRONA_KUBE_CONTEXT:-kind-astro-<lab>}`.

  In a [hands-on exam](../guides/lab-exams.md), several tasks share one exam cluster. Their scripts and checks get `ASTRONA_KUBE_CONTEXT=exam-<n>` and `ASTRONA_KIND_CLUSTER=astro-exam-<attempt>-<n>`, with a `KUBECONFIG` whose current context is `exam-<n>`. A script that checks the current context against `ASTRONA_KUBE_CONTEXT` passes there as it does in a normal run.
- `runtime.portForwards` exposes in-cluster services on `127.0.0.1` — see [Port forwards](#port-forwards).

### DNS for the lab network (`runtime.kind.dns`)

```yaml
runtime:
  kind:
    dns: [1.1.1.1, 1.0.0.1]   # default: 8.8.8.8, 8.8.4.4
```

With Podman, right after the cluster is created the CLI sets the upstream DNS servers of the `kind` network (`podman network update --dns-add …`). Node and container names still resolve on the network itself. Every other lookup goes to these servers instead of your computer's resolver. That covers the kubelet's image pulls and CoreDNS's upstream for pods. Without `dns`, the CLI uses Google Public DNS (`8.8.8.8`, `8.8.4.4`), so a slow or broken host resolver (a VPN, a hotel network) does not stall the lab. At most 3 IP addresses.

The `kind` network is shared by every kind cluster on the machine, so the last lab created sets it. Docker networks have no upstream-DNS setting, so with Docker the lab uses the host's DNS. If the update fails, the lab still starts, with a warning, and uses your computer's DNS. To undo it: `podman network update --dns-drop 8.8.8.8 --dns-drop 8.8.4.4 kind`.

### Preloaded images (`runtime.kind.preloadImages`)

```yaml
runtime:
  kind:
    preloadImages:
      - nginx:1.27-alpine
      - busybox:1.36
```

Right after the cluster is created (before addons and bootstrap), each image is made available inside every node so pods start without pulling it:

1. If your container engine (Docker/Podman) doesn't have it yet, it's pulled once on the host — after that, repeat `astrona run`/`astrona test` need no network for it.
2. It's saved to a private temporary archive and loaded with `kind load image-archive` into every node.

Why: faster lab start (no per-node pulls), no Docker Hub rate limits in CI, and labs that work offline once the host has the images. Pod events show `Container image "…" already present on machine`.

Rules: every image needs an explicit tag or digest, never `:latest` or untagged — Kubernetes always re-pulls those (`imagePullPolicy: Always` by default), which would make preloading pointless. At most 30 images. Images are pulled for the host's architecture, which is the nodes' architecture too.

Astrona honors `KIND_EXPERIMENTAL_PROVIDER=docker` or `podman` for engine detection as well as Kind commands. An explicitly selected engine must be installed and running; astrona will not silently switch to the other engine. With no provider set, it prefers a running Docker daemon, then Podman.

### Image preloading on Linux and WSL

For Docker versions that support `save --platform` (daemon API 1.48+), astrona exports preloaded images for the Docker daemon's Linux architecture only. This avoids Kind's `content digest ... not found` import failure with Docker's containerd image store and multi-platform images such as `nginx:1.27-alpine`. Older Docker versions and Podman retain their existing archive export behavior.

The ATS000 first lab deliberately starts with a mistyped image tag. Its initial `ImagePullBackOff` is the exercise; the correct `nginx:1.27-alpine` image is preloaded. After repairing the Deployment, its two replicas should become ready without another registry pull.

For Podman, astrona expands Docker Hub shorthand (`nginx:1.27-alpine` → `docker.io/library/nginx:1.27-alpine`, `team/app:1` → `docker.io/team/app:1`) before inspecting, pulling and saving images. Explicit registries remain as written. This works on Ubuntu without configuring Podman's unqualified search registries or answering a registry prompt.


### Pausing a lab (`astrona stop` / `astrona start`)

```sh
astrona stop my-lab     # stops the node containers, pauses port forwards
astrona start my-lab    # starts them again, waits for the API, restarts port forwards
```

Stopping frees the CPU and memory the lab's node containers use without losing anything — the cluster, its workloads and its port forward definitions all come back on `start`. `astrona list` shows a paused lab as `Stopped`; `astrona destroy` works on it as usual. With no lab name, `stop` picks the only running kind lab and `start` the only stopped one (or the lab from `-c`).

Limits:

- **Single control plane only.** A lab with `nodes.controlPlanes` > 1 is refused: its node containers get new IP addresses on restart, and etcd's peer configuration is bound to the old ones, so the API never comes back. Use `astrona destroy` + `astrona run` for those.
- **kind labs only** for now; qemu labs aren't supported yet.
- Pods restart with their nodes, so anything not persisted (e.g. `emptyDir`, in-memory state) starts fresh.

### Kubeconfig isolation

Every kind lab gets its own kubeconfig, `~/.astrona/kind/<lab>/kubeconfig` (mode `0600`), containing only that cluster. astrona:

- **points your kubectl at the lab once it's ready, and back on destroy.** When `astrona run` (or a full `astrona reset`) has the lab ready, the `kind-<lab>` context becomes the current-context of your own kubeconfig (`$KUBECONFIG` is respected, like kubectl does) and astrona prints which context you had before:

    ```text
    kubectl now points at this lab (kind-astro-my-lab). Your previous context "prod" comes back with: astrona destroy astro-my-lab
    ```

    `astrona destroy` (or deleting the lab after a passing `astrona submit`) switches back to that context — but only if the lab's context is still current: if you've switched to another one meanwhile, that's left as it is and destroy says so. If the previous context no longer exists, nothing is switched and destroy says so; if you had none, it's unset again. The context to go back to is kept in `~/.astrona/labs/<lab>.json` (mode `0600`). Starting a lab over (`run` on a running lab, `reset`) keeps the context from before the lab first ran. Labs started on top of each other chain: run lab A (from `prod`), then lab B (from A's context), and destroying A first hands `prod` on to B, so destroying B still brings you back to `prod`. The context is put back before the lab is deleted — if the delete then fails, your context stays restored and a later `astrona destroy` just removes what's left.
- `--keep-context` on `run`/`reset` leaves your current-context alone: reach the lab with `astrona shell` or `kubectl --context kind-astro-<lab> …`. Either way, the switch never happens mid-build — `kind create cluster`'s own switch is undone straight away, and only the finished lab is made current.
- still lets kind add the `kind-<lab>` context to your own kubeconfig, so `kubectl --context kind-astro-<lab> …` works from any terminal.
- runs lab scripts and `command` validation checks with `KUBECONFIG=<lab kubeconfig>`, plus `ASTRONA_KUBE_CONTEXT`, `ASTRONA_KIND_CLUSTER` and `ASTRONA_CONTAINER_ENGINE` (see [above](#kind-default)).
- deletes the file on `astrona destroy`.

To work in a lab:

```sh
astrona shell my-lab                      # isolated Bash terminal; `exit` to leave
astrona shell my-lab -- k9s               # or run one command
export KUBECONFIG=$(astrona kubeconfig my-lab)
```

Inside `astrona shell`, `$ASTRONA_LAB` holds the lab name (e.g. add it to your prompt). With no lab-name, both commands use the lab config from `-c`, or the only running kind lab. A lab created by an older astrona (no isolated kubeconfig yet) gets one generated on first use.

### Terminal workspaces

Kind terminals in the browser workspace and `astrona shell` run in a dedicated container.
`/workspace` is both the starting directory and `$HOME`, backed by
`~/.astrona/runtime/<lab>/work` on your machine (`~/.astrona-dev` for development
builds). New and reopened terminals share this directory. To bring in a
file, copy it into that directory from your normal host terminal.

The first opening builds a tools image with Bash, kubectl, Helm, k9s, Git,
Python, Vim and Nano. Later openings reuse it. This requires a running Docker
or Podman engine and internet access for the first build. Host binaries and
shell startup files are not available inside the terminal. Run Astrona commands,
including `astrona resource`, from your normal host terminal.

The container receives only this lab's Kubernetes credentials, including its
linked clusters. It has a read-only system filesystem, no added Linux capabilities,
and no access to your home directory, SSH agent or container engine socket.
`cd /` can explore the container's Linux filesystem; it cannot reach host paths.
An isolation failure stops terminal startup; Astrona does not open a host shell
as a fallback. Kubernetes commands still have administrative access to the lab's
clusters. This protection covers student terminals, not author-supplied bootstrap,
validation or resource scripts run by the host CLI.

QEMU terminals and `astrona ssh` work inside the VM, starting in
`~/.astrona/runtime/<lab>` in the remote user's home. No host directory is shared.
SSH local-command escapes, user SSH configuration and agent forwarding are disabled.
The CLI's own SSH connections that run lab scripts as the `astrona` account use the
same isolation, plus key-only, non-interactive login with a connect timeout.

Closing a terminal or reopening the browser workspace preserves workspace files.
Deleting the lab or playground and a full reset discard them. A soft reset keeps
Kind workspace files. Copy anything you want to keep out before deleting a run.

### Port forwards

A kind lab can declare [`runtime.portForwards`](../reference/lab-config.md#runtimeportforwardsn) so a student reaches in-cluster services from their own browser or client, without running `kubectl port-forward` themselves:

```yaml
runtime:
  portForwards:
    - name: web
      resource: svc/frontend
      hostPort: 8080
      targetPort: 80
      scheme: http
```

`astrona run` starts them last, after bootstrap scripts, manifests and `waitFor` gates, waits up to 30s for each to become ready, and prints how to reach them:

```text
Port forwards (bound to 127.0.0.1 only):
    web   Ready      http://127.0.0.1:8080   ->  svc/frontend:80 (ns default)    Frontend UI
    db    NotReady   tcp://127.0.0.1:5432    ->  svc/postgres:5432 (ns data)

  Not ready yet (still retrying in the background):
    db: error: unable to forward port because pod is not running. Current status=Pending
```

**How it works.** Each forward gets its own detached supervisor process (a hidden `astrona port-forward supervise`), which runs `kubectl --context kind-<lab> port-forward --address 127.0.0.1 …` and restarts it with backoff (1s doubling up to 10s) whenever it exits — plain `kubectl port-forward` dies whenever the pod behind it restarts. State lives in `~/.astrona/portforward/<lab>/<name>/` (`spec.json`, `status.json`, `supervisor.pid`, `supervisor.log` — check the log when a forward won't come up).

Stopping a forward checks the saved process start time before signalling its process group. For older records without that timestamp, the process must identify itself as the supervisor for that exact lab and forward. An unrelated process that reused the PID is left alone.

**Status** (`astrona port-forward list`):

| Status | Meaning |
|---|---|
| `Ready` | kubectl reported `Forwarding from …` **and** the local port accepts a TCP connection right now |
| `NotReady` | Supervisor running, kubectl not forwarding yet/again — pod not running, no endpoints, restart backoff |
| `Error` | The same non-transient kubectl failure 3+ times in a row (e.g. `services "x" not found`) — still retrying, likely needs a fix. "Pod not running yet" and "lost connection to pod" stay `NotReady` however long they last |
| `Stopped` | Supervisor not running (stopped, killed, reboot, or the cluster was deleted) — `astrona port-forward start -c <config>` |

`Ready` proves kubectl is listening on the host side, not that the application in the pod answers.

**Security.** Forwards always bind `127.0.0.1` — the address can't be set from the config, so a lab config fetched from a URL or git repo can never expose the cluster to your network. Host ports below 1024 are rejected, and `resource`/`namespace` are validated as Kubernetes names before they reach kubectl (passed as an argument list, never through a shell).

**Lifecycle.**

- `astrona run` — starts them (replacing any already running for the lab). A forward that fails or isn't ready yet only warns; the lab is still up.
- `astrona port-forward list|start|stop` — inspect, (re)start after a reboot, stop. See the [CLI reference](../reference/cli/astrona_port-forward.md).
- `astrona destroy` — stops them before deleting the cluster. With `teardown.keepCluster: true` they keep running too.
- `astrona test` — never starts them (CI has no browser, and they'd clash on host ports with a real `run`).

## `qemu`

Boots one or more full virtual machines from a base image instead of a container-backed cluster — for labs that need a real OS: kernel modules, systemd, package managers, multi-host networking, anything a container can't give you.

```yaml
runtime:
  type: qemu
  qemu:
    - image:
        type: url          # "file" | "url" | "oci"
        source: "https://cloud-images.ubuntu.com/.../noble-server-cloudimg-amd64.img"
        checksum: "sha256:..."   # optional but strongly recommended
      arch: amd64
      cpus: 2
      memoryMB: 2048
      diskSizeGB: 20
```

Key differences from `kind`:

- There's no `KubeContext` — `bootstrap.manifests`/`testing.manifests` are rejected with an error if set, since there's no kubectl-reachable cluster.
- Every script (`bootstrap.init`, `teardown.init`, `validation.script`) runs **inside the VM over SSH**, as a dedicated `astrona` superuser account (passwordless sudo, key-auth only) that astrona provisions on every VM — separate from the human-facing `student` account. Each account gets its own ephemeral ed25519 keypair, generated and removed on teardown. Script content is piped over stdin to `bash -s` — never interpolated into a shell string. They never fall back to the host: if the VMs are already gone when `astrona destroy` runs, `teardown.init` is skipped with a warning.
- `astrona ssh <lab-name>` opens an interactive session into a running VM (name as shown by `astrona list`, with or without the `astro-` prefix) as `student` by default — override with `--user`. It logs in with the lab's ephemeral key; for a lab that sets `sshPasswordAuth`, `--ask-password` logs in with the password instead — ssh itself prompts for it (no echo), so it never appears in the process list, your shell history or astrona's environment. The older `--password <pw>` still works but is deprecated and warns on every use: the password sits in argv (visible in `ps`) and shell history, and astrona hands it to ssh through an environment variable that ssh's local helper processes inherit. Root SSH login is disabled on the VM. After `astrona run` finishes, a **Connect:** block prints the ready-to-paste `astrona ssh <name>` command for each VM.
- `student` can be locked down (sudo removed, password auth disabled) without affecting bootstrap/testing/teardown, since those always run as the independent `astrona` account.
- Base images are cached under `~/.astrona/cache/images` — inspect with `astrona images list`. Checksum verification is strongly recommended (`image.checksum`/`image.checksums`) but not required; an unverified image falls back to an online freshness check plus the existing cache.
- A base image must be self-contained: astrona refuses a qcow2 that declares its own backing file or an external data file (`data_file`), since either is a path stored in the image that could point at any file on your machine. The one exception is an `oci` artifact that ships a delta together with its base (e.g. `image.qcow2` backed by `base.qcow2`): astrona flattens the two into one image, but only after checking that every file in the backing chain resolves — symlinks included — to a file inside the pulled artifact, is qcow2, and declares its backing format explicitly.
- `astrona destroy` only signals the saved qemu PID if that process is still this VM's `qemu-system` process (started with `-name astrona-<lab>`). If the PID now belongs to something else — e.g. after a host reboot — it warns, leaves that process alone, and just removes the lab's state.
- A new VM has 6 minutes in total to accept SSH and finish cloud-init. cloud-init counts as finished when `cloud-init status --wait` exits 0, or exits 2 (done with recoverable errors only, as Fedora Cloud images sometimes report) — the run then shows a warning with those errors and continues. A critical cloud-init error (exit 1) keeps the VM from becoming ready. Every SSH connection the CLI makes itself (readiness, scripts, checks, resource upload) gives up connecting after a few seconds and drops a connection the VM stops answering for about 30 s; an SSH failure (exit 255) is reported as an unreachable VM, never as a failed check. `astrona ssh` sessions have no time limit.
- A VM that fails to start — the image, disks, seed or launch fails, or it never becomes SSH-ready — leaves nothing behind: astrona stops the qemu process it started (with the same check) and removes the VM's state under `~/.astrona/qemu/<vm>/` (disks, keys, seed, pidfile, console log). The last lines of the VM's console are kept in the run log. Base images and the image cache are never touched.
- A VM state dir without `handle.json` under `~/.astrona/qemu/` — left by an older astrona version, or by a run killed before it saved its handle — is removed with its disks by `astrona destroy <lab>` (that lab's own dir) and by [local data cleanup](../guides/local-data.md#vm-state-from-older-versions). It is kept, with an error or a preview note, while a `qemu-system` process with `-name astrona-<vm>` is still running, and symlinks there are never followed.

### Image sources

`image.type` is one of:

| Type | `source` is | Notes |
|---|---|---|
| `file` | a local path (relative to the lab config's base directory) | no download, no freshness check |
| `url` | an `http(s)://` URL to a `.qcow2`/cloud image | downloaded and cached; `checksum`/`checksums` recommended |
| `oci` | an OCI registry reference (e.g. `ghcr.io/...`) | pulled via [`oras`](https://oras.land/) |

`{ARCH}` in `source` (and `file`) is replaced with the guest arch (`amd64` or `arm64`), so one config can name a tag per arch: `ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-cks-{ARCH}`.

An `oci` source can also be a multi-arch image index — one tag that lists an image per platform, such as `ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-cks`. astrona picks the `linux/<arch>` image out of the index and pulls only that one; an index with no image for the guest arch fails with an error naming the platform. Without a checksum, astrona follows the digest of that platform's image, so a republished image for another arch does not trigger a new download.

### Single VM vs multi-VM

`runtime.qemu` is always a list. A single-VM lab is a one-element list whose entry has no `name` — the original shape every qemu lab used. Its entry may still carry its own `bootstrap`/`validation` block: it runs in the one VM right after the root one. Add a second entry (each one now named) to make it a multi-VM lab:

```yaml
runtime:
  type: qemu
  networks:
    - name: internal
      cidr: 10.10.0.0/24
  qemu:
    - name: jumphost
      image: { type: url, source: "...", checksum: "sha256:..." }
      networks:
        - { name: internal, ipv4: 10.10.0.10 }
      sshAccess: [backend]     # passwordless SSH from jumphost into backend
    - name: backend
      image: { type: url, source: "...", checksum: "sha256:..." }
      networks:
        - { name: internal, ipv4: 10.10.0.11 }
```

In a multi-VM lab:

- Each VM's saved handle identifies its parent lab. Creation and config-based teardown reserve the VM names and refuse names belonging to another lab, even when the names match the config. A child without readable ownership is kept; inspect it and use `astrona destroy <exact-vm-name>` if you intend to remove it. Destroying a parent by name rechecks each discovered child's ownership before removing it.

- Every VM gets an implicit host-only management NIC (astrona's own control channel) in addition to any declared `networks`.
- `sshAccess` wires up passwordless SSH from one named VM into another — both must already share a `runtime.networks` segment; it doesn't create connectivity on its own, only trust over a path that already exists.
- The lab's shared root `bootstrap`/`validation` run once per VM, in `runtime.qemu`'s order; a VM's own nested `bootstrap`/`validation` block (if set) runs after that, scoped to just that VM. A nested `validation` block's `command` checks run inside that VM, and its results are suffixed `(vmName)` — see [Grading](grading.md#script-checks-validationscript-validationscripts).

## Choosing one

Default to `kind` unless a lab specifically needs a full OS, kernel-level behavior, or multi-host networking that a Kubernetes cluster can't model — it's faster to boot and has no VM image to manage.
