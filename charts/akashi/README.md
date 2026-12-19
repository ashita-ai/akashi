# Deploy Akashi with Helm

Provide a PostgreSQL database with the `vector` and `timescaledb` extensions.
For a single server connected directly to PostgreSQL, save these values in a
private file and replace the placeholders. Helm stores supplied values in the
release history. Restrict access to release Secrets.

```yaml
akashi:
  adminApiKey: "replace-with-a-random-bootstrap-key"
pgbouncer:
  enabled: false
database:
  url: "postgres://user:password@db.example.org:5432/akashi?sslmode=require"
ollama:
  enabled: false
embedding:
  provider: noop
```

From the repository root, use an available server image tag.

```sh
helm upgrade --install akashi charts/akashi -f private-values.yaml --set-string image.tag="$IMAGE_TAG" --wait
kubectl port-forward svc/akashi 8080:8080
# In another terminal
curl -f http://localhost:8080/readyz
```

The packaged chart uses its `appVersion` when `image.tag` is empty.
An empty database needs `akashi.adminApiKey` on first startup. Once agents
exist, changing this value does not rotate the admin key.

## Production settings

- With **PgBouncer** enabled (the default), supply
  `host`, `user`, `password`, and `name` as raw values under `database`.
  The chart builds separate pooled and direct URLs. Without PgBouncer,
  `database.url` is used for both. Set `database.notifyUrl` to a direct PostgreSQL
  URL if your query URL uses an external pooler. LISTEN needs a dedicated session.
- **Embedded migrations** acquire session advisory locks, so the default
  PgBouncer mode is now `session`. Review available connections when
  upgrading. To keep transaction pooling, apply migrations externally before
  deployment and set `akashi.skipEmbeddedMigrations: true`.
- To share **JWT keys**, set `akashi.jwtSecretName` to an existing Secret containing
  `jwt_private.pem` and `jwt_public.pem` (Ed25519) before scaling. The init
  container copies these files to memory with owner-only permissions. Restart
  pods after rotating the Secret. Without shared keys, every restart invalidates
  tokens and different replicas reject each other's tokens.
- Each pod stores its **event WAL** in a writable `emptyDir` at `/data/wal`.
  Container restarts retain it. Replacing a pod loses unflushed events. For
  persistent storage set `wal.existingClaim` to a dedicated PVC writable by
  UID/GID 10001. This requires one replica with autoscaling disabled. Upgrades
  use `Recreate` and briefly stop service. Never share one WAL across servers.
- The example disables **embeddings** and semantic matching. For bundled Ollama
  remove both the `ollama` and `embedding` overrides and follow the model pull
  command printed by Helm. The default model volume needs a storage class.

The API Service selects only pods labeled
`app.kubernetes.io/component=server`. On an upgrade from an older chart version, the Service may briefly have no endpoints until a new server
passes readiness. The chart reserves the component, name and instance labels.

## Verify locally

With Helm, Python 3 and PyYAML installed, run
`python3 scripts/check_helm.py --image-tag ci-abc123` from the repository root.
The check lints, packages and renders the chart using synthetic credentials and
requires no cluster.
