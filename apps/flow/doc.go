// Package flow is Hanzo Flow: unified durable workflows, visual DAG graphs,
// async device runs, and platform cron on the ONE embedded hanzoai/tasks engine.
//
// It consolidates the durable-engine surface (/v1/workflow/*), visual agent DAG
// orchestration (/v1/flows/*, aliased at /v1/flow/*), and thin durable cron
// schedules (/v1/cron/*) into one subsystem ("flow") with one binary, one store,
// and one shared hanzoai/tasks engine (cloud.EmbeddedTasks).
//
// SURFACES:
//
//	/v1/flows/* (alias /v1/flow/*)      Visual DAG definitions, runs, status, and realtime events
//	/v1/flows/namespaces/*              Guarded durable namespace pass-through onto the shared engine
//	/v1/cron/*                          Thin durable cron API backed by hanzoai/tasks schedules & one-shot workflows
//	/v1/workflow/*                      Guarded durable engine surface (namespaces, schedules, activities, mcp, events)
//	/v1/admin/workflow/backup*          SuperAdmin backup schedule controls
//
// TENANCY & GUARDS:
//
// All surfaces enforce cloud's validated principal boundary (principal.OrgOf /
// principal.Acting), seal machine-addressed jobs via HMAC under Deps.MasterKey,
// consume server-side approvals before executing protected DAG runs, and verify
// IAM delegation on scheduled DAG executions.
package flow
