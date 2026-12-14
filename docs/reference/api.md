# REST API

`bilge-pump server` exposes a versioned JSON API under `/api/v1`. The web console
is built on the same API, so anything you can do in the console you can
automate.

- **OpenAPI 3.1 document:** `GET /api/v1/openapi.json`. Open it in Swagger
  UI, Redoc or Postman, or generate a client from it.
- **Authentication:** `Authorization: Bearer <api-token>`. Create tokens in
  the console under *Settings → API tokens*. A token carries its owner's
  role (viewer, operator or admin).
- **Errors** are JSON objects: `{"error": "...", "code": "..."}`, with the
  matching HTTP status.
- **Long-running work** (backups, restores, verify, drills) is queued as a
  **job**. The API returns the job ID immediately; follow progress with
  `GET /api/v1/jobs/{id}` or the live Server-Sent Events log stream.

Example: download the API description and list the endpoints.

```sh
curl -sS https://bilge-pump.example.com/api/v1/openapi.json \
  -H "Authorization: Bearer $BILGE_PUMP_TOKEN" | jq -r '.paths | keys[]'
```

See the OpenAPI document for the authoritative list of endpoints and
schemas. Mutating requests are recorded in the audit log.
