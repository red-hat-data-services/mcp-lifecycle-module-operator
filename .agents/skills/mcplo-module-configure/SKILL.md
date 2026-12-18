---
name: mcplo-module-configure
description: Configure or review the MCP Lifecycle Module Operator in Open Data Hub, Red Hat OpenShift AI, or a standalone module installation.
---

# Configure the MCP Lifecycle Module Operator

Identify the installed ODH or RHOAI release and whether the platform manages
the module. Use the actual controller images and the platform release branch
when checking supported fields.

Paths refer to the root of the named repository. Use a matching local checkout
or open the [module repository](https://github.com/opendatahub-io/mcp-lifecycle-module-operator)
and select the installed release tag or source commit. Check platform and operand
behavior against their installed revisions as well.

## Platform-managed installation

- Find the cluster's `DataScienceCluster` and inspect
  `spec.components.mcplifecycleoperator.managementState`. Use the existing DSC
  configuration or its declarative source to set `Managed` or `Removed`.
  Inspect the field on the actual DSC, including after an upgrade. Releases can
  supply a default DSC that explicitly enables the component while the handler
  treats an omitted state as `Removed`.
- The platform operator provisions the module Deployment and
  `MCPLifecycleOperator/default`. The module renders and reconciles the MCP
  Lifecycle Operator operand. To review image or namespace settings, use the
  platform release configuration and the live Deployments. The platform selects
  the module image and supplies the operand override through
  `RELATED_IMAGE_ODH_MCP_LIFECYCLE_OPERATOR_IMAGE`. `SYSTEM_NAMESPACE` comes from
  the module Pod namespace in the supplied manifests. Keep those settings at
  the platform layer.
- Before disabling, identify affected MCP servers and workloads and describe the
  impact of removing their controller. Verify the DSC reports `Removed` and
  check the actual state of the module CR, both Deployments, and affected
  workloads after reconciliation.

## Standalone module installation

Use `README.md` and `config/samples/mcplifecycleoperator.yaml` in the module
repository for the selected release. Confirm its prerequisites, including
cert-manager where the operand requires it. Configure `spec.managementState` on the
cluster-scoped `components.platform.opendatahub.io/v1alpha1`
`MCPLifecycleOperator/default`. For a custom or mirrored operand image, use the
install mechanism supported by that release. The module can fall back to the
image in its embedded manifests when there is no runtime override.

## Verify the result

Check the module CR conditions, the module and operand Deployments, and the DSC
component status for a platform-managed install. `MCPLifecycleOperatorAvailable`
reports operand availability. If an upgrade is in progress, also check
`status.distribution`, `status.releases`, and the conversion condition when the
installed version reports them.

For a namespaced `MCPServer` manifest, use the `mcplo-configure` skill. It is
available at `.agents/skills/mcplo-configure/SKILL.md` in the
[MCP Lifecycle Operator repository](https://github.com/kubernetes-sigs/mcp-lifecycle-operator).
Use `docs/network-policy-posture.md` in the module repository for the installed
network posture.

To check platform-managed behavior, consult
`internal/controller/modules/mcplifecycleoperator/handler.go` and
`manifests-config.yaml` in the [platform operator repository](https://github.com/opendatahub-io/opendatahub-operator).
