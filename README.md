# distribution-front

> **Disclaimer:** This software is provided "AS IS" under the MIT License and
> is used entirely at your own risk. You are responsible for ensuring you are
> authorized to connect to and administer any registry you configure, and for
> maintaining backups and reviewing the impact of each action. If deletion is
> enabled, this app can permanently delete image manifests and all tags that
> point to them. To the extent permitted by law, the author and contributors
> accept no responsibility for data loss, service interruption, or other
> damage resulting from its use.

A small, server-rendered web frontend for a Docker Distribution registry. It
uses only the Go standard library and the registry's v2 HTTP API.

## Browse images

Open `/` to browse repositories, select a repository to list its tags at
`/repositories/<repository>`, and select a tag to view image metadata at
`/repositories/<repository>/@tag/<tag>`. Image details use a shared
information section and a card for each platform.

Single-manifest images have one card; multi-platform indexes fetch the config
for every platform and show each platform's details. Attestation descriptors,
including their annotations, are shown separately. On a repository page, tags
pointing to the same manifest digest are grouped and sorted by image creation
time, newest first. Images without a valid timestamp appear last. This uses
the image config's `created` time, not registry upload time. Image environment
variables and filesystem layers are not retrieved or displayed.

## Run locally

```bash
go run .
```

By default, the frontend listens on `:8080` and connects to a registry at
`http://localhost:5000`. `:8080` binds all interfaces; use
`APP_ADDR=127.0.0.1:8080` for local-only access, or restrict access at the
network or reverse-proxy layer. Set configuration through environment
variables:

| Variable | Default | Description |
| --- | --- | --- |
| `APP_ADDR` | `:8080` | HTTP listen address |
| `REGISTRY_URL` | `http://localhost:5000` | Registry base URL (`http` or `https`) |
| `REGISTRY_TIMEOUT` | `10s` | Timeout for each registry request (Go duration) |
| `REGISTRY_PAGE_SIZE` | `100` | Catalog page size, from 1 to 1000 |
| `REGISTRY_DELETE_ENABLED` | `false` | Enable destructive image deletion UI and endpoint |
| `LOG_LEVEL` | `info` | Minimum log severity: `debug`, `info`, `warn`, or `error` |

For example:

```bash
export REGISTRY_URL="https://registry.example.com"
export APP_ADDR=":8080"
go run .
```

## Docker

Build the image and run it bound to localhost. The runtime image is minimal and
runs as a non-root user; the container is also configured read-only with no
Linux capabilities:

```bash
docker build -t distribution-front .
docker run --rm \
  --publish 127.0.0.1:8080:8080 \
  --read-only \
  --cap-drop=ALL \
  --security-opt=no-new-privileges \
  --env REGISTRY_URL="https://registry.example.com" \
  distribution-front
```

The app listens on port 8080 in the container. Configure other settings using
`--env` options. Deletion remains disabled by default; only enable it behind
authenticated access controls and restrict access to trusted operators.

## Kubernetes

This example runs the app as a non-root user with a read-only root filesystem,
all Linux capabilities dropped, privilege escalation disabled, and the
RuntimeDefault seccomp profile. The Service is cluster-internal; add an
authenticated ingress or proxy if external access is needed.

Replace the image and registry URLs with your values. The health probes below
check only that the frontend process is responding; they do not check registry
availability.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: distribution-front
spec:
  replicas: 1
  selector:
    matchLabels:
      app: distribution-front
  template:
    metadata:
      labels:
        app: distribution-front
    spec:
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 15
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: distribution-front
          image: registry.example.com/distribution-front:1.0.0
          imagePullPolicy: IfNotPresent
          ports:
            - name: http
              containerPort: 8080
              protocol: TCP
          env:
            - name: REGISTRY_URL
              value: https://registry.example.com
            - name: REGISTRY_DELETE_ENABLED
              value: "false"
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              cpu: 500m
              memory: 256Mi
          livenessProbe:
            httpGet:
              path: /healthz
              port: http
            periodSeconds: 20
            timeoutSeconds: 2
            failureThreshold: 3
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
            periodSeconds: 10
            timeoutSeconds: 2
            failureThreshold: 3
---
apiVersion: v1
kind: Service
metadata:
  name: distribution-front
spec:
  type: ClusterIP
  selector:
    app: distribution-front
  ports:
    - name: http
      port: 80
      targetPort: http
      protocol: TCP
```

## Health endpoint

`GET /healthz` returns HTTP 204 when the frontend is running. It is a liveness
check only: it does not contact the registry or verify that browse requests can
succeed. Other HTTP methods return 405. There is currently no readiness
endpoint.

## Operational and security notes

- The frontend does not implement registry authentication. It is read-only
  unless deletion is enabled. Point it at a registry that permits the required
  requests, and put the frontend behind appropriate access controls if the
  registry content is not intended for everyone who can reach the frontend.
- Deletion is disabled unless `REGISTRY_DELETE_ENABLED=true`. The registry
  must also allow manifest deletion. This app has no user authentication:
  enable deletion only behind authenticated access controls and restrict
  network access to trusted operators. When TLS terminates at a reverse proxy,
  configure it to overwrite `X-Forwarded-Proto` with the external scheme.
- Distribution deletes manifests by digest, not individual tag aliases. The
  confirmation page lists every tag pointing to the digest; confirming deletes
  the image and all listed tags. Multi-platform images are deleted as one
  index, not platform by platform.
- A repository with no tags is left in place and shows an empty state.
  Manifest deletion does not immediately reclaim blobs; use the registry's
  documented garbage-collection procedure when appropriate.
- Use HTTPS for non-local registry connections. `REGISTRY_URL` must be an
  absolute HTTP(S) URL without credentials, query parameters, or fragments.
- Registry redirects are not followed. This prevents a registry response from
  making the frontend issue requests to an unconfigured host; configure the
  registry to serve API and blob requests directly.
- Registry responses are size-limited. Catalog and tag pagination are each
  bounded to 100 pages and 10,000 entries. Upstream errors are logged without
  returning their response body to the browser.
- Each browse operation has a 25-second overall timeout, in addition to the
  configurable timeout for individual registry requests.
- The process emits structured JSON logs to standard output. It logs HTTP
  method, path, status, and duration; application errors and deletion events
  include relevant context without logging form contents or upstream response
  bodies. Set `LOG_LEVEL` to control the minimum severity; `debug` also logs
  completed registry browse operations.
- The process reads configuration from its environment and keeps no
  application state.

## CI, releases, and dependency updates

Pull requests to `main` run Go tests, `go vet`, CodeQL, and a multi-architecture
container build. The PR build does not publish an image. After a PR is merged,
CI tests the merge and builds one `linux/amd64` and `linux/arm64` image for
GHCR, tagged `main` and `sha-<push-commit>`. Pushes containing only
conventional `ci` commits do not publish an image. Each published image also
gets a `sha-<commit>` tag for the latest non-`ci` commit in the push.

Publishing a GitHub Release from a `v*` tag promotes the already-built image
for the latest non-`ci` commit in its history to the same GHCR version tag
without rebuilding it. This lets releases after CI-only commits reuse the
latest relevant image. The release tag must point to a commit on `main`, and
the main-branch image workflow must finish before publishing the release.

## Development

Run the test suite with `go test ./...`.
