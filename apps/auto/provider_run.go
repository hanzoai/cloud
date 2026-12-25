package auto

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/script"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// exposeProviderRun publishes the in-process connector run on the plane. Use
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
