# Kubernetes

The Helm chart at `deploy/helm/bilge-pump` supports two modes:

- `mode: server` *(default)*: a Deployment running `bilge-pump server`, with a
  Service, optional Ingress, ServiceMonitor, NetworkPolicy, PDB and HPA.
- `mode: cronjob`: one CronJob per policy running `bilge-pump backup --policy
  NAME`, for clusters that don't need the console.

```sh
helm install bilge-pump deploy/helm/bilge-pump -n bilge-pump --create-namespace -f my-values.yaml
```

## Minimal values (server, SQLite)

```yaml
envFromSecrets: [bilge-pump-secrets]    # BILGE_PUMP_ADMIN_PASSWORD, GITHUB_TOKEN, ...
persistence:
  size: 200Gi
ingress:
  enabled: true
  className: nginx
  hosts:
    - host: bilge-pump.example.com
      paths: [{path: /, pathType: Prefix}]
  tls:
    - secretName: bilge-pump-tls
      hosts: [bilge-pump.example.com]
config:
  content:
    version: 1
    server:
      publicUrl: https://bilge-pump.example.com
      configMode: database
      auth:
        local:
          bootstrapAdmin: admin
          bootstrapAdminPassword: env:BILGE_PUMP_ADMIN_PASSWORD
```

## Highly available (PostgreSQL)

```yaml
server:
  replicas: 2
  strategy: {type: RollingUpdate}
persistence:
  accessModes: [ReadWriteMany]   # shared cache, e.g. EFS / Azure Files / Filestore
podDisruptionBudget:
  enabled: true
config:
  content:
    server:
      store:
        driver: postgres
        dsn: env:BILGE_PUMP_DATABASE_URL
```

The chart refuses to render `replicas > 1` without PostgreSQL.

## Workload identity

Annotate the service account so bilge-pump reaches S3, KMS, Key Vault or Secret
Manager without static credentials:

```yaml
serviceAccount:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::111111111111:role/bilge-pump            # EKS IRSA
    # azure.workload.identity/client-id: 00000000-0000-0000-0000-000000000000  # AKS
    # iam.gke.io/gcp-service-account: bilge-pump@example.iam.gserviceaccount.com     # GKE
podLabels:
  azure.workload.identity/use: "true"   # AKS only
```

## Security defaults

The pod runs as non-root uid 65532 with a read-only root filesystem, all
capabilities dropped, a `RuntimeDefault` seccomp profile, and no service
account token mounted. `/tmp` is a size-limited `emptyDir`.

## CronJob mode

```yaml
mode: cronjob
cronjobs:
  - name: nightly
    policy: nightly
    schedule: "0 2 * * *"
    timeZone: Etc/UTC
config:
  content: { ... full configuration with sources, destinations, policies ... }
```

To trigger a run by hand:
`kubectl create job --from=cronjob/bilge-pump-nightly bilge-pump-manual-$(date +%s)`.

A plain-manifest example without Helm is in `deploy/kubernetes/cronjob.yaml`.
