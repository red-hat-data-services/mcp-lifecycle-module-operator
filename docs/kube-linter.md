# Manifest linting

Run `make lint-manifests` from the repository root with Go, GNU Make, Bash, and jq. The command renders and checks the `default` profile, and fails on findings or tool errors. GitHub Actions uses the same profile and runs all six CEL controls on pull requests to `main`.

Open Data Hub selects this repository's `config` directory in `components.mcplifecycleoperator.odh` of its `manifests-config.yaml`. The deployable root is `config/default`. The lint covers that render and its inputs. Samples, test data, the operand copy in `config/manifests`, and the embedded operand installer are outside the profile. The operand overlay is linted in its source repository.

The manager ClusterRoleBinding carries two check-specific exceptions. The module operator must hold the operand's Secret read permissions to install its RBAC. It creates the operand Deployment and installs the RBAC that allows the operand to create workload Deployments. Kube-linter includes Deployment creation in its Pod-creation check. Delete the corresponding binding annotation to restore the signal for that object when the grant is no longer needed.

The lint covers static manifests. Admission, runtime-created resources and their effective permissions are outside its scope. The `latest-tag` check rejects explicit and implicit `latest` tags. It does not guarantee that the module manager's `odh-stable` tag is immutable. The pinned tools are Kustomize v5.8.1 (matching the repository), kube-linter v0.8.3, and yq v4.54.3. The CEL controls can be rerun with `bash test/kube-linter/custom-checks.sh`.
