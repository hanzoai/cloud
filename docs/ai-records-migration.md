# Migrating AI record clients

The AI service retired four blockchain operations in `hanzoai/ai@dbbefdf2313`.
Cloud now describes the routes served by its pinned AI module, `c5e6ae8077da`.
This is a breaking change for clients using either blockchain provider.

| Retired operation | Client migration |
| --- | --- |
| `POST /v1/ai/records/commit` | Stop submitting records to the primary chain. |
| `POST /v1/ai/records/commit-second` | Stop submitting records to the secondary chain. |
| `GET /v1/ai/records/query` | Stop polling for the primary transaction. |
| `GET /v1/ai/records/query-second` | Stop polling for the secondary transaction. |

For stored audit data, list records with `GET /v1/ai/records` or read one with
`GET /v1/ai/records/{owner}/{name}` using the stored owner and name. The old
`?id=` query is no longer a chain lookup. Record creation, batch insertion,
updates and deletion remain available under the same access rules.

There is no replacement for chain submission or verification in this API.
A successful record write confirms storage only. A `needCommit` value or
historical block and transaction fields cannot establish finality. If your
workflow requires a verified chain receipt, keep that step blocked until you
can independently verify the transaction with the original provider. Preserve
existing receipts and provider identifiers for that purpose.

Remove these calls from retry queues and refresh generated clients and tool
catalogues. Do not rely on receiving the former JSON envelope from a retired
route.
