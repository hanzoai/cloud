// Package readiness holds the process state its health endpoints report: the
// subsystems that mounted fail-closed (Degraded), live vital dependency probes
// (RegisterVitalProbe / CheckVitalProbes), and whether a graceful drain has
// begun (Draining), which turns /readyz to 503.
package readiness
