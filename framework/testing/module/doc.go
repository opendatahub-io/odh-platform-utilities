// Package module provides a deployment-neutral technology compatibility kit
// (TCK) for OpenDataHub platform modules.
//
// The package deliberately has no dependency on a module-definition format or
// on a particular installer. Callers describe the deployed module with [Spec],
// construct a [Service] from standard Kubernetes clients, and call
// [Service.Run]. The returned [Result] contains ordered cases and structured
// checks suitable for a CLI, an operator integration test, or a module's own
// test suite.
//
// The TCK is intentionally strict. It verifies discovery and the common module
// status contract, deployment fidelity, UID-safe test-owned instance lifecycle,
// controller restart, ConfigMap-only platform-version probing, optional
// instance recreation, and focused failure diagnostics. Diagnostics never read
// or list Secrets.
package module
