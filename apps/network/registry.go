// registry.go — declarative Zero Trust platform registry reconciler.
//
// SuperAdmin operators reconcile platform ZT services and identity dial roles
// via POST /v1/admin/network/registry/reconcile (inline JSON, inline
// registry_yaml, or {} to load ZT_REGISTRY_FILE).

package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	reconcileRegistryAction = "network.registry.reconcile"
	platformZTRole          = "platform-zt"
	defaultBindRole         = "#platform-host"
	startupSyncTimeout      = 2 * time.Minute
)

// RegistrySpec is the declarative Zero Trust platform registry reconciled by
// POST /v1/admin/network/registry/reconcile.
type RegistrySpec struct {
	// Services lists the platform ZT services to upsert (host.v1, intercept.v1, service, bind and dial policies).
	Services []RegistryServiceSpec `json:"services,omitempty" yaml:"services,omitempty"`
	// Identities lists existing ZT identities whose roleAttributes are unioned with declared roles.
	Identities []RegistryIdentitySpec `json:"identities,omitempty" yaml:"identities,omitempty"`
	// RegistryYAML is an optional inline YAML manifest decoded before reconciling.
	RegistryYAML string `json:"registry_yaml,omitempty" yaml:"-"`
}

// UnmarshalJSON accepts both registry_yaml and registryYaml alongside inline arrays.
func (s *RegistrySpec) UnmarshalJSON(data []byte) error {
	var r struct {
		Services     []RegistryServiceSpec  `json:"services"`
		Identities   []RegistryIdentitySpec `json:"identities"`
		RegistryYAML string                 `json:"registry_yaml"`
		RegistryYaml string                 `json:"registryYaml"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	s.Services, s.Identities, s.RegistryYAML = r.Services, r.Identities, firstNonEmpty(r.RegistryYAML, r.RegistryYaml)
	return nil
}

// RegistryServiceSpec declares one platform ZT service and its five managed objects.
type RegistryServiceSpec struct {
	// Name is the service DNS label (lowercase letters, digits, inner hyphens).
	Name string `json:"name" yaml:"name"`
	// Host is the backend address the hosting edge-router forwards TCP traffic to.
	Host string `json:"host" yaml:"host"`
	// Port is the single TCP port (1-65535) when port_range is not specified.
	Port int `json:"port,omitempty" yaml:"port,omitempty"`
	// PortRange is an optional inclusive TCP port range formatted as "low-high".
	PortRange string `json:"port_range,omitempty" yaml:"port_range,omitempty"`
	// ForwardPort enables host.v1 port forwarding with allowedPortRanges.
	ForwardPort bool `json:"forward_port,omitempty" yaml:"forward_port,omitempty"`
	// Intercept is the ZT DNS address intercepted for clients; defaults to "<name>.zt".
	Intercept string `json:"intercept,omitempty" yaml:"intercept,omitempty"`
	// BindRoles overrides the bind policy identityRoles; defaults to ["#platform-host"].
	BindRoles []string `json:"bind_roles,omitempty" yaml:"bind_roles,omitempty"`
}

func (s *RegistryServiceSpec) decode(fn func(any) error) error {
	var w struct {
		Name         string   `json:"name" yaml:"name"`
		Host         string   `json:"host" yaml:"host"`
		Port         int      `json:"port" yaml:"port"`
		PortRangeS   string   `json:"port_range" yaml:"port_range"`
		PortRangeC   string   `json:"portRange" yaml:"portRange"`
		ForwardPortS bool     `json:"forward_port" yaml:"forward_port"`
		ForwardPortC bool     `json:"forwardPort" yaml:"forwardPort"`
		Intercept    string   `json:"intercept" yaml:"intercept"`
		BindRolesS   []string `json:"bind_roles" yaml:"bind_roles"`
		BindRolesC   []string `json:"bindRoles" yaml:"bindRoles"`
	}
	if err := fn(&w); err != nil {
		return err
	}
	s.Name, s.Host, s.Port, s.Intercept = w.Name, w.Host, w.Port, w.Intercept
	s.PortRange, s.ForwardPort = firstNonEmpty(w.PortRangeS, w.PortRangeC), w.ForwardPortS || w.ForwardPortC
	if s.BindRoles = w.BindRolesS; len(s.BindRoles) == 0 {
		s.BindRoles = w.BindRolesC
	}
	return nil
}

// UnmarshalJSON accepts both snake_case and camelCase service registry fields.
func (s *RegistryServiceSpec) UnmarshalJSON(b []byte) error {
	return s.decode(func(v any) error { return json.Unmarshal(b, v) })
}

// UnmarshalYAML accepts both snake_case and camelCase service registry fields.
func (s *RegistryServiceSpec) UnmarshalYAML(n *yaml.Node) error { return s.decode(n.Decode) }

// RegistryIdentitySpec declares dial and operational roles to merge onto an existing ZT identity.
type RegistryIdentitySpec struct {
	// Name is the ZT identity name to look up on the controller.
	Name string `json:"name" yaml:"name"`
	// AuthPolicyID is the optional auth policy identifier declared in registry manifests.
	AuthPolicyID string `json:"auth_policy_id,omitempty" yaml:"auth_policy_id,omitempty"`
	// IsAdmin records whether the manifest marks the identity as an admin.
	IsAdmin bool `json:"is_admin,omitempty" yaml:"is_admin,omitempty"`
	// Roles lists the ZT roleAttributes to union onto the identity.
	Roles []string `json:"roles,omitempty" yaml:"roles,omitempty"`
}

func (s *RegistryIdentitySpec) decode(fn func(any) error) error {
	var w struct {
		Name          string   `json:"name" yaml:"name"`
		AuthPolicyIDS string   `json:"auth_policy_id" yaml:"auth_policy_id"`
		AuthPolicyIDC string   `json:"authPolicyId" yaml:"authPolicyId"`
		IsAdminS      bool     `json:"is_admin" yaml:"is_admin"`
		IsAdminC      bool     `json:"isAdmin" yaml:"isAdmin"`
		Roles         []string `json:"roles" yaml:"roles"`
	}
	if err := fn(&w); err != nil {
		return err
	}
	s.Name, s.Roles = w.Name, w.Roles
	s.AuthPolicyID, s.IsAdmin = firstNonEmpty(w.AuthPolicyIDS, w.AuthPolicyIDC), w.IsAdminS || w.IsAdminC
	return nil
}

// UnmarshalJSON accepts both snake_case and camelCase identity registry fields.
func (s *RegistryIdentitySpec) UnmarshalJSON(b []byte) error {
	return s.decode(func(v any) error { return json.Unmarshal(b, v) })
}

// UnmarshalYAML accepts both snake_case and camelCase identity registry fields.
func (s *RegistryIdentitySpec) UnmarshalYAML(n *yaml.Node) error { return s.decode(n.Decode) }

// RegistryReconcileResult reports the reconciliation outcome of one resource.
type RegistryReconcileResult struct {
	// Kind is "service" or "identity".
	Kind string `json:"kind"`
	// Name is the reconciled service or identity name.
	Name string `json:"name"`
	// ID is the controller resource identifier when present on the fabric.
	ID string `json:"id,omitempty"`
	// Status is one of "created", "updated", "unchanged", or "not_found".
	Status string `json:"status"`
	// Detail provides optional context such as the intercept address or added role count.
	Detail string `json:"detail,omitempty"`
}

// RegistryReconcileOut summarizes a declarative ZT registry reconciliation run.
type RegistryReconcileOut struct {
	// ReconciledServices is the number of declared services reconciled on the fabric.
	ReconciledServices int `json:"reconciled_services"`
	// ReconciledIdentities is the number of declared identities found and reconciled.
	ReconciledIdentities int `json:"reconciled_identities"`
	// Results lists per-resource reconciliation outcomes in declaration order.
	Results []RegistryReconcileResult `json:"results"`
}

// reconcileRegistry idempotently reconciles declarative Zero Trust platform
// services and identity dial roles against the ZT controller.
//
// SuperAdmin only: enforced both by the /v1/admin/network route group and
// inside the handler via principal.SuperFrom (fail-closed 403). Fail-closed 503
// when the ZT controller client is unconfigured. Accepts inline services and
// identities, inline registry_yaml, or an empty body {} to read ZT_REGISTRY_FILE.
func (o ops) reconcileRegistry(ctx context.Context, in *RegistrySpec) (*RegistryReconcileOut, error) {
	actor := strings.TrimSpace(cloud.Who(ctx).User)
	org, _ := principal.OrgFrom(ctx)
	record := func(super bool, outcome audit.Outcome, body any) error {
		if o.s.State.trail == nil {
			return nil
		}
		return o.audit(ctx, reconcileRegistryAction, "", org, actor, super, outcome, body)
	}
	if !principal.SuperFrom(ctx) {
		_ = record(false, audit.Outcome{Result: "deny", Status: http.StatusForbidden, Reason: "SuperAdmin required"}, in)
		return nil, cloud.Super.Refusal()
	}
	if !o.s.State.cl.configured() {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "networking is not configured on this deployment")
	}
	spec, err := resolveRegistrySpec(in)
	if err != nil {
		return nil, err
	}
	svcs, ids, err := normalizeRegistrySpec(spec)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if err := record(true, audit.Outcome{Result: "intent"}, map[string]any{"services": len(svcs), "identities": len(ids)}); err != nil {
		return nil, err
	}
	out, err := reconcileNormalizedRegistry(ctx, o.s.State.cl, svcs, ids)
	if err != nil {
		_ = record(true, audit.Outcome{Result: "error", Status: http.StatusBadGateway, Reason: err.Error()}, nil)
		return nil, err
	}
	_ = record(true, audit.Outcome{Result: "success", Status: http.StatusOK}, map[string]any{
		"reconciled_services": out.ReconciledServices, "reconciled_identities": out.ReconciledIdentities,
	})
	return out, nil
}

func resolveRegistrySpec(in *RegistrySpec) (RegistrySpec, error) {
	var spec RegistrySpec
	if in != nil && strings.TrimSpace(in.RegistryYAML) != "" {
		if err := yaml.Unmarshal([]byte(in.RegistryYAML), &spec); err != nil {
			return RegistrySpec{}, zip.ErrBadRequest("invalid registry_yaml: " + err.Error())
		}
	}
	if in != nil {
		spec.Services, spec.Identities = append(spec.Services, in.Services...), append(spec.Identities, in.Identities...)
	}
	if len(spec.Services) > 0 || len(spec.Identities) > 0 {
		return spec, nil
	}
	path := strings.TrimSpace(os.Getenv("ZT_REGISTRY_FILE"))
	if path == "" {
		return RegistrySpec{}, zip.ErrBadRequest("services, identities, registry_yaml, or ZT_REGISTRY_FILE required")
	}
	return loadRegistryFile(path)
}

func loadRegistryFile(path string) (RegistrySpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return RegistrySpec{}, zip.Errorf(http.StatusInternalServerError, "network: read ZT_REGISTRY_FILE: %v", err)
	}
	var spec RegistrySpec
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		return RegistrySpec{}, zip.ErrBadRequest("invalid ZT_REGISTRY_FILE: " + err.Error())
	}
	if len(spec.Services) == 0 && len(spec.Identities) == 0 {
		return RegistrySpec{}, zip.ErrBadRequest("ZT_REGISTRY_FILE declares no services or identities")
	}
	return spec, nil
}

type normalizedService struct {
	name, host, intercept string
	low, high             int
	forwardPort           bool
	bindRoles             []string
}
type normalizedIdentity struct {
	name  string
	roles []string
}

func normalizeRegistrySpec(spec RegistrySpec) ([]normalizedService, []normalizedIdentity, error) {
	svcs := make([]normalizedService, 0, len(spec.Services))
	for i, s := range spec.Services {
		name, err := label(s.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("services[%d].name %q: %w", i, s.Name, err)
		}
		host := strings.TrimSpace(s.Host)
		if host == "" {
			return nil, nil, fmt.Errorf("services[%d] (%s): host required", i, name)
		}
		low, high, useRange, err := parseServicePorts(s.Port, s.PortRange)
		if err != nil {
			return nil, nil, fmt.Errorf("services[%d] (%s): %w", i, name, err)
		}
		bindRoles := normalizeRoles(s.BindRoles, true)
		if len(bindRoles) == 0 {
			bindRoles = []string{defaultBindRole}
		}
		svcs = append(svcs, normalizedService{
			name: name, host: host, intercept: firstNonEmpty(strings.TrimSpace(s.Intercept), name+ztDNSSuffix),
			low: low, high: high, forwardPort: useRange || s.ForwardPort, bindRoles: bindRoles,
		})
	}
	ids := make([]normalizedIdentity, 0, len(spec.Identities))
	for i, id := range spec.Identities {
		name := strings.TrimSpace(id.Name)
		if name == "" {
			return nil, nil, fmt.Errorf("identities[%d]: name required", i)
		}
		ids = append(ids, normalizedIdentity{name: name, roles: normalizeRoles(id.Roles, false)})
	}
	return svcs, ids, nil
}

func parseServicePorts(port int, portRange string) (int, int, bool, error) {
	if pr := strings.TrimSpace(portRange); pr != "" {
		a, b, ok := strings.Cut(pr, "-")
		l, errL := strconv.Atoi(strings.TrimSpace(a))
		h, errH := strconv.Atoi(strings.TrimSpace(b))
		if !ok || errL != nil || errH != nil || l < 1 || h > 65535 || l > h {
			return 0, 0, false, fmt.Errorf("port_range %q must be \"low-high\" within 1..65535", pr)
		}
		return l, h, true, nil
	}
	if port < 1 || port > 65535 {
		return 0, 0, false, fmt.Errorf("port must be 1-65535 (or set port_range)")
	}
	return port, port, false, nil
}

func reconcileNormalizedRegistry(ctx context.Context, cl *client, svcs []normalizedService, ids []normalizedIdentity) (*RegistryReconcileOut, error) {
	out := &RegistryReconcileOut{Results: make([]RegistryReconcileResult, 0, len(svcs)+len(ids))}
	for _, s := range svcs {
		hostData := map[string]any{"protocol": "tcp", "address": s.host}
		if s.forwardPort {
			hostData["forwardPort"], hostData["allowedPortRanges"] = true, []map[string]int{{"low": s.low, "high": s.high}}
		} else {
			hostData["port"] = s.low
		}
		hostID, _, err := cl.write(ctx, "/configs", map[string]any{"name": s.name + "-host", "configTypeId": hostV1Type, "data": hostData})
		if err != nil {
			return nil, err
		}
		intID, _, err := cl.write(ctx, "/configs", map[string]any{
			"name": s.name + "-intercept", "configTypeId": interceptV1Type,
			"data": map[string]any{"protocols": []string{"tcp"}, "addresses": []string{s.intercept}, "portRanges": []map[string]int{{"low": s.low, "high": s.high}}},
		})
		if err != nil {
			return nil, err
		}
		svcID, fresh, err := cl.write(ctx, "/services", map[string]any{
			"name": s.name, "encryptionRequired": true, "configs": []string{hostID, intID}, "roleAttributes": []string{platformZTRole},
		})
		if err != nil {
			return nil, err
		}
		for _, pol := range []map[string]any{
			{"name": s.name + "-bind", "type": "Bind", "semantic": "AnyOf", "serviceRoles": []string{"@" + svcID}, "identityRoles": s.bindRoles},
			{"name": s.name + "-dial", "type": "Dial", "semantic": "AnyOf", "serviceRoles": []string{"@" + svcID}, "identityRoles": []string{"#" + s.name + "-dial", "#org-admin"}},
		} {
			if _, _, err := cl.write(ctx, "/service-policies", pol); err != nil {
				return nil, err
			}
		}
		status := "updated"
		if fresh {
			status = "created"
		}
		out.ReconciledServices++
		out.Results = append(out.Results, RegistryReconcileResult{Kind: "service", Name: s.name, ID: svcID, Status: status, Detail: s.intercept})
	}
	for _, spec := range ids {
		raw, err := cl.get(ctx, "/identities", url.Values{"filter": {"name=" + strconv.Quote(spec.name)}}.Encode())
		if err != nil {
			return nil, err
		}
		var pg ztPage[ztIdentity]
		if err := json.Unmarshal(raw, &pg); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "zt: decode identities: %v", err)
		}
		i := slices.IndexFunc(pg.Data, func(id ztIdentity) bool { return id.Name == spec.name })
		if i < 0 {
			out.Results = append(out.Results, RegistryReconcileResult{Kind: "identity", Name: spec.name, Status: "not_found", Detail: "identity not found on controller"})
			continue
		}
		existing := pg.Data[i]
		merged, added := unionRoles(existing.RoleAttributes, spec.roles)
		out.ReconciledIdentities++
		if added == 0 {
			out.Results = append(out.Results, RegistryReconcileResult{Kind: "identity", Name: spec.name, ID: existing.ID, Status: "unchanged"})
			continue
		}
		if _, err := cl.call(ctx, http.MethodPatch, "/identities/"+url.PathEscape(existing.ID), "", map[string]any{"roleAttributes": merged}); err != nil {
			return nil, err
		}
		out.Results = append(out.Results, RegistryReconcileResult{Kind: "identity", Name: spec.name, ID: existing.ID, Status: "updated", Detail: fmt.Sprintf("added %d role(s)", added)})
	}
	return out, nil
}

func startRegistrySync(cl *client) func() {
	path, flag := strings.TrimSpace(os.Getenv("ZT_REGISTRY_FILE")), strings.ToLower(strings.TrimSpace(os.Getenv("ZT_REGISTRY_SYNC_ON_STARTUP")))
	if !cl.configured() || path == "" || (flag != "1" && flag != "true" && flag != "yes") {
		return func() {}
	}
	ctx, cancel := context.WithTimeout(context.Background(), startupSyncTimeout)
	go func() {
		defer cancel()
		spec, err := loadRegistryFile(path)
		if err == nil {
			svcs, ids, nerr := normalizeRegistrySpec(spec)
			if err = nerr; err == nil {
				if out, rerr := reconcileNormalizedRegistry(ctx, cl, svcs, ids); rerr != nil {
					err = rerr
				} else {
					cl.log.Info("zt registry startup sync complete", "file", path, "services", out.ReconciledServices, "identities", out.ReconciledIdentities)
				}
			}
		}
		if err != nil {
			cl.log.Warn("zt registry startup sync failed", "file", path, "err", err)
		}
	}()
	return cancel
}

func unionRoles(existing, declared []string) (merged []string, added int) {
	seen := make(map[string]bool, len(existing)+len(declared))
	for _, r := range existing {
		if r = strings.TrimSpace(r); r != "" && !seen[r] {
			seen[r], merged = true, append(merged, r)
		}
	}
	for _, r := range declared {
		if r != "" && !seen[r] {
			seen[r], merged, added = true, append(merged, r), added+1
		}
	}
	slices.Sort(merged)
	return merged, added
}

func normalizeRoles(roles []string, policy bool) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		if r = strings.TrimSpace(r); policy && r != "" && !strings.HasPrefix(r, "#") && !strings.HasPrefix(r, "@") {
			r = "#" + r
		} else if !policy {
			r = strings.TrimPrefix(r, "#")
		}
		if r != "" && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
