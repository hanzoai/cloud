// Package prompts is your prompt library, versioned, so nothing changes silently.
//
// Every prompt belongs to exactly one org (the gateway-minted X-Org-Id,
// HIP-0026); tenant isolation is the org column, enforced on every query, so
// one tenant can never read or mutate another's prompts. Creating a prompt
// whose name already exists appends a new version — real, inspectable history,
// never a fabricated rollup.
//
// Surface (all org-scoped; the shape console's PromptsModule consumes):
//
//	GET    /v1/ai/prompts            list current prompts for the org   -> {data:[PromptMeta]}
//	POST   /v1/ai/prompts            create or add-a-version            -> PromptDetail
//	GET    /v1/ai/prompts/metrics    real per-prompt stats              -> {data:[...]}
//	GET    /v1/ai/prompts/catalog    the embedded read-only starter set -> {data:[...]}
//	GET    /v1/ai/prompts/:name      prompt detail + version history    -> PromptDetail
//	DELETE /v1/ai/prompts/:name      delete a prompt (+ its versions)
//
// The store is SQLite in cloud.DataDir() (Base/SQLite-only mandate); it holds only
// template text + taxonomy, never a secret.
package prompt
