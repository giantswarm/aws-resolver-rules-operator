# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Support Flatcar `KarpenterMachinePool`s on EKS clusters. When the owning MachinePool has a bootstrap config (an `EKSConfig` with the Ignition format), the operator takes the same path as on CAPA clusters: it uploads the bootstrap data to the bucket in `AWSManagedControlPlane.spec.s3Bucket` and gives the EC2NodeClass the `Custom` AMI family with an Ignition stub that points to it. Pools without a bootstrap config keep using AL2023 userdata rendered by Karpenter.

## [0.31.1] - 2026-12-16

### Fixed

- Allow the monitoring agent to scrape the operator metrics.

## [0.31.0] - 2026-12-16

### Changed

- Pass the KarpenterMachinePool's `spec.ec2NodeClass.kubelet` to the EC2NodeClass as it is, instead of hardcoded `systemReserved`, `kubeReserved` and `evictionHard` values. This applies on EKS clusters and on CAPA clusters whose KarpenterMachinePool has a `release.giantswarm.io/version` label of 37.0.0 or newer. Older CAPA releases keep the hardcoded values, because Karpenter replaces all nodes as drifted when the kubelet configuration changes, and they switch with the upgrade to v37, which replaces the nodes anyway. A KarpenterMachinePool without `kubelet` gets an EC2NodeClass without it.

### Fixed

- Carry the KarpenterMachinePool's kubelet `maxPods` to the EC2NodeClass on EKS clusters, where Karpenter renders the node userdata.

## [0.30.1] - 2026-11-18

### Fixed

- Use optimistic locking when adding or removing the KarpenterMachinePool finalizer, so a patch built from an outdated object fails with a conflict instead of overwriting other controllers' finalizers.
- Skip the finalizer patch when the finalizer is already added or removed, so reconciliations no longer fail with a conflict on every outdated read.

## [0.30.0] - 2026-11-10

### Changed

- CI: architect orb 10.16.7. It signs the image again when a Rekor entry already exists but the registry has no signature, which failed `push-to-registries` on 10.10.0, and it pushes the chart to the git catalogs with the architect GitHub App instead of the `catalogbot` account. A nancy scan the Sonatype API refuses no longer fails `go-build`: it prints `NOT SCANNED:` and records a failed JUnit test.

### Fixed

- Use optimistic locking when adding or removing finalizers, so a patch built from an outdated object fails with a conflict instead of adding back finalizers other controllers have removed.
- CI: mirror release images to the China registry with `sync-china-registry`.
- Bump `golang.org/x/net` to v0.62.0 for CVE-2026-97045 and CVE-2026-78661, which fail the nancy scan.
- CI: the localstack integration tests pull `gsoci.azurecr.io/giantswarm/localstack:v2.2.0-gsdev2` instead of the quay.io copy, which no longer pulls since the quay.io org was removed.

## [0.29.1] - 2026-10-18

### Changed

- CI: no approval job holds a pull request's checks open. Integration tests run on every branch, and acceptance tests run in a pipeline triggered with the `run-acceptance-tests` parameter.

### Fixed

- The `helm.sh/chart` label is valid for long chart versions: the 63-character cut trims the whole trailing run of `-`, `.` and `_`.

## [0.29.0] - 2026-10-12

### Added

- Add `spec.nodePool.replicas` to `KarpenterMachinePool` and pass it to the Karpenter `NodePool`, so a node pool can be static with a fixed number of nodes. This needs the alpha `StaticCapacity` feature gate in Karpenter.
- Allow the `Balanced` consolidation policy in `KarpenterMachinePool`.

### Changed

- Update CAPA to v2.13.1, CAPI to v1.13.6, and controller-runtime to v0.23.3. The operator now reads `Cluster` and `MachinePool` through the CAPI `v1beta2` API, so the management cluster needs CAPI v1.11 or newer.
- Update the Karpenter Go modules to v1.14.1.

## [0.28.1] - 2026-09-30

### Fixed

- Deleting a `KarpenterMachinePool` removes its bootstrap user data `karpenter-machine-pool/<name>` from the cluster's S3 bucket once its instances are gone, so a later pool of the same name never boots from stale data.

## [0.28.0] - 2026-09-29

### Added

- Support `KarpenterMachinePool` on EKS clusters. On EKS the cluster is described by an `AWSManagedControlPlane` instead of an `AWSCluster`, there is no `spec.s3Bucket` and no kubeadm bootstrap secret, so Karpenter renders the `nodeadm` node userdata itself from `spec.ec2NodeClass.amiFamily` (defaulting to `AL2023`) rather than getting a hand-built Ignition stub pointing at S3.

## [0.27.4] - 2026-09-29

### Fixed

- Gracefully handle already-deleted DNS delegation
- Fix panic on error evaluation

## [0.27.3] - 2026-09-27

### Fixed

- Carry `spec.ec2NodeClass.instanceStorePolicy` of the `KarpenterMachinePool` to the `EC2NodeClass`, so Karpenter counts the instance store as the node's ephemeral storage.
- Write the wildcard CNAME record of a workload cluster zone only while its target has a DNS record, and delete it once the target is gone. A wildcard whose target has no record resolves to itself, so every name without a record of its own answered SERVFAIL, e.g. after the ingress controller was removed and no `network.giantswarm.io/wildcard-cname-target` was set.

## [0.27.2] - 2026-09-02

### Fixed

- Add kubelet `evictionHard` configuration to `EC2NodeClass` to fix Karpenter miscalculating available RAM
- Bump `go.opentelemetry.io/otel` and `google.golang.org/grpc` to address CVEs, ignore unfixable vulnerabilities temporarily

## [0.27.1] - 2026-06-09

### Fixed

- Previous releases didn't work. This syncs CI pipeline files to fix that.

## [0.27.0] - 2026-06-09

### Changed

- Use the Karpenter `NodePool` and `EC2NodeClass` CRDs instead of `unstructured.Unstructured` to avoid constant API Update requests.

## [0.26.2] - 2026-06-08

### Fixed

- KarpenterMachinePool finalizer removal is now gated on AWS-side state. The controller keeps the finalizer in place until `DescribeInstances` reports zero non-terminated EC2 instances matching both the pool's `karpenter.sh/nodepool` value and the parent cluster's `giantswarm.io/cluster` tag, instead of relying on the parent Cluster's deletionTimestamp being visible in the local informer cache. This fixes a race where, during `helm uninstall` of the cluster-aws chart, the Cluster's deletionTimestamp had not yet propagated when the KarpenterMachinePool delete reconcile ran, the controller skipped EC2 termination entirely, and the Karpenter-provisioned nodes were left running. The orphan ENIs then blocked CAPA from deleting the cluster's security groups and node subnets indefinitely.
- `GetNonTerminatedInstancesByTags` now paginates `DescribeInstances` (using `NewDescribeInstancesPaginator`) instead of reading only the first page, and guards against a nil `instance.State` from the AWS SDK before dereferencing it.
- Failures to delete the Karpenter `NodePool`/`EC2NodeClass` in the workload cluster are now propagated (instead of silently swallowed) when the parent Cluster is still alive, so transient workload-cluster API errors trigger a normal controller-runtime retry. The error is still tolerated when the parent Cluster is being deleted, where the workload cluster may legitimately be unreachable.

## [0.26.1] - 2026-03-16

### Fixed

- Skip IRSA DNS record check for AWS China regions (`cn-*`) when creating wildcard DNS records. China regions do not use IRSA, so waiting for the IRSA record would block wildcard creation indefinitely.

## [0.26.0] - 2026-03-11

### Added

- Support for custom DNS hosted zone via annotations:
  - `network.giantswarm.io/dns-hosted-zone-name`: Override the hosted zone name for the cluster. Default: `{cluster-name}.{base-domain}`.
  - `network.giantswarm.io/base-domain`: Override the parent DNS hosted zone for NS delegation records. Default: derived from `giantswarm.io/dns-hosted-zone-name` if set, otherwise the operator's `basedomain` flag.
  - `aws.giantswarm.io/dns-delegation-identity`: Specify the name of an `AWSClusterRoleIdentity` to use for DNS delegation to the parent zone. Default: the management cluster's `AWSClusterRoleIdentity`.
- Support configuring the wildcard CNAME target via the `network.giantswarm.io/wildcard-cname-target` cluster annotation, falling back to `ingress.<baseDomain>` when not set.

### Changed

- Skip creating the wildcard DNS record when the `IRSA` DNS record does not exist in the cluster's Route53 hosted zone (indicating IRSA is not yet ready).
- Add warning if static AWS credentials aren't used, falling back to the deprecated IRSA code path

### Removed

- Removed `PodSecurityPolicy`.
- Removed `global.podSecurityStandards.enforced` helm value.

## [0.25.3] - 2026-02-06

### Fixed

- Avoid generating an invalid OIDC provider in an EKS cluster crossplane-config when the control plane hostname is not yet available.

## [0.25.2] - 2026-01-22

### Fixed

- Fix KarpenterMachinePool controller counting NodeClaims from all NodePools instead of filtering by `karpenter.sh/nodepool` label. This caused all MachinePools to show the same replica count.

## [0.25.1] - 2026-01-21

### Changed

- Use `Chart.AppVersion` instead of `Chart.Version` when adding labels to kubernetes resources.
- Change team annotation in the `Chart.yaml` file.

## [0.25.0] - 2026-01-21

### Added

- Add Podmonitor for metrics scraping.
- Add kubelet `systemReserved` and `kubeReserved` configuration to `EC2NodeClass` to fix Karpenter miscalculating available node resources.

## [0.24.1] - 2026-01-12

### Fixed

- Fix environment variables for AWS access in case of using static Crossplane credentials.

## [0.24.0] - 2026-01-08

### Added

- Support using static credentials for Crossplane instead of relying on IRSA to authenticate to AWS. IRSA created a chicken-egg problem since we use Crossplane to create IRSA resources.

### Fixed

- After acceptance tests have finished, we don't want to fail when we get a "not found" error while cleaning up AWS resources. The matcher we use to match the error when deleting a prefix list had a typo and it was fixed.

## [0.23.1] - 2025-10-02

### Fixed

- Fix caching of Route 53 zones

## [0.23.0] - 2025-10-01

### Changed

- Migrate to AWS SDK for Go v2.
- Use OpenTelemetry for metrics.
- Disable `controller-runtime` cache for `ConfigMaps` to decrease memory usage.

## [0.22.0] - 2025-09-10

### Changed

- Change controllers sync period to 2 minutes.

## [0.21.0] - 2025-09-02

### Changed

- Create karpenter custom resources in workload clusters.

## [0.20.0] - 2025-06-23

### Changed

- Change `renovate` configuration to only get upgrades for CAPA compatible versions of k8s dependencies.
- Don't reconcile the `ShareReconciler` if only the status field has changed.

### Fixed

- Only remove `finalizer` after there are no more karpenter instances to terminate.

## [0.19.0] - 2025-06-17

### Added

- Add crossplane controller to create crossplane provider cluster config.

## [0.18.0] - 2025-06-16

### Added

- Add controller to create node pool bootstrap data on S3.

### Changed

- Dynamically calculate CAPI and CAPA versions from go cache, so that we use the right path when installing the CRDs during tests.
- Add tags to VPC created for acceptance tests.

### Fixed

- Resolve several linting errors.

## [0.17.0] - 2024-09-30

### Changed

- Enable ShareReconciler.

## [0.16.0] - 2024-08-21

### Changed

- Update CAPI/CAPA/controller-runtime Go modules

### Fixed

- Disable logger development mode to avoid panicking

## [0.15.0] - 2024-04-17

### Changed

- Update capa to v2.3.0.
- Use ResourceID instead of ID for CAPA Subnets.

## [0.14.6] - 2024-04-16

### Changed

- Add toleration for `node.cluster.x-k8s.io/uninitialized` taint.
- Add node affinity to prefer scheduling CAPI pods to control-plane nodes.

## [0.14.5] - 2024-02-07

### Fixed

- Fix finding NS record of the DNS zone. This only happens in rare cases.

## [0.14.4] - 2024-01-31

### Changed

- Avoid deletion reconciliation if finalizer is already gone

## [0.14.3] - 2024-01-30

### Changed

- Further avoidance for Route53 rate limiting

  - Cache `ListResourceRecordSets` responses for NS record of a zone
  - Only upsert DNS records if not recently done

## [0.14.2] - 2024-01-29

### Changed

- Cache hosted zone ID on creation
- List many hosted zones at once in one Route53 request and cache all returned zones. This further reduces the number of Route53 requests and therefore avoids rate limit (throttling) errors.

## [0.14.1] - 2024-01-26

### Fixed

- Cache `GetHostedZoneIdByName` responses to avoid Route53 rate limit. The hosted zone IDs are unlikely to change so quickly. If reconciliation of an object (e.g. `AWSCluster`) permanently gets retriggered outside of this operator's control, it could previously lead to triggering the [account-wide AWS Route53 rate limit of five requests per second](https://docs.aws.amazon.com/Route53/latest/DeveloperGuide/DNSLimitations.html#limits-api-requests).

## [0.14.0] - 2024-01-25

### Changed

- Do not reconcile bastion machines anymore. They were removed in [cluster-aws v0.53.0](https://github.com/giantswarm/cluster-aws/blob/master/CHANGELOG.md#0530---2023-12-13) in favor of Teleport. On such newer clusters without a bastion host, the controller would retry unnecessary Route53 calls every minute, leading to a rate limit – this is fixed by removing the whole logic.

## [0.13.0] - 2023-12-21

### Added

- Added `RouteReconciler`.
- Add `TransitGatewayAttachmentReconciler`.
- Add `PrefixListEntryReconciler`.
- Add `ShareReconciler`.
- Add acceptance tests.

### Changed

- Configure `gsoci.azurecr.io` as the default container image registry.

## [0.12.0] - 2023-11-02

### Changed

- Set user-agent to `giantswarm-capa-operator` when making requests to the k8s API.
- Most controllers will skip reconciliation events that only changed the `resourceVersion` field of the CR.

### Added

- Add tags from `AWSCluster.Spec.AdditionalTags` and `AWSManagedControlPlane.Spec.AdditionalTags` to  all created resources.
- Add `global.podSecurityStandards.enforced` value for PSS migration.
- Add managing prefix lists for management clusters and rename `ManagementClusterTransitGatewayReconciler` to `ManagementClusterNetworkReconciler`.

## [0.11.0] - 2023-10-04

### Changed

- Reconcile `AWSClusters` and `AWSManagedControlPlane` instead of `Cluster` CR when reconciling dns records.
- Only apply finalizer if it was not there.

## [0.10.1] - 2023-10-03

### Changed

- Fix Deletion of delegations DNS records from parent zone in case its in different AWS Account.

## [0.10.0] - 2023-09-21

### Added

- Added ManagementClusterTransitGateway reconciler. This reconciler is still disabled and is part of the merger of the aws-network-topology-operator.

### Changed

- Update `golang.org/x/net` package.
- Use a management cluster IAM Role to create a delegation records for the DNS.

## [0.9.0] - 2023-08-01

### Added

- Add support for EKS to `dnsController`.

### Changed

- Migrate `dnsController` to reconcile `Cluster` CR as preparation for reconciliation of EKS clusters.
- Custom errors no longer inherit from builtin `error` to make linter happy.

### Fixed

- Delete all dns records from hosted zone when deleting a cluster.

## [0.8.0] - 2023-07-06

### Changed

- Make the dns controller requeue if there is a bastion machine but has no IP yet, because we want to create a dns record for the bastion as soon as possible.

## [0.7.1] - 2023-07-05

### Changed

- Fully migrate to `abs`.

## [0.7.0] - 2023-07-05

### Added

- Add necessary values for PSS policy warnings.
- Add new reconciler that creates hosted zones dns records for reconciled clusters.
- Add `readOnlyRootFilesystem` to container `securityContext` in Helm chart.

### Changed

- Don't fail at start up if DNS server settings for resolver rules reconciler are missing.
- Use `abs` to generate chart version metadata.
- Fix `securityContext` indentation in `Deployment` template.

## [0.6.0] - 2023-05-05

### Fixed

- Use resource share status as filter when deleting RAM resource shares.
- Change reconcilation logic to process existing RAM resource shares.

## [0.5.0] - 2023-04-19

### Changed

- Change default registry in Helm chart from quay.io to docker.io.

## [0.4.1] - 2023-03-20

### Added

- Add the use of runtime/default seccomp profile. Allow required volume types in PSP.

## [0.4.0] - 2023-03-15

### Added

- Add condition to `AWSCluster` signaling that resolver rules in AWS account have been associated with workload cluster VPC.
- Add new reconciler that unpauses the `AWSCluster` CR when VPC, Subnets and Resolver Rules conditions are marked as ready.

## [0.3.0] - 2023-02-22

### Changed

- Update `golang.org/x/net` to v0.7.0.

## [0.2.1] - 2023-02-08

### Fix

- Revert seccomp profile.

## [0.2.0] - 2023-02-08

### Added

- Associate existing Resolver Rules with workload cluster VPC.
- Add the use of runtime/default seccomp profile.
- Improve logging.

### Fixed

- Don't create RAM resource share if it's already created.
- When creating the Resolver endpoints, only create it for the subnets with a specific tag on them.

## [0.1.1] - 2023-01-24

### Fixed

- Don't try to find resolver rules associations filtering by association name, but only use resolver rule id and vpc id.

## [0.1.0] - 2023-01-24

### Added

- Initial implementation.

## [0.0.1] - 2022-12-20

- changed: `app.giantswarm.io` label group was changed to `application.giantswarm.io`

[Unreleased]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.31.1...HEAD
[0.31.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.31.0...v0.31.1
[0.31.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.30.1...v0.31.0
[0.30.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.30.0...v0.30.1
[0.30.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.29.1...v0.30.0
[0.29.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.29.0...v0.29.1
[0.29.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.28.1...v0.29.0
[0.28.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.28.0...v0.28.1
[0.28.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.27.4...v0.28.0
[0.27.4]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.27.3...v0.27.4
[0.27.3]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.27.2...v0.27.3
[0.27.2]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.27.1...v0.27.2
[0.27.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.27.0...v0.27.1
[0.27.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.26.2...v0.27.0
[0.26.2]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.26.1...v0.26.2
[0.26.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.26.0...v0.26.1
[0.26.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.25.3...v0.26.0
[0.25.3]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.25.2...v0.25.3
[0.25.2]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.25.1...v0.25.2
[0.25.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.25.0...v0.25.1
[0.25.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.24.1...v0.25.0
[0.24.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.24.0...v0.24.1
[0.24.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.23.1...v0.24.0
[0.23.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.23.0...v0.23.1
[0.23.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.22.0...v0.23.0
[0.22.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.21.0...v0.22.0
[0.21.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.20.0...v0.21.0
[0.20.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.19.0...v0.20.0
[0.19.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.18.0...v0.19.0
[0.18.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.17.0...v0.18.0
[0.17.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.6...v0.15.0
[0.14.6]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.5...v0.14.6
[0.14.5]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.4...v0.14.5
[0.14.4]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.3...v0.14.4
[0.14.3]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.2...v0.14.3
[0.14.2]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.1...v0.14.2
[0.14.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.14.0...v0.14.1
[0.14.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.10.1...v0.11.0
[0.10.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/giantswarm/aws-resolver-rules-operator/compare/v0.0.1...v0.1.0
[0.0.1]: https://github.com/giantswarm/aws-resolver-rules-operator/releases/tag/v0.0.1
