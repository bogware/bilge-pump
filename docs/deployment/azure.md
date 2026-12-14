# Azure

## Azure Container Apps

Container Apps runs `bilge-pump server` well, using managed identity for Azure
DevOps, Blob Storage and Key Vault.

1. Create a **user-assigned managed identity** and grant it:
   - *Storage Blob Data Contributor* on the backup container (plus
     permission to set immutability policies, if used);
   - *Key Vault Crypto User* on the key used by the `azure-keyvault` wrapper,
     and *Key Vault Secrets User* for `azure-kv:` references;
   - access to your Azure DevOps organization (add the identity as a user,
     see [Azure DevOps](../guides/azure-devops.md)).
2. Create an **Azure Files** share for `/data` (the cache) and mount it in
   the app.
3. Use **Azure Database for PostgreSQL – Flexible Server** for state, and
   store the DSN in Key Vault.
4. Deploy:

```sh
az containerapp create -n bilge-pump -g rg-bilge-pump \
  --environment cae-bilge-pump \
  --image ghcr.io/bogware/bilge-pump:0.5.0 \
  --user-assigned <identity-resource-id> \
  --ingress external --target-port 8080 \
  --min-replicas 1 --max-replicas 1 \
  --env-vars BILGE_PUMP_CONFIG=/data/bilge-pump.yaml BILGE_PUMP_CACHE_DIR=/data AZURE_CLIENT_ID=<identity-client-id> \
  --cpu 1 --memory 4Gi
```

Point the liveness probe at `/healthz` and the readiness probe at `/readyz`.
In the configuration, use `method: managed-identity` with `clientId:` set to
the identity's client ID for sources, storage and Key Vault wrappers.

## AKS

Use the [Helm chart](kubernetes.md) with Azure Workload Identity (the
`azure.workload.identity/client-id` service account annotation and the
`azure.workload.identity/use: "true"` pod label), and set
`method: workload-identity` in the configuration.

## Azure VMs

Install the binary, assign a managed identity to the VM, and run
`bilge-pump daemon` under systemd, or as a Windows service using the platform's
service tooling.
