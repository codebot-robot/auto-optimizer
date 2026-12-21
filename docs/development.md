<!--
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Development Guide

This guide covers setting up a development environment, running tests, deploying dependencies to Kubernetes, and managing upstream versions for `auto-optimizer`.

## Prerequisites

- **Go**: Version 1.27.5 or later (or run commands with `GOTOOLCHAIN=auto`).
- **Docker**: A running Docker daemon accessible locally or via `DOCKER_HOST`.
- **Git**: For version control and repository metadata.

Pinned developer tools (`kind`, `kubectl`, `docker`, `docker-buildx`, `protoc`, and `go`) are installed automatically into `.build/bin/` via `ap tool install`, and none need to be installed on your system `PATH`.

## Core Development Tasks

The project uses two primary development scripts located in `dev/tasks/`:

### 1. `dev/tasks/deploy-to-kube`

Installs all cluster infrastructure and prerequisites needed by `auto-optimizer` into the **current kubeconfig context**.

```bash
./dev/tasks/deploy-to-kube
```

#### What It Installs

`deploy-to-kube` installs, in order, and waits for each to be ready:

1. **Namespaces**:
   - `ao-system`: Namespace for auto-optimizer control plane components.
   - `ao-sandboxes`: Namespace where agent sandboxes run.

2. **agent-sandbox**:
   - Upstream manifests (`sandbox.yaml` and `extensions.yaml`) from `kubernetes-sigs/agent-sandbox` pinned to release `v1.0.8`.
   - Applied via `kubectl apply --server-side`.
   - Waits for the `sandboxes.agents.x-k8s.io` CRD to be established and the `agent-sandbox-controller` deployment in `agent-sandbox-system` to roll out.

3. **service-portals**:
   - Sandboxes use `service-portals` in per-node NRI mode. See [docs/design.md](design.md#sandboxes).
   - Clones `gke-labs/service-portals` outside the source tree under `${XDG_CACHE_HOME:-$HOME/.cache}/auto-optimizer/service-portals/<commit>` at pinned commit `f34dec9ccc7282c0821129bb515a39a28de77c0f`.
   - On `kind`, creates the privileged `service-portal-system` namespace and generates throwaway `service-portal-controller-tls` and `service-portal-controller-ca` Secrets. It builds `service-portal-controller`, `service-portal-agent`, and `service-portal-nri-plugin` with `ap build`, then deploys `k8s/controller.yaml` and `k8s/node-agent.yaml` with `ap deploy --skip-push --wait=false`.
   - On a non-kind cluster, skips installation unless `INSTALL_SERVICE_PORTALS=true` and requires an existing `service-portal-controller-tls` Secret in `service-portal-system`. When enabled, it deploys `k8s/controller.yaml` and `k8s/node-agent.yaml` with `ap deploy --wait=false`.
   - Runs `dev/tasks/configure --client-allowlist="system:serviceaccount:ao-system:ao"` and waits for `deployment/service-portal-controller` and `daemonset/portal-node-agent` in `service-portal-system` to roll out.

4. **in-cluster-storage (ObjectFS)**:
   - Clones `gke-labs/in-cluster-storage` outside the source tree under `${XDG_CACHE_HOME:-$HOME/.cache}/auto-optimizer/in-cluster-storage/<commit>` at pinned commit `8ece1bbfdefb4afaceac89dec3eaa112428917a9`.
   - Deploys upstream manifests without patching using `ap deploy`. `ap deploy` builds the images and applies the manifests, prefixing image references with `IMAGE_PREFIX`.
   - On local `kind` clusters:
     - Builds in-cluster-storage images (`certsigner`, `objectfs-controller`, `objectfs-fuse-holder`, `objectfs-node-daemon`, `wal-buffer`, and `fakes3` when `OBJECTFS_BACKEND` is unset) with `ap build`.
     - Loads `fakes3` into kind and deploys it when `OBJECTFS_BACKEND` is unset.
     - Runs `ap deploy --skip-push --wait=false`.
     - Applies the `objectfs-config` ConfigMap pointing `backend` to `fakes3` or `OBJECTFS_BACKEND`.
     - Injects S3 credentials into `wal-buffer` and `objectfs-controller` StatefulSets via a Kubernetes Secret and `kubectl set env` when using `fakes3`.
   - Waits for the `wal-buffer` StatefulSet, `objectfs-controller` StatefulSet, `objectfs-fuse-holder` DaemonSet, and `objectfs-node-daemon` DaemonSet to roll out successfully.
   - Waits for the `objectfs-exclusive-local` StorageClass to be established.

5. **auto-optimizer (`ao`)**:
   - Deploys control plane manifests in `k8s/ao.yaml` and the custom resource definitions in `k8s/crds/`:
     - `ServiceAccount` `ao` in `ao-system`.
     - `Role` and `RoleBinding` in `ao-sandboxes` granting access to `sandboxes`, `pods`, `events`, `persistentvolumeclaims`, `heroruns`, `sessions`, and `sessionmessages`, without `pods/exec` or `pods/portforward`.
     - `ServiceAccount`, `Role`, `RoleBinding`, and `Job` named `ao-spiffe-credentials` in `ao-system`. The Job runs `ao spiffe-credentials` to create or validate the `spiffe-authority` Secret, create or renew the `ao-svid` Secret, and create or update the `spiffe-bundle` ConfigMap.
     - `ConfigMap` `ao-config` in `ao-system` setting server, SPIFFE credential path, and sandbox configuration.
     - `PersistentVolumeClaim` `ao-state` in `ao-system` for state directory persistence.
     - `Deployment` `ao` in `ao-system` running `ao serve` with the `ao-state` `PersistentVolumeClaim`, read-only `ao-svid` and `spiffe-bundle` mounts, and a read-only root filesystem.
     - `Service` `ao` ClusterIP on port 8080 named `http` and port 8081 named `grpc`.
   - Copies the `service-portal-controller-ca` Secret from `service-portal-system` into `ao-system` when it exists.
   - Builds container images (`ao`, `geminicli-toolbox`, `sandbox-go`, and `sandboxd`) with `ap build` and loads them into kind or pushes them to `IMAGE_PREFIX`.
   - Deletes any prior `ao-spiffe-credentials` Job in `ao-system` and runs `ap deploy` to apply manifests with image tags replaced.
   - On kind, patches `deployment/ao` with `--insecure-no-auth` and `--workspace-storage-class=objectfs-exclusive-local`. It sets `OPENAI_MODEL=fake-eliza`, `SANDBOX_IMAGE=${IMAGE_PREFIX}/geminicli-toolbox:${IMAGE_TAG}`, and `SANDBOXD_IMAGE=${IMAGE_PREFIX}/sandboxd:${IMAGE_TAG}` in `ao-config` by default. It also omits the `AO_SPIFFE_*` keys from `ao-config` so local gRPC clients connect without mutual TLS. When `service-portal-controller-ca` exists in `service-portal-system` and `PORTAL_CONTROLLER_ADDR` is unset, it also sets `PORTAL_CONTROLLER_ADDR=service-portal-controller.service-portal-system.svc:8443`.
   - On non-kind clusters, keeps `AO_SPIFFE_CERT_FILE`, `AO_SPIFFE_KEY_FILE`, and `AO_SPIFFE_BUNDLE_FILE` in `ao-config` so `ao serve` enforces gRPC SPIFFE mutual TLS.
   - Waits for the `heroruns`, `sessions`, and `sessionmessages` CRDs to be established and waits for `job/ao-spiffe-credentials` in `ao-system` to complete. On kind or when `ao-web-auth` exists in `ao-system`, it also waits for `deployment/ao` to roll out. On non-kind clusters without `ao-web-auth`, it logs a warning and skips the rollout wait.

#### Interacting with the In-Cluster Control Plane

##### Connecting to the In-Cluster Server

After `deploy-to-kube` completes, port-forward the `ao` service to your machine:

```bash
kubectl -n ao-system port-forward svc/ao 8081:8081
```

In another terminal, use `ao session send` to send a prompt to the in-cluster server on a local `kind` cluster:

```bash
ao session send demo "run: uname -a"
```

That command works without TLS flags on `kind` because `deploy-to-kube` configures the server with `--insecure-no-auth` and omits `AO_SPIFFE_*` from `ao-config`. On non-kind clusters, `ao serve` requires SPIFFE mutual TLS on port 8081. See [gRPC SPIFFE mTLS](sessions.md#grpc-spiffe-mtls) and [Deploying to a Real Cluster](#deploying-to-a-real-cluster) for the client credential flags.

The command streams events from the server and outputs the assistant's reply. You can verify the sandbox created by the server in the sandbox namespace:

```bash
kubectl get sandboxes -n ao-sandboxes
```

Client commands default to `--server 127.0.0.1:8081` (configurable via `--server` or the `AO_SERVER` environment variable).

##### Accessing the Web UI

To access the server-rendered web UI running in the cluster:

```bash
kubectl -n ao-system port-forward svc/ao 8080:8080
```

Open `http://localhost:8080/` in your browser to view repositories, runs, and transcripts.

##### Configuring a Real Model (e.g. Gemini)

By default on kind, `deploy-to-kube` sets `OPENAI_MODEL=fake-eliza` so no external API keys are needed.

To use a real model such as Gemini:

1. Create the `ao-model-keys` secret in `ao-system` with your API key:
   ```bash
   kubectl create secret generic ao-model-keys \
     -n ao-system \
     --from-literal=GEMINI_API_KEY="your-api-key"
   ```

2. Pass `OPENAI_MODEL` when running `deploy-to-kube`:
   ```bash
   OPENAI_MODEL=gemini-3.5-flash ./dev/tasks/deploy-to-kube
   ```
   Or update the `ao-config` ConfigMap directly and restart the deployment:
   ```bash
   kubectl -n ao-system patch configmap ao-config --type=merge -p '{"data":{"OPENAI_MODEL":"gemini-3.5-flash"}}'
   kubectl -n ao-system rollout restart deploy/ao
   ```

#### Component Selection

`deploy-to-kube` supports selecting which components to deploy using the `COMPONENTS` environment variable or the `--only <component>` flag:

- **Components**: `agent-sandbox`, `service-portals`, `objectfs`, and `ao`.
- **Defaults**:
  - On `kind` clusters: defaults to `agent-sandbox,service-portals,objectfs,ao`.
  - On non-kind clusters: defaults to `ao`.
- **Command-line flag**: `--only <component>` accepts one or more comma-separated components, or can be passed multiple times (for example, `--only ao` or `--only agent-sandbox,ao`).
- **Existing controller protection**: `deploy-to-kube` checks whether `crd/sandboxes.agents.x-k8s.io` is already present with version `v1beta1` served. If an existing install is detected, `deploy-to-kube` skips installing agent-sandbox and preserves the existing controller. To force reinstallation, set `FORCE_AGENT_SANDBOX=1`.
- **Optional storage**: On non-kind clusters, `deploy-to-kube` skips ObjectFS if `OBJECTFS_BACKEND` is unset instead of failing.
- **Service portals on non-kind clusters**: On non-kind clusters, `deploy-to-kube` skips installing service-portals unless explicitly requested via `INSTALL_SERVICE_PORTALS=true`, printing the prerequisites that the operator must provide (NRI on the nodes and the TLS Secret).

#### Idempotence

`deploy-to-kube` is idempotent. Running it a second time against an already-configured cluster will make no changes, detect existing resources and rollouts, and exit `0` within seconds. Sibling checkouts are cached and reused at their pinned commits.

#### Deploying to a Real Cluster

See [docs/running.md](running.md) for a step-by-step runbook on setting up credentials, writing your first goal, and watching a run produce a pull request.

To deploy `auto-optimizer` to a real cluster (such as Google Kubernetes Engine):

1. Set your `kubectl` context to your target cluster:
   ```bash
   kubectl config use-context <my-cluster-context>
   ```

2. Configure Docker credentials for your container registry. For Google Artifact Registry:
   ```bash
   gcloud auth configure-docker us-west1-docker.pkg.dev
   ```

3. Create the `ao-forge`, `ao-web-auth`, and optional `ao-model-keys` Secrets in `ao-system`. Run `./dev/tasks/setup-secrets` to create the namespace and configure these Secrets interactively, or create the namespace and each Secret manually:
   ```bash
   kubectl create namespace ao-system --dry-run=client -o yaml | kubectl apply -f -
   ```
   - `ao-model-keys` holds model credentials such as `GEMINI_API_KEY`:
     ```bash
     kubectl create secret generic ao-model-keys \
       -n ao-system \
       --from-literal=GEMINI_API_KEY="your-api-key"
     ```
     Alternatively, configure Vertex AI with Workload Identity as described below to avoid storing API keys in the cluster.
   - `ao-forge` holds GitHub App credentials (`GITHUB_APP_ID` and `GITHUB_APP_PRIVATE_KEY`) or a personal access token (`GITHUB_TOKEN`) with `repo` scope on the target repository:
     ```bash
     kubectl create secret generic ao-forge \
       -n ao-system \
       --from-literal=GITHUB_TOKEN=...
     ```
   - `ao-web-auth` holds GitHub OAuth credentials and a session key of at least 32 bytes. Non-kind deployments run `ao serve` without `--insecure-no-auth`, so `ao serve` requires this Secret to start:
     ```bash
     kubectl create secret generic ao-web-auth \
       -n ao-system \
       --from-literal=AO_GITHUB_CLIENT_ID="<client-id>" \
       --from-literal=AO_GITHUB_CLIENT_SECRET="<client-secret>" \
       --from-literal=AO_SESSION_KEY="$(openssl rand -hex 32)"
     ```

4. Deploy `ao` with `IMAGE_PREFIX` pointing to your container registry, along with `AO_PUBLIC_URL` and `AO_GITHUB_ALLOWED_USERS` for GitHub OAuth:
   ```bash
   IMAGE_PREFIX=us-west1-docker.pkg.dev/gke-labs-corp-dev/images \
   AO_PUBLIC_URL=https://ao.example.com \
   AO_GITHUB_ALLOWED_USERS=<github-login> \
   ./dev/tasks/deploy-to-kube --only ao
   ```

   When deploying to non-kind clusters, `deploy-to-kube` creates the `ao-system` and `ao-sandboxes` namespaces, pushes the `ao`, `geminicli-toolbox`, `sandbox-go`, and `sandboxd` images to `IMAGE_PREFIX`, deploys manifests using `ap deploy`, and sets `SANDBOX_IMAGE` to `${IMAGE_PREFIX}/geminicli-toolbox:${IMAGE_TAG}` and `SANDBOXD_IMAGE` to `${IMAGE_PREFIX}/sandboxd:${IMAGE_TAG}` in `ao-config`. Pass `AO_PUBLIC_URL` and `AO_GITHUB_ALLOWED_USERS` because `ao serve` requires both when `ao-web-auth` is configured. You can also pass `OPENAI_MODEL` to specify the model (for example, `OPENAI_MODEL=gemini-2.5-flash`), `AO_REPOS` to configure comma-separated repository URLs to watch, and `AO_PR_PUBLIC_URL` for run page links in pull request bodies. The sandbox image must exist in `IMAGE_PREFIX` for sandboxes to pull. Verify it is present in the registry with:
   ```bash
   gcloud artifacts docker images list ${IMAGE_PREFIX}
   ```

5. Issue a SPIFFE client SVID for your CLI because non-kind deployments require SPIFFE mutual TLS on the gRPC port:
   ```bash
   ao spiffe-credentials \
     --authority-namespace=ao-system \
     --identity=namespace=ao-system,service-account=ao-cli
   ```
   That command creates Kubernetes Secret `ao-system/ao-cli-svid` with keys `svid.pem` and `svid_key.pem`. It also ensures ConfigMap `ao-system/spiffe-bundle` with key `bundle.pem`. It does not write local files. Extract those keys to local files before running a local gRPC client:
   ```bash
   mkdir -p -m 700 /tmp/ao-cli-spiffe
   kubectl -n ao-system get secret ao-cli-svid -o jsonpath='{.data.svid\.pem}' | base64 -d > /tmp/ao-cli-spiffe/svid.pem
   kubectl -n ao-system get secret ao-cli-svid -o jsonpath='{.data.svid_key\.pem}' | base64 -d > /tmp/ao-cli-spiffe/svid_key.pem
   chmod 600 /tmp/ao-cli-spiffe/svid_key.pem
   kubectl -n ao-system get configmap spiffe-bundle -o jsonpath='{.data.bundle\.pem}' > /tmp/ao-cli-spiffe/bundle.pem
   ```
   See [gRPC SPIFFE mTLS](sessions.md#grpc-spiffe-mtls) for server trust-domain and client allowlist options.

6. Port-forward the in-cluster service to your workstation:
   ```bash
   kubectl -n ao-system port-forward svc/ao 8081:8081
   ```

7. Send a request with your SPIFFE client credentials to verify the server and sandbox:
   ```bash
   ao session send demo "run: uname -a" \
     --spiffe-cert-file /tmp/ao-cli-spiffe/svid.pem \
     --spiffe-key-file /tmp/ao-cli-spiffe/svid_key.pem \
     --spiffe-bundle-file /tmp/ao-cli-spiffe/bundle.pem \
     --spiffe-allowed-id spiffe://cluster.local/ns/ao-system/sa/ao
   ```
   You can also supply these settings with the `AO_SPIFFE_CERT_FILE`, `AO_SPIFFE_KEY_FILE`, `AO_SPIFFE_BUNDLE_FILE`, and `AO_SPIFFE_ALLOWED_IDS` environment variables.

> **Note on Session Persistence:** State now survives `ao` pod restarts on the PersistentVolumeClaim. ObjectFS (epic #33) is what makes it survive node loss and allows more than one replica.

If you also need ObjectFS on a real cluster, provide `OBJECTFS_BACKEND` (such as `gs://my-bucket/prefix` or `s3://my-bucket/prefix`) and include `objectfs` in `--only` (for example, `--only ao,objectfs`).

##### Using Vertex AI with Workload Identity (No In-Cluster API Key)

On GKE, the `ao` control plane pod can call Gemini through Vertex AI using Workload Identity federation, avoiding the need for an API key Secret in the cluster.

###### IAM Setup

Configure IAM permissions by running the idempotent setup script with your Google Cloud Project ID (or ensure your active gcloud project is set):

```bash
./dev/tasks/setup-vertex-iam <PROJECT_ID>
```

For the corp-dev cluster:
```bash
./dev/tasks/setup-vertex-iam gke-labs-corp-dev
```

The script:
1. Enables `aiplatform.googleapis.com` on the Google Cloud project.
2. Grants `roles/aiplatform.user` on the project directly to the Kubernetes ServiceAccount via direct Workload Identity federation:
   - Member: `principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<PROJECT_ID>.svc.id.goog/subject/ns/ao-system/sa/ao`
   - Role: `roles/aiplatform.user`

No Google Service Account (GSA) and no IAM annotations on the Kubernetes ServiceAccount are needed.

> **Note:** Granting IAM policy bindings requires the `resourcemanager.projects.setIamPolicy` permission on the project (e.g. `roles/resourcemanager.projectIamAdmin` or `roles/owner`).

For the corp-dev cluster:
- **Project**: `gke-labs-corp-dev`
- **Project Number**: `616677675326`
- **Workload Identity Pool**: `gke-labs-corp-dev.svc.id.goog`
- **Principal**: `principal://iam.googleapis.com/projects/616677675326/locations/global/workloadIdentityPools/gke-labs-corp-dev.svc.id.goog/subject/ns/ao-system/sa/ao`

###### Deployment Configuration

When deploying to a non-kind cluster, `dev/tasks/deploy-to-kube` automatically reads `VERTEX_PROJECT` from `gcloud config get-value project` and sets it in `ao-config`.

You can also set or change `VERTEX_PROJECT` and optional `VERTEX_LOCATION` (defaults to `global`) manually in `ao-config`:

```bash
kubectl -n ao-system patch configmap ao-config --type=merge -p '{"data":{"VERTEX_PROJECT":"gke-labs-corp-dev","VERTEX_LOCATION":"global"}}'
kubectl -n ao-system rollout restart deploy/ao
```

When `VERTEX_PROJECT` is set and neither `GEMINI_API_KEY` nor `OPENAI_BASE_URL` is set, `ao` connects to the Vertex AI OpenAI-compatible endpoint using Google Application Default Credentials / Workload Identity. Model names on this endpoint should be fully specified with the provider prefix, for example `OPENAI_MODEL=google/gemini-3.5-flash`.

#### Bumping Pinned Versions

All upstream dependencies are pinned in variables at the top of `dev/tasks/deploy-to-kube`:

```bash
AGENT_SANDBOX_VERSION="v1.0.8"
SERVICE_PORTALS_COMMIT="f34dec9ccc7282c0821129bb515a39a28de77c0f"
IN_CLUSTER_STORAGE_COMMIT="8ece1bbfdefb4afaceac89dec3eaa112428917a9"
```

To bump a version:
- **`AGENT_SANDBOX_VERSION`**: Check releases at [kubernetes-sigs/agent-sandbox/releases](https://github.com/kubernetes-sigs/agent-sandbox/releases) and update the version tag.
- **`SERVICE_PORTALS_COMMIT`**: Check latest commits at [gke-labs/service-portals/commits/main](https://github.com/gke-labs/service-portals/commits/main) and update the commit SHA.
- **`IN_CLUSTER_STORAGE_COMMIT`**: Check latest commits at [gke-labs/in-cluster-storage/commits/main](https://github.com/gke-labs/in-cluster-storage/commits/main) and update the commit SHA.

After updating versions, run `./dev/tasks/test-e2e` to verify compatibility.

#### Building `sandboxd` from Source

The `sandboxd` image is built by `ap build` from the pinned repository commit in `images/sandboxd/Dockerfile`. To bump the pin, update the `SANDBOXD_COMMIT` (and optionally `SANDBOXD_REPO`) `ARG` default in `images/sandboxd/Dockerfile`.

---

### 2. `dev/tasks/test-e2e`

Prepares a local `kind` cluster and deploys dependencies for end-to-end testing. This script is discovered and run automatically by `ap e2e` before executing the Go E2E tests, but can also be run standalone to prepare or reset the local cluster.

```bash
./dev/tasks/test-e2e
```

#### What It Does

1. **Tool Setup**: Installs pinned developer tools (`kind`, `kubectl`, `docker`, `docker-buildx`, `protoc`, `go`) via `ap tool install` into `.build/bin/` and places them on `PATH`.
2. **Cluster Creation**: Creates a `kind` cluster named `auto-optimizer` (or reuses an existing one if already present). The cluster is kept alive by default after preparation and test runs so you can inspect resources or rerun tests.
3. **Deployment**: Executes `dev/tasks/deploy-to-kube` against the cluster to deploy all prerequisites.

#### Options and Flags

- `--cleanup` or `-c`: Deletes the `auto-optimizer` kind cluster and exits without creating a new cluster, deploying dependencies, or running tests.
  ```bash
  ./dev/tasks/test-e2e --cleanup
  ```
- `--delete` or `-d`: Deletes any existing `auto-optimizer` cluster before creating a fresh one and deploying dependencies to start fresh.
  ```bash
  ./dev/tasks/test-e2e --delete
  ```

---

## End-to-End Testing

End-to-end tests are implemented in `tests/e2e/e2e_test.go` using the test harness in `tests/e2e/harness.go`. Tests skip automatically unless `RUN_E2E=1` is set, ensuring unit test runs (`ap test`, `go test ./...`) pass without a Kubernetes cluster.

### Running E2E Tests via `ap` (Recommended)

The single unified path to run the full end-to-end test suite is:

```bash
GOTOOLCHAIN=auto go run github.com/gke-labs/gke-labs-infra/ap@latest e2e
```

When `ap e2e` runs:
1. `dev/tasks/test-e2e` runs first to ensure tools are installed, create the local `auto-optimizer` kind cluster, and deploy dependencies via `deploy-to-kube`.
2. `ap`'s Go e2e task runs second, executing `RUN_E2E=1 go test -v -count=1 -timeout 30m ./tests/e2e/...` against the prepared cluster.

### Running E2E Tests Directly Against an Existing Cluster

If you already have a cluster prepared (via `./dev/tasks/test-e2e`, `./dev/tasks/deploy-to-kube`, or a remote Kubernetes cluster), you can run the Go E2E tests directly:

```bash
RUN_E2E=1 go test -v -count=1 ./tests/e2e/...
```

To run a specific subtest:

```bash
RUN_E2E=1 go test -v -count=1 -run TestSmoke/SandboxHealth ./tests/e2e/...
```

#### Test Coverage

Subtests in `TestSmoke` verify:
- `SandboxHealth`: Creates a minimal `Sandbox` (`agents.x-k8s.io/v1beta1`) in `ao-sandboxes` running `sandboxd`, waits for `Ready`, port-forwards to port 8080, queries `/v1/health` for `{"status":"ok"}`, and deletes the sandbox.
- `ObjectFSPVCWrite`: Creates a `PersistentVolumeClaim` with `storageClassName: objectfs-exclusive-local` and `ReadWriteOncePod` access mode. Launches a test Pod writing to the mounted volume, verifies successful exit and output, and deletes test resources.
- `ServicePortals`: Verifies that the `service-portal-controller` Deployment and `portal-node-agent` DaemonSet in `service-portal-system` are ready.
- `SandboxGoImage`: Runs a Pod using the `sandbox-go` image as UID 1000, verifies `go version` and `go build` succeed, and deletes the Pod.

---

## Presubmits and CI

The repository uses `ap` from `gke-labs-infra` for code generation, formatting, and CI presubmits.

### Running with `ap`

```bash
# Regenerate presubmits, workflows, and format code
GOTOOLCHAIN=auto go run github.com/gke-labs/gke-labs-infra/ap@latest generate //...

# Run E2E tests
GOTOOLCHAIN=auto go run github.com/gke-labs/gke-labs-infra/ap@latest e2e

# Run linter
GOTOOLCHAIN=auto go run github.com/gke-labs/gke-labs-infra/ap@latest lint

# Run unit tests
GOTOOLCHAIN=auto go run github.com/gke-labs/gke-labs-infra/ap@latest test
```

### GitHub Actions Presubmits

Pull requests run the presubmits defined in `.github/workflows/ci-presubmits.yaml`, which are generated by `ap generate`:
- `ap-build`: Builds container images with `ap build`.
- `ap-verify-generate`: Verifies that generated files are in sync with `ap generate`.
- `ap-lint`: Static analysis and formatting check.
- `ap-test`: Unit tests.
- `ap-e2e`: Runs `ap e2e` against a kind cluster in CI (preparing the cluster via `dev/tasks/test-e2e` and executing the Go test suite).
