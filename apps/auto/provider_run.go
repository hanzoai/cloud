package auto

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
	providerpeer "hanzo.ai/cloud/client/provider"
	"hanzo.ai/cloud/script"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

// providerAct is the peer-plane fallback for executing an action on a provider
// owned by apps/provider when that provider action is not registered in-process.
// Package var only so unit tests can observe or stub peer dispatch; production
// never reassigns it.
var providerAct = func(ctx context.Context, org, providerID, action string, input map[string]any) (any, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	out, err := providerpeer.IntegrationsRun(cloud.For(ctx, org), &client.PieceRunIn{
		Provider: providerID,
		Action:   action,
		Input:    raw,
	})
	if err != nil {
		return nil, err
	}
	if out.Error != "" {
		return nil, errors.New(out.Error)
	}
	var v any
	if len(out.Output) > 0 {
		if err := json.Unmarshal(out.Output, &v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// actProvider is the ONE canonical provider action dispatcher for /v1/autopilot,
// /v1/autopilot flows, in-process InvokeTool, and the unified MCP tool plane.
//
// Resolution order:
//  1. Local provider registry (`provider.ActionFor`), covering built-in core
//     actions, native Go provider actions, and catalog-backed providers (whose
//     Run delegates to apps/provider over the peer plane).
//  2. Peer `apps/provider` fallback (`providerAct`) for non-core providers added
//     in `apps/provider` that are not statically loaded into this process.
//
// In every path, credential custody is strictly pinned to the server-verified
// `org` (never widened from action input).
func actProvider(ctx context.Context, org, providerID, action string, input, prevOutputs map[string]any) (any, error) {
	_, act, err := provider.ActionFor(providerID, action)
	if err == nil {
		return act.Run(ctx, provider.RunContext{
			Org:         org,
			Input:       input,
			PrevOutputs: prevOutputs,
			Token: func(secretName string) ([]byte, error) {
				return tokenSource(ctx, org, providerID, secretName)
			},
		})
	}
	if providerID != coreProvider && providerAct != nil {
		out, perr := providerAct(ctx, org, providerID, action, input)
		if perr == nil {
			return out, nil
		}
		if !errors.Is(perr, plane.ErrNoPeer) {
			return nil, perr
		}
	}
	return nil, err
}

// exposeProviderRun publishes the in-process provider run on the plane. Use
// calls it.
func exposeProviderRun() {
	cloud.Plane().Post("/auto/provider/run", planeProviderRun,
		zip.WithOperationID(client.AutoProviderRun),
		zip.WithSummary("Run one connector action in-process with a credential the caller resolved"))
	cloud.Plane().Post("/auto/tool/run", planeToolRun,
		zip.WithOperationID(client.AutoToolRun),
		zip.WithSummary("Run one native connector action as the caller's org"))
}

// planeToolRun runs one native connector action (shopify_find_order, …) for the
// CALLER'S org, read off the plane context, with the credential that org
// connected: the same dispatch, concurrency bound, metering and audit as
// InvokeTool, because it is InvokeTool. No input names an org, so a sibling can
// spend no other tenant's connection.
func planeToolRun(ctx context.Context, in *client.ToolRunIn) (*client.ToolRunOut, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrForbidden("tool run: no org on the call")
	}
	args := map[string]any{}
	if len(in.Args) > 0 {
		if err := json.Unmarshal(in.Args, &args); err != nil {
			return nil, zip.ErrBadRequest("tool run: args is not a JSON object")
		}
	}
	if mounted != nil {
		if err := standing(mounted, ctx, org); err != nil {
			return nil, err
		}
	}
	out, err := InvokeTool(ctx, org, in.Name, args)
	switch {
	case errors.Is(err, errUnknownTool):
		return nil, zip.ErrNotFound(err.Error())
	case errors.Is(err, errToolBusy):
		return nil, zip.Errorf(http.StatusTooManyRequests, "%v", err)
	case errors.Is(err, ErrNotMounted):
		return nil, zip.Errorf(http.StatusServiceUnavailable, "%v", err)
	case err != nil:
		return nil, zip.Errorf(http.StatusFailedDependency, "%v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "tool run: encode output")
	}
	return &client.ToolRunOut{Output: raw}, nil
}

// planeProviderRun runs one connector action in this process's runtime (script)
// for the CALLER'S org, read off the plane context, with the credential the
// caller resolved and sent. It is how a sibling — knowledge's long-tail sync —
// reaches the runtime without an HTTP hop or a shared secret: the plane is
// already the trust boundary. A failure of the action is an answer (ok false).
func planeProviderRun(ctx context.Context, in *client.ProviderRunIn) (*client.ProviderRunOut, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrForbidden("provider run: no org on the call")
	}
	if !script.Has(in.Provider) {
		return nil, script.Missing(in.Provider)
	}
	var auth any
	if len(in.Auth) > 0 {
		if err := json.Unmarshal(in.Auth, &auth); err != nil {
			return nil, zip.ErrBadRequest("provider run: auth is not JSON")
		}
	}
	var props map[string]any
	if len(in.Props) > 0 {
		if err := json.Unmarshal(in.Props, &props); err != nil {
			return nil, zip.ErrBadRequest("provider run: props is not a JSON object")
		}
	}
	out, err := script.Run(ctx, org, in.Provider, in.Action, auth, props)
	if err != nil {
		return &client.ProviderRunOut{Error: err.Error()}, nil
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &client.ProviderRunOut{Ok: true, Output: raw}, nil
}
