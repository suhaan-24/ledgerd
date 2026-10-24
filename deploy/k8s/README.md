# Kubernetes

Manifests for running ledgerd on any cluster: `Deployment` (2 replicas,
probes, limits, hardened security context), `Service`, `ConfigMap`,
`PodDisruptionBudget`, and a `Secret` template. `dev/postgres.yaml` is a
throwaway Postgres used only on a local kind cluster.

## Verified on kind (2026-11-30)

These are the exact commands that were run, with the results seen.
Tools: kind v0.31.0 (node image Kubernetes v1.35.0), kubectl v1.36.1, Docker Desktop.

```sh
# 1. Build the image and create a cluster
docker build --build-arg VERSION=$(git rev-parse --short HEAD) -t ledgerd:dev .
kind create cluster --name ledgerd
kind load docker-image ledgerd:dev --name ledgerd

# 2. Database (dev only) and the Secret (never commit real values)
kubectl apply -f deploy/k8s/namespace.yaml
kubectl apply -f deploy/k8s/dev/postgres.yaml
kubectl -n ledgerd create secret generic ledgerd-secrets \
  --from-literal=DATABASE_URL='postgres://ledgerd:ledgerd@postgres:5432/ledgerd?sslmode=disable' \
  --from-literal=JWT_SECRET="$(openssl rand -base64 48)"

# 3. The app
kubectl apply -k deploy/k8s
kubectl -n ledgerd rollout status deploy/ledgerd    # both replicas Ready, 0 restarts

# 4. Try it
kubectl -n ledgerd port-forward svc/ledgerd 18080:80
curl localhost:18080/readyz                          # {"status":"ready"}
open http://localhost:18080/docs
```

What was checked:

| Check | Result |
|---|---|
| Both replicas run migrations at startup at the same time | Both logged `migrations applied` (15 ms and 75 ms: the second waited on golang-migrate's advisory lock); schema applied once |
| `runAsNonRoot`, read-only root FS, all capabilities dropped | Pods Running with 0 restarts |
| Signup → login → account → deposit through the Service | 201s |
| `kubectl rollout restart deploy/ledgerd` while an in-cluster client sent 260 transfers (~6/s) | **260 / 260 returned 201**, no errors during the restart. Run three times: with the original probes, after relaxing the readiness probe to `timeoutSeconds: 3` / `failureThreshold: 3`, and again with the image after the review fixes |
| `kubectl -n ledgerd exec deploy/ledgerd -- /ledgerd -reconcile` | after all three runs: `transfers=781 entries=1562 total_balance=0 balance_mismatches=0` |

Zero errors during a rolling restart come from three settings working
together: `maxUnavailable: 0` (a new pod is Ready before an old one is
stopped), `/readyz` failing for `SHUTDOWN_DELAY` (5s) after SIGTERM so the
Service stops routing to the old pod, then the HTTP server draining
in-flight requests within the 30s `terminationGracePeriodSeconds`.

Clean up: `kind delete cluster --name ledgerd`

## Probes

| Probe | Path | Why |
|---|---|---|
| startup | `/healthz` | up to 60s for DB retries and migrations before liveness starts |
| liveness | `/healthz` | restart only a wedged process; never depends on the DB, so a DB outage cannot cause a restart storm |
| readiness | `/readyz` | pings the DB; fails during shutdown so traffic drains first |

## Production notes

- Use a managed Postgres and put its URL in the Secret (`sslmode=require`).
- The rate limiter is per pod: with N replicas the effective per-user limit
  is up to N× the configured one. A shared store (e.g. Redis) would fix that.
- Migrations run on startup under an advisory lock. For larger teams, run
  `ledgerd -migrate` as a pre-deploy Job and set `MIGRATE_ON_START=false`.
