---
name: mcplo-module-troubleshoot
description: Diagnose MCP Lifecycle Module Operator installation, readiness, conversion, or upgrade failures in ODH, RHOAI, or standalone installations using live Kubernetes reads or case artifacts.
---

# Troubleshoot the MCP Lifecycle Module Operator

Trace the platform operator, module Deployment and `MCPLifecycleOperator/default`,
then the MCP Lifecycle Operator operand. ODH and RHOAI package module manifests
in the platform operator and deploy the module as a separate controller.
Standalone installs start at the module layer.

Use the reported cluster context and installed release. Record the observed
platform, module, and operand images as needed. Use release-matched source for
condition names, prerequisites, and rollout behavior. For artifact-only cases,
use the supplied evidence and give the smallest additional read needed. Avoid
Secret contents and redact credentials from logs and error messages.

Paths refer to the root of the named repository. Use a matching local checkout
or open the [module repository](https://github.com/opendatahub-io/mcp-lifecycle-module-operator)
and select the installed release tag or source commit. Check platform and operand
behavior against their installed revisions as well.

## Find the failing layer

For a platform-managed install, discover the DSC and inspect its
`spec.components.mcplifecycleoperator`, component status, and conditions. For
any install, inspect the cluster-scoped module CR.

```sh
oc --context "$ctx" get datascienceclusters.datasciencecluster.opendatahub.io
oc --context "$ctx" get mcplifecycleoperators.components.platform.opendatahub.io default -o yaml
```

Use `kubectl` where appropriate for standalone Kubernetes. Find the actual
applications namespace from `DSCInitialization.spec.applicationsNamespace`
when set, or from the running Deployments. The module and operand normally have
`app.kubernetes.io/name` labels `mcp-lifecycle-module-operator` and
`mcp-lifecycle-operator` respectively.

| Symptom | Evidence to check |
| --- | --- |
| Module CR or Deployment missing | Confirm the DSC setting, platform release and platform conditions. If the component is meant to be managed, check platform operator events and logs for provisioning or upgrade gates. A disabled component can remove both the module CR and module Deployment. |
| Module Deployment exists but cannot start | Inspect module Pod events and logs. Check the actual module image, registry access, and `SYSTEM_NAMESPACE` and `OPERATOR_VERSION`. Check `valueFrom` for Downward API settings. |
| Module runs but operand is absent or not ready | Read the module CR's current `MCPLifecycleOperatorAvailable` reason and message alongside its generation. For cert-manager, check the Certificate API, then Certificate readiness and mounted serving Secrets by name. For renderer, TLS or apply errors, inspect module logs. For Pod failures, inspect the operand image and Pod events. Compare its image with the platform's operand override or the embedded image when no override is set. |
| Operand is running but platform upgrade is stalled | Compare the desired distribution version from the module namespace's `odh-mcplifecycleoperator-config` ConfigMap with `status.distribution` and the `platform` release entry where reported. For `ConversionCheckPending` or `ConversionCheckFailed`, inspect the reason and error, served and storage versions on `mcpservers.mcp.x-k8s.io`, the conversion webhook Service, EndpointSlices, and certificate readiness. Use the affected release's required versions. Releases that report `V1ConversionVerified` check both v1 and v1beta1. Where reported, track `MCPServerStorageMigrated` separately from readiness. |
| A gateway is missing from platform discovery | Compare module `status.availableMCPGateways` with the live `MCPGatewayExtension`, its readiness and guardrails condition where reported, and the target Gateway and listeners. Check module discovery errors. A discovery entry describes the shared gateway and does not establish a route for a specific server. |

## Continue at the operand

For workload, verification, or route failures on an individual `MCPServer`, use
the `mcplo-troubleshoot` skill. It is available at
`.agents/skills/mcplo-troubleshoot/SKILL.md` in the
[MCP Lifecycle Operator repository](https://github.com/kubernetes-sigs/mcp-lifecycle-operator).
Use `docs/network-policy-posture.md` in the module repository for the restricted
posture and preserve the operand controller's verification path and any
required gateway peers when inspecting explicit ingress rules.

Report the failing layer, relevant version, current condition and reason, and
the next check backed by the evidence. Scope logs to the relevant controller
or Pod and time window. For platform-side failures, consult
`internal/controller/modules/mcplifecycleoperator/handler.go` and
`manifests-config.yaml` in the [platform operator repository](https://github.com/opendatahub-io/opendatahub-operator).
For module-side failures, consult
`internal/controller/mcplifecycleoperator_reconciler.go` in the module repository.
