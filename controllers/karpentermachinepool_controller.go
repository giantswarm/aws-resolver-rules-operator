package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"time"

	karpawsv1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/blang/semver/v4"
	"github.com/giantswarm/k8smetadata/pkg/label"
	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	capa "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	eks "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/eks/api/v1beta2"
	capalogger "sigs.k8s.io/cluster-api-provider-aws/v2/pkg/logger"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/remote"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch" //nolint:staticcheck
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/aws-resolver-rules-operator/api/v1alpha1"
	"github.com/aws-resolver-rules-operator/pkg/conditions"
	"github.com/aws-resolver-rules-operator/pkg/resolver"
	"github.com/aws-resolver-rules-operator/pkg/versionskew"
)

const (
	// BootstrapDataHashAnnotation stores the SHA256 hash of the bootstrap data
	// to detect when userdata changes and needs to be re-uploaded to S3
	BootstrapDataHashAnnotation = "giantswarm.io/userdata-hash"

	// EC2NodeClassAPIGroup is the API group for Karpenter EC2NodeClass resources
	EC2NodeClassAPIGroup = "karpenter.k8s.aws"

	// KarpenterFinalizer ensures proper cleanup of Karpenter resources and EC2 instances
	// before allowing the KarpenterMachinePool to be deleted
	KarpenterFinalizer = "capa-operator.finalizers.giantswarm.io/karpenter-controller"

	// S3ObjectPrefix is the S3 path prefix where bootstrap data is stored
	// Format: s3://<bucket>/<prefix>/<machine-pool-name>
	S3ObjectPrefix = "karpenter-machine-pool"
)

// The first CAPA release whose `KarpenterMachinePool` kubelet configuration is passed to the
// EC2NodeClass as it is. Any change to it makes Karpenter replace all nodes, so older releases keep
// the hardcoded one and only switch with an upgrade that replaces the nodes anyway.
var kubeletPassThroughMinimumCAPARelease = semver.MustParse("37.0.0")

type KarpenterMachinePoolReconciler struct {
	awsClients resolver.AWSClients
	client     client.Client
	// clusterClientGetter is used to create a kubernetes client targeting the workload cluster
	clusterClientGetter remote.ClusterClientGetter
}

func NewKarpenterMachinepoolReconciler(client client.Client, clusterClientGetter remote.ClusterClientGetter, awsClients resolver.AWSClients) *KarpenterMachinePoolReconciler {
	return &KarpenterMachinePoolReconciler{awsClients: awsClients, client: client, clusterClientGetter: clusterClientGetter}
}

// Reconcile reconciles KarpenterMachinePool CRs, which represent cluster node pools that will be managed by karpenter.
// KarpenterMachinePoolReconciler reconciles KarpenterMachinePool objects by:
// 1. Creating Karpenter NodePool and EC2NodeClass resources in workload clusters
// 2. Managing bootstrap data upload to S3 for node initialization
// 3. Enforcing Kubernetes version skew policies
// 4. Cleaning up EC2 instances when clusters are deleted
func (r *KarpenterMachinePoolReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling")
	defer logger.Info("Done reconciling")

	karpenterMachinePool := &v1alpha1.KarpenterMachinePool{}
	if err := r.client.Get(ctx, req.NamespacedName, karpenterMachinePool); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	patchHelper, err := patch.NewHelper(karpenterMachinePool, r.client)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to init patch helper: %w", err)
	}
	defer func() {
		if err := patchHelper.Patch(ctx, karpenterMachinePool, patch.WithOwnedConditions{
			Conditions: []clusterv1beta1.ConditionType{
				conditions.ReadyCondition,
				conditions.NodePoolCreatedCondition,
				conditions.EC2NodeClassCreatedCondition,
				conditions.BootstrapDataReadyCondition,
				conditions.VersionSkewPolicySatisfiedCondition,
			},
		}, patch.WithForceOverwriteConditions{}); err != nil {
			logger.Error(err, "failed to patch KarpenterMachinePool")
		}
	}()

	// resetPatchHelper makes the deferred patch start from the current state of the object. It is
	// called after the finalizers have been patched on their own, and drops any other change made to
	// the object before that.
	resetPatchHelper := func() error {
		helper, err := patch.NewHelper(karpenterMachinePool, r.client)
		if err != nil {
			return fmt.Errorf("failed to init patch helper: %w", err)
		}
		patchHelper = helper
		return nil
	}

	machinePool, err := capiutil.GetOwnerMachinePool(ctx, r.client, karpenterMachinePool.ObjectMeta)
	if err != nil {
		conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get MachinePool owning the KarpenterMachinePool: %v", err))
		karpenterMachinePool.Status.Ready = false
		return reconcile.Result{}, fmt.Errorf("failed to get MachinePool owning the KarpenterMachinePool: %w", err)
	}
	if machinePool == nil {
		// We return early, we need to wait until the MachinePool Controller sets the OwnerRef on the KarpenterMachinePool.
		// We don't need to requeue though, because setting the OwnerRef on the KarpenterMachinePool will trigger a new reconciliation.
		logger.Info("MachinePool Controller has not yet set OwnerRef on the KarpenterMachinePool, returning early")
		return reconcile.Result{}, nil
	}
	logger = logger.WithValues("machinePool", machinePool.Name)

	cluster, err := capiutil.GetClusterFromMetadata(ctx, r.client, machinePool.ObjectMeta)
	if err != nil {
		conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get Cluster owning the MachinePool: %v", err))
		karpenterMachinePool.Status.Ready = false
		return reconcile.Result{}, fmt.Errorf("failed to get Cluster owning the MachinePool that owns the KarpenterMachinePool: %w", err)
	}

	logger = logger.WithValues("cluster", cluster.GetName())

	if annotations.IsPaused(cluster, karpenterMachinePool) {
		logger.Info("Reconciliation is paused for this object")
		return ctrl.Result{}, nil
	}

	// EKS clusters are described by an AWSManagedControlPlane instead of an AWSCluster. Their
	// AL2023 pools have no bootstrap config, because Karpenter renders the nodeadm userdata itself.
	// Pools with a bootstrap config (EKSConfig with Ignition for Flatcar) take the same path as on
	// CAPA clusters: the bootstrap data is uploaded to the cluster's S3 bucket and the node gets
	// an Ignition stub that points to it.
	var additionalTags capa.Tags
	var amiFamily, userData *string
	var identityRefName, region, s3BucketName string

	isEKS := IsEKS(*cluster)
	usesBootstrapData := !isEKS || machinePool.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined()
	if isEKS {
		awsManagedControlPlane := &eks.AWSManagedControlPlane{}
		if err := r.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Spec.ControlPlaneRef.Name}, awsManagedControlPlane); err != nil {
			conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get AWSManagedControlPlane: %v", err))
			karpenterMachinePool.Status.Ready = false
			return reconcile.Result{}, fmt.Errorf("failed to get AWSManagedControlPlane referenced in Cluster.spec.controlPlaneRef: %w", err)
		}

		if annotations.IsPaused(cluster, awsManagedControlPlane) {
			logger.Info("Reconciliation is paused for this object")
			return ctrl.Result{}, nil
		}

		additionalTags = awsManagedControlPlane.Spec.AdditionalTags
		identityRefName = awsManagedControlPlane.Spec.IdentityRef.Name
		region = awsManagedControlPlane.Spec.Region

		if usesBootstrapData {
			bucketName, err := r.getManagedControlPlaneS3BucketName(ctx, cluster)
			if err != nil {
				conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get the S3 bucket of the AWSManagedControlPlane: %v", err))
				karpenterMachinePool.Status.Ready = false
				return reconcile.Result{}, err
			}
			if bucketName == "" {
				conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, "S3 bucket is required but not configured in AWSManagedControlPlane.spec.s3Bucket")
				karpenterMachinePool.Status.Ready = false
				return reconcile.Result{}, errors.New("a MachinePool with a bootstrap config needs a cluster wide object storage configured at `AWSManagedControlPlane.spec.s3Bucket`")
			}
			s3BucketName = bucketName
		} else {
			// Karpenter renders the nodeadm userdata itself from the AMI family, so the EC2NodeClass
			// carries none of ours.
			amiFamily = karpenterMachinePool.Spec.EC2NodeClass.AMIFamily
			if amiFamily == nil {
				amiFamily = &karpawsv1.AMIFamilyAL2023
			}
		}
	} else {
		awsCluster := &capa.AWSCluster{}
		if err := r.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Spec.InfrastructureRef.Name}, awsCluster); err != nil {
			conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get AWSCluster: %v", err))
			karpenterMachinePool.Status.Ready = false
			return reconcile.Result{}, fmt.Errorf("failed to get AWSCluster referenced in Cluster.spec.infrastructureRef: %w", err)
		}

		if annotations.IsPaused(cluster, awsCluster) {
			logger.Info("Reconciliation is paused for this object")
			return ctrl.Result{}, nil
		}

		// S3 bucket is required for storing bootstrap data that Karpenter nodes will fetch
		if awsCluster.Spec.S3Bucket == nil {
			conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, "S3 bucket is required but not configured in AWSCluster.spec.s3Bucket")
			karpenterMachinePool.Status.Ready = false
			return reconcile.Result{}, errors.New("a cluster wide object storage configured at `AWSCluster.spec.s3Bucket` is required")
		}

		additionalTags = awsCluster.Spec.AdditionalTags
		identityRefName = awsCluster.Spec.IdentityRef.Name
		region = awsCluster.Spec.Region
		s3BucketName = awsCluster.Spec.S3Bucket.Name
	}

	if usesBootstrapData {
		// Bootstrap data must be available before we can proceed with creating Karpenter resources
		if ptr.Deref(machinePool.Spec.Template.Spec.Bootstrap.DataSecretName, "") == "" {
			conditions.MarkBootstrapDataNotReady(karpenterMachinePool, conditions.BootstrapDataSecretMissingReferenceReason, "Bootstrap data secret reference is not yet available in MachinePool")
			conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, "Bootstrap data secret reference is not yet available in MachinePool")
			karpenterMachinePool.Status.Ready = false
			logger.Info("Bootstrap data secret reference is not yet available")
			return reconcile.Result{RequeueAfter: time.Duration(10) * time.Second}, nil
		}

		logger = logger.WithValues("dataSecretName", *machinePool.Spec.Template.Spec.Bootstrap.DataSecretName)

		// The node is handed a hand-built Ignition stub pointing at the bootstrap data in S3, which
		// only a Custom AMI family can consume.
		ignitionUserData := r.generateUserData(s3BucketName, karpenterMachinePool.Name)
		userData = &ignitionUserData
		amiFamily = &karpawsv1.AMIFamilyCustom
	}

	// Get AWS credentials for S3 and EC2 operations
	roleIdentity := &capa.AWSClusterRoleIdentity{}
	if err = r.client.Get(ctx, client.ObjectKey{Name: identityRefName}, roleIdentity); err != nil {
		conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to get AWSClusterRoleIdentity: %v", err))
		karpenterMachinePool.Status.Ready = false
		return reconcile.Result{}, fmt.Errorf("failed to get AWSClusterRoleIdentity referenced in AWSCluster: %w", err)
	}

	// Handle deletion: cleanup EC2 instances and Karpenter resources
	if !karpenterMachinePool.GetDeletionTimestamp().IsZero() {
		return r.reconcileDelete(ctx, logger, cluster, karpenterMachinePool, roleIdentity, region, s3BucketName, resetPatchHelper)
	}

	// Validate version skew: ensure worker nodes don't use newer Kubernetes versions than control plane
	allowed, controlPlaneCurrentVersion, nodePoolDesiredVersion, err := r.IsVersionSkewAllowed(ctx, cluster, machinePool)
	if err != nil {
		return reconcile.Result{}, err
	}

	if !allowed {
		message := fmt.Sprintf("Version skew policy violation: control plane version %s is older than node pool version %s", controlPlaneCurrentVersion, nodePoolDesiredVersion)
		logger.Info("Blocking Karpenter custom resources update due to version skew policy",
			"controlPlaneCurrentVersion", controlPlaneCurrentVersion,
			"nodePoolDesiredVersion", nodePoolDesiredVersion,
			"reason", message)

		// Mark version skew as invalid and resources as not ready
		conditions.MarkVersionSkewInvalid(karpenterMachinePool, conditions.VersionSkewBlockedReason, message)
		conditions.MarkEC2NodeClassNotCreated(karpenterMachinePool, conditions.VersionSkewBlockedReason, message)
		conditions.MarkNodePoolNotCreated(karpenterMachinePool, conditions.VersionSkewBlockedReason, message)

		return reconcile.Result{RequeueAfter: time.Duration(1) * time.Minute}, nil
	}

	// Add finalizer to ensure proper cleanup sequence. This happens before any other change to the
	// object in this reconciliation, because the patch overwrites the object with the API response.
	if !controllerutil.ContainsFinalizer(karpenterMachinePool, KarpenterFinalizer) {
		if err := r.patchFinalizer(ctx, karpenterMachinePool, controllerutil.AddFinalizer, resetPatchHelper); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to add finalizer to KarpenterMachinePool: %w", err)
		}
	}

	// Mark version skew as valid
	conditions.MarkVersionSkewPolicySatisfied(karpenterMachinePool)

	kubelet := toKarpenterKubelet(karpenterMachinePool.Spec.EC2NodeClass.Kubelet)
	if !isEKS && !isKubeletPassThroughRelease(logger, karpenterMachinePool) {
		kubelet = legacyEC2NodeClassKubelet()
	}

	// Create or update Karpenter custom resources in the workload cluster.
	if err := r.createOrUpdateKarpenterResources(ctx, logger, cluster, karpenterMachinePool, machinePool, additionalTags, amiFamily, userData, kubelet); err != nil {
		logger.Error(err, "failed to create or update Karpenter custom resources in the workload cluster")
		conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to create or update Karpenter resources: %v", err))
		karpenterMachinePool.Status.Ready = false
		return reconcile.Result{}, err
	}

	// Reconcile bootstrap data - fetch secret and upload to S3 if changed. EKS AL2023 nodes bootstrap
	// through nodeadm with userdata rendered by Karpenter, so there is nothing to upload for them.
	if usesBootstrapData {
		if err := r.reconcileMachinePoolBootstrapUserData(ctx, logger, karpenterMachinePool, *machinePool.Spec.Template.Spec.Bootstrap.DataSecretName, roleIdentity, region, s3BucketName); err != nil {
			conditions.MarkBootstrapDataNotReady(karpenterMachinePool, conditions.BootstrapDataUploadFailedReason, fmt.Sprintf("Failed to reconcile bootstrap data: %v", err))
			conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to reconcile bootstrap data: %v", err))
			karpenterMachinePool.Status.Ready = false
			return reconcile.Result{}, err
		}
	}
	conditions.MarkBootstrapDataReady(karpenterMachinePool)

	// Update status with current node information from the workload cluster
	if err := r.saveKarpenterInstancesToStatus(ctx, logger, cluster, karpenterMachinePool, machinePool); err != nil {
		logger.Error(err, "failed to save Karpenter instances to status")
		conditions.MarkKarpenterMachinePoolNotReady(karpenterMachinePool, conditions.NotReadyReason, fmt.Sprintf("Failed to save Karpenter instances to status: %v", err))
		karpenterMachinePool.Status.Ready = false
		return reconcile.Result{}, err
	}

	// Mark the KarpenterMachinePool as ready when all conditions are satisfied
	conditions.MarkKarpenterMachinePoolReady(karpenterMachinePool)
	karpenterMachinePool.Status.Ready = true

	return reconcile.Result{}, nil
}

// saveKarpenterInstancesToStatus updates the KarpenterMachinePool and parent MachinePool with current node information
// from the workload cluster, including replica counts and provider ID lists.
func (r *KarpenterMachinePoolReconciler) saveKarpenterInstancesToStatus(ctx context.Context, logger logr.Logger, cluster *clusterv1.Cluster, karpenterMachinePool *v1alpha1.KarpenterMachinePool, machinePool *clusterv1.MachinePool) error {
	providerIDList, numberOfNodeClaims, err := r.computeProviderIDListFromNodeClaimsInWorkloadCluster(ctx, logger, cluster, karpenterMachinePool.Name)
	if err != nil {
		return err
	}

	logger.Info("Updating MachinePool.spec.replicas, KarpenterMachinePool.spec.ProviderIDList and KarpenterMachinePool.status.Replicas", "numberOfNodeClaims", numberOfNodeClaims, "providerIDList", providerIDList)

	karpenterMachinePool.Status.Replicas = numberOfNodeClaims
	karpenterMachinePool.Spec.ProviderIDList = providerIDList

	// Update the parent MachinePool replica count to match actual node claims
	if machinePool.Spec.Replicas == nil || *machinePool.Spec.Replicas != numberOfNodeClaims {
		machinePoolCopy := machinePool.DeepCopy()
		machinePool.Spec.Replicas = &numberOfNodeClaims
		if err := r.client.Patch(ctx, machinePool, client.MergeFrom(machinePoolCopy), client.FieldOwner("karpenter-machinepool-controller")); err != nil {
			logger.Error(err, "failed to patch MachinePool.spec.replicas")
			return err
		}
	}

	return nil
}

// reconcileMachinePoolBootstrapUserData handles the bootstrap user data reconciliation process.
// It fetches the bootstrap secret, checks if the data has changed, and uploads it to S3 if needed.
// It also updates the hash annotation to track the current bootstrap data version.
func (r *KarpenterMachinePoolReconciler) reconcileMachinePoolBootstrapUserData(ctx context.Context, logger logr.Logger, karpenterMachinePool *v1alpha1.KarpenterMachinePool, dataSecretName string, roleIdentity *capa.AWSClusterRoleIdentity, region, s3BucketName string) error {
	// Get the bootstrap secret containing userdata for node initialization
	bootstrapSecret := &v1.Secret{}
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: karpenterMachinePool.Namespace, Name: dataSecretName}, bootstrapSecret); err != nil {
		if k8serrors.IsNotFound(err) {
			conditions.MarkBootstrapDataNotReady(karpenterMachinePool, conditions.BootstrapDataSecretNotFoundReason, fmt.Sprintf("Bootstrap secret %s not found", dataSecretName))
		} else {
			conditions.MarkBootstrapDataNotReady(karpenterMachinePool, conditions.BootstrapDataUploadFailedReason, fmt.Sprintf("Failed to get bootstrap secret %s: %v", dataSecretName, err))
		}
		return fmt.Errorf("failed to get bootstrap secret in MachinePool.spec.template.spec.bootstrap.dataSecretName: %w", err)
	}

	bootstrapSecretValue, ok := bootstrapSecret.Data["value"]
	if !ok {
		conditions.MarkBootstrapDataNotReady(karpenterMachinePool, conditions.BootstrapDataSecretInvalidReason, "Bootstrap secret value key is missing")
		return errors.New("error retrieving bootstrap data: secret value key is missing")
	}

	// Check if bootstrap data has changed and needs to be re-uploaded to S3
	bootstrapUserDataHash := fmt.Sprintf("%x", sha256.Sum256(bootstrapSecretValue))
	previousHash, annotationHashExists := karpenterMachinePool.Annotations[BootstrapDataHashAnnotation]
	if !annotationHashExists || previousHash != bootstrapUserDataHash {
		s3Client, err := r.awsClients.NewS3Client(region, roleIdentity.Spec.RoleArn)
		if err != nil {
			return err
		}

		key := path.Join(S3ObjectPrefix, karpenterMachinePool.Name)

		logger.Info("Writing userdata to S3", "bucket", s3BucketName, "key", key)
		if err = s3Client.Put(ctx, s3BucketName, key, bootstrapSecretValue); err != nil {
			return err
		}

		// Update the hash annotation to track the current bootstrap data version
		if karpenterMachinePool.Annotations == nil {
			karpenterMachinePool.Annotations = make(map[string]string)
		}
		karpenterMachinePool.Annotations[BootstrapDataHashAnnotation] = bootstrapUserDataHash
	}

	return nil
}

// reconcileDelete drives the deletion of a KarpenterMachinePool, ensuring that no
// Karpenter-provisioned EC2 instance is orphaned before the finalizer is removed.
//
// Finalizer removal is gated on AWS-side state: while any non-terminated EC2 instance
// tagged `karpenter.sh/nodepool=<KMP-name>` exists, the finalizer stays in place. This
// avoids a previously observed leak in which the parent Cluster's deletionTimestamp
// had not yet propagated to the controller's informer cache by the time the KMP delete
// reconcile ran. In that race the controller used to skip both EC2 termination and the
// finalizer-protecting wait, and the instances were left running after the cluster was
// torn down (CAPA then looped forever on DependencyViolation deleting SGs/subnets).
//
// While the parent Cluster is still alive the in-WC Karpenter is the rightful drainer
// (PDBs, graceful eviction); the controller deletes its NodePool/EC2NodeClass to signal
// disruption and polls until Karpenter has terminated the instances. Once the parent
// Cluster is being deleted the in-WC Karpenter is going away with it, so the controller
// terminates the remaining instances directly.
//
// Once no instance is left, the pool's bootstrap user data is removed from the cluster's S3
// bucket (none exists on EKS, where s3BucketName is empty), so a later pool of the same name
// never boots from it.
func (r *KarpenterMachinePoolReconciler) reconcileDelete(ctx context.Context, logger logr.Logger, cluster *clusterv1.Cluster, karpenterMachinePool *v1alpha1.KarpenterMachinePool, roleIdentity *capa.AWSClusterRoleIdentity, region, s3BucketName string, resetPatchHelper func() error) (reconcile.Result, error) {
	ec2Client, err := r.awsClients.NewEC2Client(region, roleIdentity.Spec.RoleArn)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create EC2 client: %w", err)
	}

	// Delete the Karpenter NodePool/EC2NodeClass in the workload cluster so the in-WC
	// Karpenter starts disrupting NodeClaims for this pool. While the parent Cluster
	// is alive the workload-cluster API is expected to be reachable, so a failure here
	// is treated as a real error and propagated; controller-runtime will requeue with
	// backoff. Once the parent Cluster is being deleted the workload cluster may
	// already be torn down (kubeconfig secret gone, control plane removed), so we
	// tolerate the failure and proceed to clean up EC2 directly.
	if err := r.deleteKarpenterResources(ctx, logger, cluster, karpenterMachinePool); err != nil {
		if cluster.GetDeletionTimestamp().IsZero() {
			return reconcile.Result{}, fmt.Errorf("failed to delete Karpenter resources in workload cluster: %w", err)
		}
		logger.Error(err, "failed to delete Karpenter resources in workload cluster; cluster is being deleted, continuing with EC2-side cleanup")
	}

	// Authoritative AWS-side check that gates finalizer removal.
	instanceIDs, err := ec2Client.GetNonTerminatedInstancesByTags(ctx, logger, map[string]string{
		"karpenter.sh/nodepool": karpenterMachinePool.Name,
		"giantswarm.io/cluster": cluster.Name,
	})
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to list EC2 instances: %w", err)
	}

	if len(instanceIDs) > 0 {
		if !cluster.GetDeletionTimestamp().IsZero() {
			logger.Info("Cluster is being deleted; terminating remaining EC2 instances", "count", len(instanceIDs), "instances", instanceIDs)
			if err := ec2Client.TerminateInstances(ctx, logger, instanceIDs); err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to terminate EC2 instances: %w", err)
			}
		} else {
			logger.Info("Cluster is still alive; waiting for Karpenter to terminate EC2 instances", "count", len(instanceIDs), "instances", instanceIDs)
		}
		return reconcile.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if s3BucketName != "" {
		s3Client, err := r.awsClients.NewS3Client(region, roleIdentity.Spec.RoleArn)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create S3 client: %w", err)
		}

		key := path.Join(S3ObjectPrefix, karpenterMachinePool.Name)
		logger.Info("Deleting userdata from S3", "bucket", s3BucketName, "key", key)
		if err := s3Client.Delete(ctx, s3BucketName, key); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to delete userdata from S3: %w", err)
		}
	}

	logger.Info("Removing finalizer", "finalizer", KarpenterFinalizer)
	if err := r.patchFinalizer(ctx, karpenterMachinePool, controllerutil.RemoveFinalizer, resetPatchHelper); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to remove finalizer from KarpenterMachinePool: %w", err)
	}

	return reconcile.Result{}, nil
}

// patchFinalizer adds or removes KarpenterFinalizer (mutate is controllerutil.AddFinalizer or
// controllerutil.RemoveFinalizer) with its own merge patch that carries the object's
// resourceVersion. A merge patch replaces the whole finalizers list, and capa-iam-operator also
// puts a finalizer on this object, so without the resourceVersion a patch built from an outdated
// object could add back or drop the other controller's finalizer. With it, the API server rejects
// the patch with a 409 Conflict and the reconciliation is retried with the current object.
//
// On success the object is updated from the API response and resetPatchHelper is called, so the
// deferred patch starts from the patched object and does not write the finalizers again. Both
// drop any other change made to the object before, so call this before changing anything else.
// On failure its finalizers are left as they were, so the deferred patch does not write them
// without the lock.
func (r *KarpenterMachinePoolReconciler) patchFinalizer(ctx context.Context, karpenterMachinePool *v1alpha1.KarpenterMachinePool, mutate func(client.Object, string) bool, resetPatchHelper func() error) error {
	original := karpenterMachinePool.DeepCopy()
	if !mutate(karpenterMachinePool, KarpenterFinalizer) {
		return nil
	}

	if err := r.client.Patch(ctx, karpenterMachinePool, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		karpenterMachinePool.SetFinalizers(original.GetFinalizers())
		return err
	}

	return resetPatchHelper()
}

// getWorkloadClusterNodeClaims retrieves NodeClaim resources from the workload cluster
// that belong to the specified NodePool.
// NodeClaims represent actual compute resources provisioned by Karpenter.
func (r *KarpenterMachinePoolReconciler) getWorkloadClusterNodeClaims(ctx context.Context, cluster *clusterv1.Cluster, nodePoolName string) (*unstructured.UnstructuredList, error) {
	nodeClaimList := &unstructured.UnstructuredList{}
	workloadClusterClient, err := r.clusterClientGetter(ctx, "", r.client, client.ObjectKeyFromObject(cluster))
	if err != nil {
		return nodeClaimList, err
	}

	nodeClaimGVR := schema.GroupVersionResource{
		Group:    "karpenter.sh",
		Version:  "v1",
		Resource: "nodeclaims",
	}
	nodeClaimList.SetGroupVersionKind(nodeClaimGVR.GroupVersion().WithKind("NodeClaimList"))

	err = workloadClusterClient.List(ctx, nodeClaimList, client.MatchingLabels{"karpenter.sh/nodepool": nodePoolName})
	return nodeClaimList, err
}

// computeProviderIDListFromNodeClaimsInWorkloadCluster extracts provider IDs from NodeClaims
// belonging to the specified NodePool and returns both the list of provider IDs and the total count.
// Provider IDs are AWS-specific identifiers like "aws:///us-west-2a/i-1234567890abcdef0"
func (r *KarpenterMachinePoolReconciler) computeProviderIDListFromNodeClaimsInWorkloadCluster(ctx context.Context, logger logr.Logger, cluster *clusterv1.Cluster, nodePoolName string) ([]string, int32, error) {
	var providerIDList []string

	nodeClaimList, err := r.getWorkloadClusterNodeClaims(ctx, cluster, nodePoolName)
	if err != nil {
		return providerIDList, 0, err
	}

	for _, nc := range nodeClaimList.Items {
		providerID, found, err := unstructured.NestedString(nc.Object, "status", "providerID")
		if err != nil {
			logger.Error(err, "error retrieving nodeClaim.status.providerID", "nodeClaim", nc.GetName())
			continue
		}

		if found && providerID != "" {
			providerIDList = append(providerIDList, providerID)
		}
	}

	// #nosec G115 -- len(nodeClaimList.Items) is guaranteed to be small in this context.
	return providerIDList, int32(len(nodeClaimList.Items)), nil
}

// getControlPlaneVersion retrieves the current Kubernetes version from the control plane.
// This is used for version skew validation to ensure workers don't run newer versions
// than the control plane, as defined in the version skew policy https://kubernetes.io/releases/version-skew-policy/.
func (r *KarpenterMachinePoolReconciler) getControlPlaneVersion(ctx context.Context, cluster *clusterv1.Cluster) (string, error) {
	if !cluster.Spec.ControlPlaneRef.IsDefined() {
		return "", fmt.Errorf("cluster has no control plane reference")
	}

	// The v1beta2 reference has no API version, so use the version that the API server prefers
	mapping, err := r.client.RESTMapper().RESTMapping(cluster.Spec.ControlPlaneRef.GroupKind())
	if err != nil {
		return "", fmt.Errorf("failed to resolve API version of control plane %s: %w", cluster.Spec.ControlPlaneRef.Kind, err)
	}
	controlPlane := &unstructured.Unstructured{}
	controlPlane.SetGroupVersionKind(mapping.GroupVersionKind)
	controlPlane.SetName(cluster.Spec.ControlPlaneRef.Name)
	controlPlane.SetNamespace(cluster.Namespace)

	if err := r.client.Get(ctx, client.ObjectKey{Name: cluster.Spec.ControlPlaneRef.Name, Namespace: cluster.Namespace}, controlPlane); err != nil {
		return "", fmt.Errorf("failed to get control plane %s: %w", cluster.Spec.ControlPlaneRef.Kind, err)
	}

	version, found, err := unstructured.NestedString(controlPlane.Object, "status", "version")
	if err != nil {
		return "", fmt.Errorf("failed to get current k8s version from control plane: %w", err)
	}
	if !found {
		return "", fmt.Errorf("version not found in control plane spec")
	}

	return version, nil
}

// createOrUpdateKarpenterResources creates or updates the Karpenter NodePool and EC2NodeClass custom resources in the workload cluster.
func (r *KarpenterMachinePoolReconciler) createOrUpdateKarpenterResources(ctx context.Context, logger logr.Logger, cluster *clusterv1.Cluster, karpenterMachinePool *v1alpha1.KarpenterMachinePool, machinePool *clusterv1.MachinePool, additionalTags capa.Tags, amiFamily, userData *string, kubelet *karpawsv1.KubeletConfiguration) error {
	workloadClusterClient, err := r.clusterClientGetter(ctx, "", r.client, client.ObjectKeyFromObject(cluster))
	if err != nil {
		return fmt.Errorf("failed to get workload cluster client: %w", err)
	}

	// Create or update EC2NodeClass
	if err := r.createOrUpdateEC2NodeClass(ctx, logger, workloadClusterClient, karpenterMachinePool, additionalTags, amiFamily, userData, kubelet); err != nil {
		conditions.MarkEC2NodeClassNotCreated(karpenterMachinePool, conditions.EC2NodeClassCreationFailedReason, fmt.Sprintf("%v", err))
		return fmt.Errorf("failed to create or update EC2NodeClass: %w", err)
	}
	conditions.MarkEC2NodeClassCreated(karpenterMachinePool)

	// Create or update NodePool
	if err := r.createOrUpdateNodePool(ctx, logger, workloadClusterClient, cluster, karpenterMachinePool); err != nil {
		conditions.MarkNodePoolNotCreated(karpenterMachinePool, conditions.NodePoolCreationFailedReason, fmt.Sprintf("%v", err))
		return fmt.Errorf("failed to create or update NodePool: %w", err)
	}
	conditions.MarkNodePoolCreated(karpenterMachinePool)

	return nil
}

// createOrUpdateEC2NodeClass creates or updates the EC2NodeClass resource in the workload cluster
// EC2NodeClass defines the EC2-specific configuration for nodes that Karpenter will provision,
// including AMI selection, instance profiles, security groups, and user data.
func (r *KarpenterMachinePoolReconciler) createOrUpdateEC2NodeClass(ctx context.Context, logger logr.Logger, workloadClusterClient client.Client, karpenterMachinePool *v1alpha1.KarpenterMachinePool, additionalTags capa.Tags, amiFamily, userData *string, kubelet *karpawsv1.KubeletConfiguration) error {
	ec2NodeClass := &karpawsv1.EC2NodeClass{}
	ec2NodeClass.SetName(karpenterMachinePool.Name)
	ec2NodeClass.SetNamespace("")
	ec2NodeClass.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "aws-resolver-rules-operator"}) //nolint:goconst

	operation, err := controllerutil.CreateOrUpdate(ctx, workloadClusterClient, ec2NodeClass, func() error {
		spec := karpawsv1.EC2NodeClassSpec{
			AMIFamily:                  amiFamily,
			AMISelectorTerms:           toKarpenterAMISelectorTerms(karpenterMachinePool.Spec.EC2NodeClass.AMISelectorTerms),
			BlockDeviceMappings:        toKarpenterBlockDeviceMappings(karpenterMachinePool.Spec.EC2NodeClass.BlockDeviceMappings),
			InstanceProfile:            karpenterMachinePool.Spec.EC2NodeClass.InstanceProfile,
			InstanceStorePolicy:        toKarpenterInstanceStorePolicy(karpenterMachinePool.Spec.EC2NodeClass.InstanceStorePolicy),
			MetadataOptions:            toKarpenterMetadataOptions(karpenterMachinePool.Spec.EC2NodeClass.MetadataOptions),
			SecurityGroupSelectorTerms: toKarpenterSecurityGroupSelectorTerms(karpenterMachinePool.Spec.EC2NodeClass.SecurityGroupSelectorTerms),
			SubnetSelectorTerms:        toKarpenterSubnetSelectorTerms(karpenterMachinePool.Spec.EC2NodeClass.SubnetSelectorTerms),
			UserData:                   userData,
			Tags:                       mergeMaps(additionalTags, karpenterMachinePool.Spec.EC2NodeClass.Tags),
			Kubelet:                    kubelet,
		}

		ec2NodeClass.Spec = spec
		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to create or update EC2NodeClass: %w", err)
	}

	switch operation {
	case controllerutil.OperationResultCreated:
		logger.Info("Created EC2NodeClass in workload cluster")
	case controllerutil.OperationResultUpdated:
		logger.Info("Updated EC2NodeClass in workload cluster")
	}

	return nil
}

// isKubeletPassThroughRelease tells whether the CAPA release of the `KarpenterMachinePool` gets its
// kubelet configuration passed to the EC2NodeClass. A missing or invalid release label keeps the
// hardcoded one.
func isKubeletPassThroughRelease(logger logr.Logger, karpenterMachinePool *v1alpha1.KarpenterMachinePool) bool {
	releaseVersionLabelValue := karpenterMachinePool.Labels[label.ReleaseVersion]
	releaseVersion, err := semver.ParseTolerant(releaseVersionLabelValue)
	if err != nil {
		logger.V(1).Info("Keeping the hardcoded kubelet configuration because the release label is missing or invalid",
			"label", label.ReleaseVersion,
			"value", releaseVersionLabelValue,
			"minimumRelease", kubeletPassThroughMinimumCAPARelease.String(),
			"error", err.Error())
		return false
	}

	return releaseVersion.GE(kubeletPassThroughMinimumCAPARelease)
}

// legacyEC2NodeClassKubelet returns the kubelet configuration that CAPA releases before
// `kubeletPassThroughMinimumCAPARelease` have always had. Remove it once no cluster uses such a
// release.
func legacyEC2NodeClassKubelet() *karpawsv1.KubeletConfiguration {
	return &karpawsv1.KubeletConfiguration{
		SystemReserved: map[string]string{
			"cpu":    "250m",
			"memory": "384Mi",
		},
		KubeReserved: map[string]string{
			"cpu":               "350m",
			"memory":            "1280Mi",
			"ephemeral-storage": "1024Mi",
		},
		EvictionHard: map[string]string{
			"memory.available": "200Mi",
		},
	}
}

// mergeMaps combines multiple maps, with later maps taking precedence for duplicate keys
func mergeMaps[A comparable, B any](maps ...map[A]B) map[A]B {
	result := make(map[A]B)
	for _, m := range maps {
		for k, v := range m {
			result[k] = v
		}
	}
	return result
}

// createOrUpdateNodePool creates or updates the NodePool resource in the workload cluster.
// NodePool defines the desired state and constraints for nodes that Karpenter should provision,
// including resource limits, disruption policies, and node requirements.
func (r *KarpenterMachinePoolReconciler) createOrUpdateNodePool(ctx context.Context, logger logr.Logger, workloadClusterClient client.Client, cluster *clusterv1.Cluster, karpenterMachinePool *v1alpha1.KarpenterMachinePool) error {
	nodePool := &karpv1.NodePool{}
	nodePool.SetName(karpenterMachinePool.Name)
	nodePool.SetNamespace("")
	nodePool.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "aws-resolver-rules-operator"})

	operation, err := controllerutil.CreateOrUpdate(ctx, workloadClusterClient, nodePool, func() error {
		spec := karpv1.NodePoolSpec{
			Template: karpv1.NodeClaimTemplate{
				Spec: karpv1.NodeClaimTemplateSpec{
					StartupTaints: []v1.Taint{
						{Effect: v1.TaintEffectNoExecute, Key: "node.cilium.io/agent-not-ready", Value: "true"}, //nolint:goconst
						{Effect: v1.TaintEffectNoExecute, Key: "node.cluster.x-k8s.io/uninitialized", Value: "true"},
					},
					NodeClassRef: &karpv1.NodeClassReference{
						Group: EC2NodeClassAPIGroup,
						Kind:  "EC2NodeClass",
						Name:  karpenterMachinePool.Name,
					},
				},
			},
		}

		if karpenterMachinePool.Spec.NodePool != nil {
			spec.Disruption = karpv1.Disruption{
				Budgets:             toKarpenterBudgets(karpenterMachinePool.Spec.NodePool.Disruption.Budgets),
				ConsolidateAfter:    toKarpenterNillableDuration(karpenterMachinePool.Spec.NodePool.Disruption.ConsolidateAfter),
				ConsolidationPolicy: karpv1.ConsolidationPolicy(karpenterMachinePool.Spec.NodePool.Disruption.ConsolidationPolicy),
			}

			if karpenterMachinePool.Spec.NodePool.Limits != nil {
				spec.Limits = karpv1.Limits(karpenterMachinePool.Spec.NodePool.Limits)
			}

			if karpenterMachinePool.Spec.NodePool.Weight != nil {
				spec.Weight = karpenterMachinePool.Spec.NodePool.Weight
			}

			if karpenterMachinePool.Spec.NodePool.Replicas != nil {
				spec.Replicas = karpenterMachinePool.Spec.NodePool.Replicas
			}

			spec.Template.Labels = karpenterMachinePool.Spec.NodePool.Template.Labels

			spec.Template.Spec.Taints = karpenterMachinePool.Spec.NodePool.Template.Spec.Taints
			spec.Template.Spec.StartupTaints = karpenterMachinePool.Spec.NodePool.Template.Spec.StartupTaints
			spec.Template.Spec.Requirements = toKarpenterRequirements(karpenterMachinePool.Spec.NodePool.Template.Spec.Requirements)
			spec.Template.Spec.ExpireAfter = toKarpenterNillableDuration(karpenterMachinePool.Spec.NodePool.Template.Spec.ExpireAfter)

			if karpenterMachinePool.Spec.NodePool.Template.Spec.TerminationGracePeriod != nil {
				spec.Template.Spec.TerminationGracePeriod = karpenterMachinePool.Spec.NodePool.Template.Spec.TerminationGracePeriod
			}
		}

		nodePool.Spec = spec

		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to create or update NodePool: %w", err)
	}

	switch operation {
	case controllerutil.OperationResultCreated:
		logger.Info("Created NodePool in workload cluster")
	case controllerutil.OperationResultUpdated:
		logger.Info("Updated NodePool in workload cluster")
	}

	return nil
}

func toKarpenterNillableDuration(src v1alpha1.NillableDuration) karpv1.NillableDuration {
	return karpv1.NillableDuration{
		Duration: src.Duration,
		Raw:      src.Raw,
	}
}

func toKarpenterBudgets(src []v1alpha1.Budget) []karpv1.Budget {
	if len(src) == 0 {
		return nil
	}

	ret := make([]karpv1.Budget, len(src))
	for i, budget := range src {
		var reasons []karpv1.DisruptionReason
		if len(budget.Reasons) > 0 {
			reasons = make([]karpv1.DisruptionReason, len(budget.Reasons))
			for j, reason := range budget.Reasons {
				reasons[j] = karpv1.DisruptionReason(reason)
			}
		}
		ret[i] = karpv1.Budget{
			Reasons:  reasons,
			Nodes:    budget.Nodes,
			Schedule: budget.Schedule,
			Duration: budget.Duration,
		}
	}
	return ret
}

func toKarpenterAMISelectorTerms(src []v1alpha1.AMISelectorTerm) []karpawsv1.AMISelectorTerm {
	if len(src) == 0 {
		return nil
	}

	ret := make([]karpawsv1.AMISelectorTerm, len(src))
	for i, term := range src {
		ret[i] = karpawsv1.AMISelectorTerm{
			Alias:        term.Alias,
			Tags:         term.Tags,
			ID:           term.ID,
			Name:         term.Name,
			Owner:        term.Owner,
			SSMParameter: term.SSMParameter,
		}
	}
	return ret
}

func toKarpenterSubnetSelectorTerms(src []v1alpha1.SubnetSelectorTerm) []karpawsv1.SubnetSelectorTerm {
	if len(src) == 0 {
		return nil
	}

	ret := make([]karpawsv1.SubnetSelectorTerm, len(src))
	for i, term := range src {
		ret[i] = karpawsv1.SubnetSelectorTerm{
			Tags: term.Tags,
			ID:   term.ID,
		}
	}
	return ret
}

func toKarpenterSecurityGroupSelectorTerms(src []v1alpha1.SecurityGroupSelectorTerm) []karpawsv1.SecurityGroupSelectorTerm {
	if len(src) == 0 {
		return nil
	}

	ret := make([]karpawsv1.SecurityGroupSelectorTerm, len(src))
	for i, term := range src {
		ret[i] = karpawsv1.SecurityGroupSelectorTerm{
			Tags: term.Tags,
			ID:   term.ID,
			Name: term.Name,
		}
	}
	return ret
}

func toKarpenterBlockDeviceMappings(src []*v1alpha1.BlockDeviceMapping) []*karpawsv1.BlockDeviceMapping {
	if len(src) == 0 {
		return nil
	}

	ret := make([]*karpawsv1.BlockDeviceMapping, len(src))
	for i, mapping := range src {
		if mapping == nil {
			continue
		}
		ret[i] = &karpawsv1.BlockDeviceMapping{
			DeviceName: mapping.DeviceName,
			EBS:        toKarpenterBlockDevice(mapping.EBS),
			RootVolume: mapping.RootVolume,
		}
	}
	return ret
}

func toKarpenterBlockDevice(src *v1alpha1.BlockDevice) *karpawsv1.BlockDevice {
	if src == nil {
		return nil
	}

	return &karpawsv1.BlockDevice{
		DeleteOnTermination:      src.DeleteOnTermination,
		Encrypted:                src.Encrypted,
		IOPS:                     src.IOPS,
		KMSKeyID:                 src.KMSKeyID,
		SnapshotID:               src.SnapshotID,
		Throughput:               src.Throughput,
		VolumeInitializationRate: src.VolumeInitializationRate,
		VolumeSize:               src.VolumeSize,
		VolumeType:               src.VolumeType,
	}
}

func toKarpenterInstanceStorePolicy(src *v1alpha1.InstanceStorePolicy) *karpawsv1.InstanceStorePolicy {
	if src == nil {
		return nil
	}

	policy := karpawsv1.InstanceStorePolicy(*src)
	return &policy
}

func toKarpenterMetadataOptions(src *v1alpha1.MetadataOptions) *karpawsv1.MetadataOptions {
	if src == nil {
		return nil
	}

	return &karpawsv1.MetadataOptions{
		HTTPEndpoint:            src.HTTPEndpoint,
		HTTPProtocolIPv6:        src.HTTPProtocolIPv6,
		HTTPPutResponseHopLimit: src.HTTPPutResponseHopLimit,
		HTTPTokens:              src.HTTPTokens,
	}
}

// toKarpenterKubelet converts the type instead of copying field by field, so the build breaks
// when the two types stop matching, rather than a field being dropped or swapped silently.
func toKarpenterKubelet(src *v1alpha1.KubeletConfiguration) *karpawsv1.KubeletConfiguration {
	if src == nil {
		return nil
	}

	kubelet := karpawsv1.KubeletConfiguration(*src)
	return &kubelet
}

func toKarpenterRequirements(src []v1alpha1.NodeSelectorRequirementWithMinValues) []karpv1.NodeSelectorRequirementWithMinValues {
	if len(src) == 0 {
		return nil
	}

	ret := make([]karpv1.NodeSelectorRequirementWithMinValues, len(src))
	for i, requirement := range src {
		ret[i] = karpv1.NodeSelectorRequirementWithMinValues{
			Key:       requirement.Key,
			Operator:  requirement.Operator,
			Values:    requirement.Values,
			MinValues: requirement.MinValues,
		}
	}
	return ret
}

// deleteKarpenterResources deletes the Karpenter NodePool and EC2NodeClass resources from the workload cluster.
func (r *KarpenterMachinePoolReconciler) deleteKarpenterResources(ctx context.Context, logger logr.Logger, cluster *clusterv1.Cluster, karpenterMachinePool *v1alpha1.KarpenterMachinePool) error {
	workloadClusterClient, err := r.clusterClientGetter(ctx, "", r.client, client.ObjectKeyFromObject(cluster))
	if err != nil {
		return fmt.Errorf("failed to get workload cluster client: %w", err)
	}

	// Delete NodePool
	nodePool := &karpv1.NodePool{}
	nodePool.SetName(karpenterMachinePool.Name)
	nodePool.SetNamespace("")

	if err := workloadClusterClient.Delete(ctx, nodePool); err != nil && !k8serrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		logger.Error(err, "failed to delete NodePool", "name", karpenterMachinePool.Name)
		return fmt.Errorf("failed to delete NodePool: %w", err)
	}

	// Delete EC2NodeClass
	ec2NodeClass := &karpawsv1.EC2NodeClass{}
	ec2NodeClass.SetName(karpenterMachinePool.Name)
	ec2NodeClass.SetNamespace("")

	if err := workloadClusterClient.Delete(ctx, ec2NodeClass); err != nil && !k8serrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		logger.Error(err, "failed to delete EC2NodeClass", "name", karpenterMachinePool.Name)
		return fmt.Errorf("failed to delete EC2NodeClass: %w", err)
	}

	return nil
}

// getManagedControlPlaneS3BucketName returns the name of the S3 bucket configured in
// AWSManagedControlPlane.spec.s3Bucket, or an empty string. The field is read from the unstructured
// object, because it is newer than the CAPA API version this operator is built with.
func (r *KarpenterMachinePoolReconciler) getManagedControlPlaneS3BucketName(ctx context.Context, cluster *clusterv1.Cluster) (string, error) {
	controlPlane := &unstructured.Unstructured{}
	controlPlane.SetGroupVersionKind(eks.GroupVersion.WithKind("AWSManagedControlPlane"))
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Spec.ControlPlaneRef.Name}, controlPlane); err != nil {
		return "", fmt.Errorf("failed to get AWSManagedControlPlane referenced in Cluster.spec.controlPlaneRef: %w", err)
	}
	name, _, err := unstructured.NestedString(controlPlane.Object, "spec", "s3Bucket", "name")
	if err != nil {
		return "", fmt.Errorf("failed to read AWSManagedControlPlane.spec.s3Bucket.name: %w", err)
	}
	return name, nil
}

// generateUserData generates the user data for Ignition configuration.
func (r *KarpenterMachinePoolReconciler) generateUserData(s3bucketName, karpenterMachinePoolName string) string {
	userData := map[string]interface{}{
		"ignition": map[string]interface{}{
			"config": map[string]interface{}{
				"merge": []map[string]interface{}{
					{
						"source":       fmt.Sprintf("s3://%s/%s/%s", s3bucketName, S3ObjectPrefix, karpenterMachinePoolName), //nolint:goconst
						"verification": map[string]interface{}{},
					},
				},
				"replace": map[string]interface{}{
					"verification": map[string]interface{}{},
				},
			},
			"proxy": map[string]interface{}{},
			"security": map[string]interface{}{
				"tls": map[string]interface{}{},
			},
			"timeouts": map[string]interface{}{},
			"version":  "3.4.0",
		},
		"kernelArguments": map[string]interface{}{},
		"passwd":          map[string]interface{}{},
		"storage":         map[string]interface{}{},
		"systemd":         map[string]interface{}{},
	}

	userDataBytes, _ := json.Marshal(userData)
	return string(userDataBytes)
}

// SetupWithManager sets up the controller with the Manager.
func (r *KarpenterMachinePoolReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	logger := capalogger.FromContext(ctx).GetLogger()

	return ctrl.NewControllerManagedBy(mgr).
		Named("karpentermachinepool").
		For(&v1alpha1.KarpenterMachinePool{}).
		WithEventFilter(predicates.ResourceNotPaused(mgr.GetScheme(), logger)).
		Complete(r)
}

// IsVersionSkewAllowed checks if the worker version can be updated based on the control plane version.
// The workers can't use a newer k8s version than the one used by the control plane.
//
// This implements Kubernetes version skew policy https://kubernetes.io/releases/version-skew-policy/
func (r *KarpenterMachinePoolReconciler) IsVersionSkewAllowed(ctx context.Context, cluster *clusterv1.Cluster, machinePool *clusterv1.MachinePool) (bool, string, string, error) {
	controlPlaneVersion, err := r.getControlPlaneVersion(ctx, cluster)
	if err != nil {
		return true, "", "", fmt.Errorf("failed to get current Control Plane k8s version: %w", err)
	}

	allowed, err := versionskew.IsSkewAllowed(controlPlaneVersion, machinePool.Spec.Template.Spec.Version)
	if err != nil {
		return true, controlPlaneVersion, machinePool.Spec.Template.Spec.Version, fmt.Errorf("failed to validate version skew: %w", err)
	}

	return allowed, controlPlaneVersion, machinePool.Spec.Template.Spec.Version, nil
}
