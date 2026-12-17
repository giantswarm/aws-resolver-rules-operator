package controllers_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/giantswarm/k8smetadata/pkg/label"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	gomegatypes "github.com/onsi/gomega/types"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubectl/pkg/scheme"
	"k8s.io/utils/ptr"
	capa "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	eks "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/eks/api/v1beta2"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpenterinfra "github.com/aws-resolver-rules-operator/api/v1alpha1"
	"github.com/aws-resolver-rules-operator/controllers"
	"github.com/aws-resolver-rules-operator/pkg/resolver"
	"github.com/aws-resolver-rules-operator/pkg/resolver/resolverfakes"
)

const (
	AMIName                       = "flatcar-stable-4152.2.3-kube-1.29.1-tooling-1.26.0-gs"
	AMIOwner                      = "1234567890"
	AWSRegion                     = "eu-west-1"
	ClusterName                   = "foo"
	AWSClusterBucketName          = "my-awesome-bucket"
	DataSecretName                = "foo-mp-12345"
	KarpenterMachinePoolName      = "foo"
	KarpenterNodesInstanceProfile = "karpenter-iam-role"
	KubernetesVersion             = "v1.29.1"
	OtherFinalizer                = "other-operator.finalizers.giantswarm.io/test"
)

// staleReadClient runs afterFirstGet right after the first KarpenterMachinePool is read, to
// simulate another controller changing it while the reconciler holds an outdated copy.
type staleReadClient struct {
	client.Client
	afterFirstGet func(ctx context.Context)
}

func (c *staleReadClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if _, ok := obj.(*karpenterinfra.KarpenterMachinePool); ok && c.afterFirstGet != nil {
		afterFirstGet := c.afterFirstGet
		c.afterFirstGet = nil
		afterFirstGet(ctx)
	}
	return nil
}

func getEC2NodeClass(ctx context.Context) unstructured.Unstructured {
	ec2NodeClass := unstructured.Unstructured{}
	ec2NodeClass.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   controllers.EC2NodeClassAPIGroup,
		Kind:    "EC2NodeClass",
		Version: "v1",
	})
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: KarpenterMachinePoolName}, &ec2NodeClass)).To(Succeed())
	return ec2NodeClass
}

// matchLegacyKubelet matches the hardcoded kubelet configuration of CAPA releases before v37.0.0
func matchLegacyKubelet() gomegatypes.GomegaMatcher {
	return gstruct.MatchAllKeys(gstruct.Keys{
		"systemReserved": gstruct.MatchAllKeys(gstruct.Keys{
			"cpu":    Equal("250m"),
			"memory": Equal("384Mi"),
		}),
		"kubeReserved": gstruct.MatchAllKeys(gstruct.Keys{
			"cpu":               Equal("350m"),
			"memory":            Equal("1280Mi"),
			"ephemeral-storage": Equal("1024Mi"),
		}),
		"evictionHard": gstruct.MatchAllKeys(gstruct.Keys{
			"memory.available": Equal("200Mi"),
		}),
	})
}

// newReconcilerWithStaleRead returns a reconciler whose first read of the KarpenterMachinePool is
// followed by another controller removing OtherFinalizer from it.
func newReconcilerWithStaleRead(s3Client *resolverfakes.FakeS3Client, ec2Client *resolverfakes.FakeEC2Client) *controllers.KarpenterMachinePoolReconciler {
	staleClient := &staleReadClient{
		Client: k8sClient,
		afterFirstGet: func(ctx context.Context) {
			latest := &karpenterinfra.KarpenterMachinePool{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, latest)).To(Succeed())
			var finalizers []string
			for _, f := range latest.Finalizers {
				if f != OtherFinalizer {
					finalizers = append(finalizers, f)
				}
			}
			latest.Finalizers = finalizers
			Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		},
	}
	workloadClusterClientGetter := func(ctx context.Context, _ string, _ client.Client, _ client.ObjectKey) (client.Client, error) {
		return k8sClient, nil
	}
	return controllers.NewKarpenterMachinepoolReconciler(staleClient, workloadClusterClientGetter, &resolver.FakeClients{
		S3Client:  s3Client,
		EC2Client: ec2Client,
	})
}

// setKarpenterMachinePoolReleaseLabel sets the release label, or removes it if `releaseVersion` is nil
func setKarpenterMachinePoolReleaseLabel(ctx context.Context, releaseVersion *string) {
	karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, karpenterMachinePool)).To(Succeed())
	if releaseVersion == nil {
		delete(karpenterMachinePool.Labels, label.ReleaseVersion)
	} else {
		karpenterMachinePool.Labels[label.ReleaseVersion] = *releaseVersion
	}
	Expect(k8sClient.Update(ctx, karpenterMachinePool)).To(Succeed())
}

var _ = Describe("KarpenterMachinePool reconciler", func() {
	var (
		capiBootstrapSecretContent []byte
		capiBootstrapSecretHash    string
		dataSecretName             string
		s3Client                   *resolverfakes.FakeS3Client
		ec2Client                  *resolverfakes.FakeEC2Client
		ctx                        context.Context
		instanceProfile            = KarpenterNodesInstanceProfile
		reconciler                 *controllers.KarpenterMachinePoolReconciler
		reconcileErr               error
		reconcileResult            reconcile.Result
	)

	BeforeEach(func() {
		ctx = context.Background()

		capiBootstrapSecretContent = []byte("some-bootstrap-data")
		capiBootstrapSecretHash = fmt.Sprintf("%x", sha256.Sum256(capiBootstrapSecretContent))

		err := clusterv1.AddToScheme(scheme.Scheme)
		Expect(err).NotTo(HaveOccurred())

		err = clusterv1.AddToScheme(scheme.Scheme)
		Expect(err).NotTo(HaveOccurred())

		err = capa.AddToScheme(scheme.Scheme)
		Expect(err).NotTo(HaveOccurred())

		err = karpenterinfra.AddToScheme(scheme.Scheme)
		Expect(err).NotTo(HaveOccurred())

		workloadClusterClientGetter := func(ctx context.Context, _ string, _ client.Client, _ client.ObjectKey) (client.Client, error) {
			// Return the same client that we're using for the test
			return k8sClient, nil
		}

		s3Client = new(resolverfakes.FakeS3Client)
		ec2Client = new(resolverfakes.FakeEC2Client)

		clientsFactory := &resolver.FakeClients{
			S3Client:  s3Client,
			EC2Client: ec2Client,
		}

		reconciler = controllers.NewKarpenterMachinepoolReconciler(k8sClient, workloadClusterClientGetter, clientsFactory)
	})

	JustBeforeEach(func() {
		request := ctrl.Request{
			NamespacedName: types.NamespacedName{
				Namespace: namespace,
				Name:      KarpenterMachinePoolName,
			},
		}
		reconcileResult, reconcileErr = reconciler.Reconcile(ctx, request)
	})

	When("the reconciled KarpenterMachinePool is gone", func() {
		It("does nothing", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())
		})
	})

	When("the KarpenterMachinePool exists but it does not contain an owner", func() {
		BeforeEach(func() {
			karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
				},
			}
			err := k8sClient.Create(ctx, karpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())
		})
		It("does nothing", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())
		})
	})

	When("the KarpenterMachinePool is being deleted", func() {
		BeforeEach(func() {
			dataSecretName = DataSecretName
			version := KubernetesVersion
			machinePool := &clusterv1.MachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ClusterName,
					Template: clusterv1.MachineTemplateSpec{
						ObjectMeta: clusterv1.ObjectMeta{},
						Spec: clusterv1.MachineSpec{
							ClusterName: ClusterName,
							Bootstrap: clusterv1.Bootstrap{
								ConfigRef: clusterv1.ContractVersionedObjectReference{
									APIGroup: "bootstrap.cluster.x-k8s.io",
									Kind:     "KubeadmConfig",
									Name:     fmt.Sprintf("%s-1a2b3c", KarpenterMachinePoolName),
								},
								DataSecretName: &dataSecretName,
							},
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "KarpenterMachinePool",
								Name:     KarpenterMachinePoolName,
							},
							Version: version,
						},
					},
				},
			}
			err := k8sClient.Create(ctx, machinePool)
			Expect(err).NotTo(HaveOccurred())

			Eventually(komega.Get(machinePool), time.Second*10, time.Millisecond*250).Should(Succeed())

			karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cluster.x-k8s.io/v1beta1",
							Kind:       "MachinePool",
							Name:       KarpenterMachinePoolName,
							UID:        machinePool.GetUID(),
						},
					},
					Finalizers: []string{controllers.KarpenterFinalizer},
				},
			}
			err = k8sClient.Create(ctx, karpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Delete(ctx, karpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())

			awsCluster := &capa.AWSCluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
				},
				Spec: capa.AWSClusterSpec{
					IdentityRef: &capa.AWSIdentityReference{
						Name: "default-delete-test",
						Kind: capa.ClusterRoleIdentityKind,
					},
					S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
				},
			}
			err = k8sClient.Create(ctx, awsCluster)
			Expect(err).NotTo(HaveOccurred())

			clusterKubeconfigSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-kubeconfig", ClusterName),
				},
			}
			err = k8sClient.Create(ctx, clusterKubeconfigSecret)
			Expect(err).NotTo(HaveOccurred())

			awsClusterRoleIdentity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-delete-test",
				},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{
						RoleArn: "arn:aws:iam::123456789012:role/test-role",
					},
				},
			}
			err = k8sClient.Create(ctx, awsClusterRoleIdentity)
			Expect(err).NotTo(HaveOccurred())

			bootstrapSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      DataSecretName,
				},
				Data: map[string][]byte{"value": capiBootstrapSecretContent},
			}
			err = k8sClient.Create(ctx, bootstrapSecret)
			Expect(err).NotTo(HaveOccurred())
		})

		// AWSClusterRoleIdentity is cluster-scoped, so it survives the per-spec namespace
		// teardown. Clean it up here to avoid AlreadyExists collisions between specs in
		// this `When` block.
		AfterEach(func() {
			roleIdentity := &capa.AWSClusterRoleIdentity{ObjectMeta: metav1.ObjectMeta{Name: "default-delete-test"}}
			_ = k8sClient.Delete(ctx, roleIdentity)
		})

		When("the owner cluster is also being deleted", func() {
			BeforeEach(func() {
				kubeadmControlPlane := &unstructured.Unstructured{}
				kubeadmControlPlane.Object = map[string]interface{}{
					"metadata": map[string]interface{}{
						"name":      ClusterName,
						"namespace": namespace,
					},
					"spec": map[string]interface{}{
						"kubeadmConfigSpec": map[string]interface{}{},
						"machineTemplate": map[string]interface{}{
							"infrastructureRef": map[string]interface{}{},
						},
						"version": "v1.21.2",
					},
				}
				kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
					Group:   "controlplane.cluster.x-k8s.io",
					Kind:    "KubeadmControlPlane",
					Version: "v1beta1",
				})
				err := k8sClient.Create(ctx, kubeadmControlPlane)
				Expect(err).NotTo(HaveOccurred())
				err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": KubernetesVersion}, "status")
				Expect(err).NotTo(HaveOccurred())
				err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
				Expect(err).NotTo(HaveOccurred())

				cluster := &clusterv1.Cluster{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      ClusterName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
						Finalizers: []string{"giantswarm.io/something-to-keep-it-around-when-deleting"},
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: "controlplane.cluster.x-k8s.io",
							Kind:     "KubeadmControlPlane",
							Name:     ClusterName,
						},
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: "infrastructure.cluster.x-k8s.io",
							Kind:     "AWSCluster",
							Name:     ClusterName,
						},
					},
				}
				err = k8sClient.Create(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())

				err = k8sClient.Delete(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
			})
			// This test is a bit cumbersome because we are deleting CRs, so we can't use different `It` blocks or the CRs would be gone.
			// We first mock the call to `GetNonTerminatedInstancesByTags` to return some instances so that we can test
			// the behavior when there are pending instances to remove.
			// Then we manually/explicitly call the reconciler inside the test again, to be able to test the behavior
			// when there are no instances to remove.
			When("there are ec2 instances from karpenter", func() {
				BeforeEach(func() {
					ec2Client.GetNonTerminatedInstancesByTagsReturnsOnCall(0, []string{"i-abc123", "i-def456"}, nil)
				})

				It("terminates ec2 instances, keeps the finalizer until AWS is clean, and only then removes it", func() {
					// First reconcile: instances still present, controller terminates them and requeues.
					Expect(reconcileErr).NotTo(HaveOccurred())
					Expect(ec2Client.GetNonTerminatedInstancesByTagsCallCount()).To(Equal(1))
					// The lookup must be scoped by both NodePool name AND cluster ownership,
					// so two clusters sharing a NodePool name cannot interfere with each other.
					_, _, tagFilters := ec2Client.GetNonTerminatedInstancesByTagsArgsForCall(0)
					Expect(tagFilters).To(HaveKeyWithValue("karpenter.sh/nodepool", KarpenterMachinePoolName))
					Expect(tagFilters).To(HaveKeyWithValue("giantswarm.io/cluster", ClusterName))
					Expect(ec2Client.TerminateInstancesCallCount()).To(Equal(1))
					_, _, terminatedIDs := ec2Client.TerminateInstancesArgsForCall(0)
					Expect(terminatedIDs).To(ConsistOf("i-abc123", "i-def456"))
					Expect(reconcileResult.RequeueAfter).To(Equal(30 * time.Second))
					// The user data stays in S3 while instances may still boot from it.
					Expect(s3Client.DeleteCallCount()).To(Equal(0))

					karpenterMachinePoolList := &karpenterinfra.KarpenterMachinePoolList{}
					err := k8sClient.List(ctx, karpenterMachinePoolList, client.InNamespace(namespace))
					Expect(err).NotTo(HaveOccurred())
					// Finalizer should be there blocking the deletion of the CR
					Expect(karpenterMachinePoolList.Items).To(HaveLen(1))

					// Second reconcile: AWS reports zero non-terminated instances, controller removes the finalizer.
					ec2Client.GetNonTerminatedInstancesByTagsReturnsOnCall(1, nil, nil)

					reconcileResult, reconcileErr = reconciler.Reconcile(ctx, ctrl.Request{
						NamespacedName: types.NamespacedName{
							Namespace: namespace,
							Name:      KarpenterMachinePoolName,
						},
					})

					Expect(ec2Client.GetNonTerminatedInstancesByTagsCallCount()).To(Equal(2))
					// TerminateInstances was not called again because the list was empty.
					Expect(ec2Client.TerminateInstancesCallCount()).To(Equal(1))
					Expect(s3Client.DeleteCallCount()).To(Equal(1))

					karpenterMachinePoolList = &karpenterinfra.KarpenterMachinePoolList{}
					err = k8sClient.List(ctx, karpenterMachinePoolList, client.InNamespace(namespace))
					Expect(err).NotTo(HaveOccurred())
					// Finalizer should've been removed and the CR should be gone
					Expect(karpenterMachinePoolList.Items).To(HaveLen(0))
				})
			})
		})

		// This covers the previously-leaking case: the KarpenterMachinePool is being
		// deleted but the parent Cluster is still alive (e.g., the user removed only
		// the node pool, or the Cluster's deletionTimestamp has not yet propagated to
		// the controller's informer cache during a helm uninstall). The controller
		// must defer EC2 termination to in-WC Karpenter while keeping the finalizer
		// in place until AWS confirms zero matching instances.
		When("the owner cluster is not being deleted", func() {
			BeforeEach(func() {
				cluster := &clusterv1.Cluster{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      ClusterName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
					},
					Spec: clusterv1.ClusterSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: "infrastructure.cluster.x-k8s.io",
							Kind:     "AWSCluster",
							Name:     ClusterName,
						},
					},
				}
				err := k8sClient.Create(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
			})

			When("there are still ec2 instances from karpenter", func() {
				BeforeEach(func() {
					ec2Client.GetNonTerminatedInstancesByTagsReturnsOnCall(0, []string{"i-abc123", "i-def456"}, nil)
				})

				It("keeps the finalizer, does not terminate, and requeues", func() {
					Expect(reconcileErr).NotTo(HaveOccurred())
					Expect(ec2Client.GetNonTerminatedInstancesByTagsCallCount()).To(Equal(1))
					// Cluster is alive: we must not terminate behind in-WC Karpenter's back.
					Expect(ec2Client.TerminateInstancesCallCount()).To(Equal(0))
					Expect(reconcileResult.RequeueAfter).To(Equal(30 * time.Second))
					Expect(s3Client.DeleteCallCount()).To(Equal(0))

					karpenterMachinePoolList := &karpenterinfra.KarpenterMachinePoolList{}
					err := k8sClient.List(ctx, karpenterMachinePoolList, client.InNamespace(namespace))
					Expect(err).NotTo(HaveOccurred())
					// Finalizer still in place because EC2 instances remain.
					Expect(karpenterMachinePoolList.Items).To(HaveLen(1))
				})
			})

			When("karpenter has already terminated the ec2 instances", func() {
				BeforeEach(func() {
					ec2Client.GetNonTerminatedInstancesByTagsReturnsOnCall(0, nil, nil)
				})

				It("removes the finalizer without calling TerminateInstances", func() {
					Expect(reconcileErr).NotTo(HaveOccurred())
					Expect(ec2Client.GetNonTerminatedInstancesByTagsCallCount()).To(Equal(1))
					Expect(ec2Client.TerminateInstancesCallCount()).To(Equal(0))

					karpenterMachinePoolList := &karpenterinfra.KarpenterMachinePoolList{}
					err := k8sClient.List(ctx, karpenterMachinePoolList, client.InNamespace(namespace))
					Expect(err).NotTo(HaveOccurred())
					Expect(karpenterMachinePoolList.Items).To(HaveLen(0))
				})

				It("deletes the user data from S3", func() {
					Expect(s3Client.DeleteCallCount()).To(Equal(1))
					_, bucket, key := s3Client.DeleteArgsForCall(0)
					Expect(bucket).To(Equal(AWSClusterBucketName))
					Expect(key).To(Equal(path.Join(controllers.S3ObjectPrefix, KarpenterMachinePoolName)))
				})

				When("another controller removed its finalizer after the KarpenterMachinePool was read", func() {
					BeforeEach(func() {
						// Recreate the KarpenterMachinePool with a second finalizer, because no
						// finalizer can be added once it is being deleted.
						old := &karpenterinfra.KarpenterMachinePool{}
						Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, old)).To(Succeed())
						fresh := &karpenterinfra.KarpenterMachinePool{
							ObjectMeta: ctrl.ObjectMeta{
								Namespace:       namespace,
								Name:            KarpenterMachinePoolName,
								Labels:          old.Labels,
								OwnerReferences: old.OwnerReferences,
								Finalizers:      []string{controllers.KarpenterFinalizer, OtherFinalizer},
							},
							Spec: old.Spec,
						}
						old.Finalizers = nil
						Expect(k8sClient.Update(ctx, old)).To(Succeed())
						Eventually(func() bool {
							return k8serrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), &karpenterinfra.KarpenterMachinePool{}))
						}, time.Second*10, time.Millisecond*250).Should(BeTrue())
						Expect(k8sClient.Create(ctx, fresh)).To(Succeed())
						Expect(k8sClient.Delete(ctx, fresh)).To(Succeed())

						reconciler = newReconcilerWithStaleRead(s3Client, ec2Client)
					})

					It("returns a conflict and does not add the other finalizer back", func() {
						Expect(k8serrors.IsConflict(reconcileErr)).To(BeTrue(), "expected a conflict, got %v", reconcileErr)

						actual := &karpenterinfra.KarpenterMachinePool{}
						Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, actual)).To(Succeed())
						Expect(actual.Finalizers).To(ConsistOf(controllers.KarpenterFinalizer))
					})
				})

				When("the S3 API returns an error", func() {
					BeforeEach(func() {
						s3Client.DeleteReturns(errors.New("access denied"))
					})

					It("keeps the finalizer and returns the error", func() {
						Expect(reconcileErr).To(MatchError(ContainSubstring("access denied")))

						karpenterMachinePoolList := &karpenterinfra.KarpenterMachinePoolList{}
						err := k8sClient.List(ctx, karpenterMachinePoolList, client.InNamespace(namespace))
						Expect(err).NotTo(HaveOccurred())
						Expect(karpenterMachinePoolList.Items).To(HaveLen(1))
					})
				})
			})
		})
	})

	When("the KarpenterMachinePool exists and it has a MachinePool owner", func() {
		When("the referenced MachinePool does not exist", func() {
			BeforeEach(func() {
				karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      KarpenterMachinePoolName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "cluster.x-k8s.io/v1beta1",
								Kind:       "MachinePool",
								Name:       KarpenterMachinePoolName,
								UID:        "12345678-1234-1234-1234-123456789012",
							},
						},
					},
					Spec: karpenterinfra.KarpenterMachinePoolSpec{
						EC2NodeClass: &karpenterinfra.EC2NodeClassSpec{
							AMISelectorTerms: []karpenterinfra.AMISelectorTerm{
								{
									Name:  AMIName,
									Owner: AMIOwner,
								},
							},
							SecurityGroupSelectorTerms: []karpenterinfra.SecurityGroupSelectorTerm{
								{
									Tags: map[string]string{"my-target-sg": "is-this"},
								},
							},
							SubnetSelectorTerms: []karpenterinfra.SubnetSelectorTerm{
								{
									Tags: map[string]string{"my-target-subnet": "is-that"},
								},
							},
						},
						NodePool: &karpenterinfra.NodePoolSpec{
							Template: karpenterinfra.NodeClaimTemplate{
								Spec: karpenterinfra.NodeClaimTemplateSpec{
									Requirements: []karpenterinfra.NodeSelectorRequirementWithMinValues{
										{
											NodeSelectorRequirement: v1.NodeSelectorRequirement{
												Key:      "kubernetes.io/os",
												Operator: v1.NodeSelectorOpIn,
												Values:   []string{"linux"},
											},
										},
									},
								},
							},
							Disruption: karpenterinfra.Disruption{
								ConsolidateAfter:    karpenterinfra.MustParseNillableDuration("30s"),
								ConsolidationPolicy: karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized,
							},
						},
					},
				}
				err := k8sClient.Create(ctx, karpenterMachinePool)
				Expect(err).NotTo(HaveOccurred())
			})
			It("returns an error", func() {
				Expect(reconcileErr).To(MatchError(ContainSubstring("failed to get MachinePool owning the KarpenterMachinePool")))
			})
		})
		When("the referenced MachinePool exists without MachinePool.spec.template.spec.bootstrap.dataSecretName being set", func() {
			BeforeEach(func() {
				cluster := &clusterv1.Cluster{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      ClusterName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
					},
					Spec: clusterv1.ClusterSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: "infrastructure.cluster.x-k8s.io",
							Kind:     "AWSCluster",
							Name:     ClusterName,
						},
					},
				}
				Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

				awsCluster := &capa.AWSCluster{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      ClusterName,
					},
					Spec: capa.AWSClusterSpec{
						IdentityRef: &capa.AWSIdentityReference{
							Name: "not-referenced-by-test",
							Kind: capa.ClusterRoleIdentityKind,
						},
						S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
					},
				}
				Expect(k8sClient.Create(ctx, awsCluster)).To(Succeed())

				version := KubernetesVersion
				machinePool := &clusterv1.MachinePool{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      KarpenterMachinePoolName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
					},
					Spec: clusterv1.MachinePoolSpec{
						ClusterName: ClusterName,
						Template: clusterv1.MachineTemplateSpec{
							ObjectMeta: clusterv1.ObjectMeta{},
							Spec: clusterv1.MachineSpec{
								ClusterName: ClusterName,
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: "bootstrap.cluster.x-k8s.io",
										Kind:     "KubeadmConfig",
										Name:     fmt.Sprintf("%s-1a2b3c", KarpenterMachinePoolName),
									},
								},
								InfrastructureRef: clusterv1.ContractVersionedObjectReference{
									APIGroup: "infrastructure.cluster.x-k8s.io",
									Kind:     "KarpenterMachinePool",
									Name:     KarpenterMachinePoolName,
								},
								Version: version,
							},
						},
					},
				}
				err := k8sClient.Create(ctx, machinePool)
				Expect(err).NotTo(HaveOccurred())

				Eventually(komega.Get(machinePool), time.Second*10, time.Millisecond*250).Should(Succeed())

				karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      KarpenterMachinePoolName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "cluster.x-k8s.io/v1beta1",
								Kind:       "MachinePool",
								Name:       KarpenterMachinePoolName,
								UID:        machinePool.GetUID(),
							},
						},
					},
					Spec: karpenterinfra.KarpenterMachinePoolSpec{
						NodePool: &karpenterinfra.NodePoolSpec{
							Template: karpenterinfra.NodeClaimTemplate{
								Spec: karpenterinfra.NodeClaimTemplateSpec{
									Requirements: []karpenterinfra.NodeSelectorRequirementWithMinValues{
										{
											NodeSelectorRequirement: v1.NodeSelectorRequirement{
												Key:      "kubernetes.io/os",
												Operator: v1.NodeSelectorOpIn,
												Values:   []string{"linux"},
											},
										},
									},
								},
							},
							Disruption: karpenterinfra.Disruption{
								ConsolidateAfter:    karpenterinfra.MustParseNillableDuration("30s"),
								ConsolidationPolicy: karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized,
							},
						},
					},
				}
				err = k8sClient.Create(ctx, karpenterMachinePool)
				Expect(err).NotTo(HaveOccurred())
			})
			It("returns early", func() {
				Expect(reconcileErr).NotTo(HaveOccurred())

				updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("BootstrapDataReady", v1.ConditionFalse, "BootstrapDataSecretMissingReference", "Bootstrap data secret reference is not yet available in MachinePool"))
			})
		})
		When("the referenced MachinePool exists and MachinePool.spec.template.spec.bootstrap.dataSecretName is set", func() {
			BeforeEach(func() {
				dataSecretName = DataSecretName
				version := KubernetesVersion
				machinePool := &clusterv1.MachinePool{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      KarpenterMachinePoolName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
						},
					},
					Spec: clusterv1.MachinePoolSpec{
						ClusterName: ClusterName,
						// Replicas:    nil,
						Template: clusterv1.MachineTemplateSpec{
							ObjectMeta: clusterv1.ObjectMeta{},
							Spec: clusterv1.MachineSpec{
								ClusterName: ClusterName,
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: "bootstrap.cluster.x-k8s.io",
										Kind:     "KubeadmConfig",
										Name:     fmt.Sprintf("%s-1a2b3c", KarpenterMachinePoolName),
									},
									DataSecretName: &dataSecretName,
								},
								InfrastructureRef: clusterv1.ContractVersionedObjectReference{
									APIGroup: "infrastructure.cluster.x-k8s.io",
									Kind:     "KarpenterMachinePool",
									Name:     KarpenterMachinePoolName,
								},
								Version: version,
							},
						},
					},
				}
				err := k8sClient.Create(ctx, machinePool)
				Expect(err).NotTo(HaveOccurred())

				Eventually(komega.Get(machinePool), time.Second*10, time.Millisecond*250).Should(Succeed())

				terminationGracePeriod := metav1.Duration{Duration: 30 * time.Second}
				weight := int32(1)
				deviceName := "/dev/xvda"
				volumeSize := resource.MustParse("8Gi")
				volumeTypeGp3 := "gp3"
				deleteOnTerminationTrue := true
				hopLimit := int64(5)
				metadataOptionsRequired := "required"
				karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
					ObjectMeta: ctrl.ObjectMeta{
						Namespace: namespace,
						Name:      KarpenterMachinePoolName,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel: ClusterName,
							label.ReleaseVersion:       "37.0.0",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "cluster.x-k8s.io/v1beta1",
								Kind:       "MachinePool",
								Name:       KarpenterMachinePoolName,
								UID:        machinePool.GetUID(),
							},
						},
					},
					Spec: karpenterinfra.KarpenterMachinePoolSpec{
						EC2NodeClass: &karpenterinfra.EC2NodeClassSpec{
							AMISelectorTerms: []karpenterinfra.AMISelectorTerm{
								{
									Name:  AMIName,
									Owner: AMIOwner,
								},
							},
							BlockDeviceMappings: []*karpenterinfra.BlockDeviceMapping{
								{
									DeviceName: &deviceName,
									EBS: &karpenterinfra.BlockDevice{
										DeleteOnTermination: &deleteOnTerminationTrue,
										VolumeSize:          &volumeSize,
										VolumeType:          &volumeTypeGp3,
									},
									RootVolume: true,
								},
							},
							InstanceProfile: &instanceProfile,
							MetadataOptions: &karpenterinfra.MetadataOptions{
								HTTPPutResponseHopLimit: &hopLimit,
								HTTPTokens:              &metadataOptionsRequired,
							},
							SecurityGroupSelectorTerms: []karpenterinfra.SecurityGroupSelectorTerm{
								{
									Tags: map[string]string{"my-target-sg": "is-this"},
								},
							},
							SubnetSelectorTerms: []karpenterinfra.SubnetSelectorTerm{
								{
									Tags: map[string]string{"my-target-subnet": "is-that"},
								},
							},
							Tags: map[string]string{
								"one-tag": "only-for-karpenter",
							},
							Kubelet: &karpenterinfra.KubeletConfiguration{
								MaxPods: ptr.To(int32(110)),
								SystemReserved: map[string]string{
									"cpu":    "100m",
									"memory": "256Mi",
								},
								KubeReserved: map[string]string{
									"cpu":    "200m",
									"memory": "512Mi",
								},
								EvictionHard: map[string]string{
									"memory.available": "200Mi",
								},
							},
						},
						NodePool: &karpenterinfra.NodePoolSpec{
							Template: karpenterinfra.NodeClaimTemplate{
								Spec: karpenterinfra.NodeClaimTemplateSpec{
									ExpireAfter: karpenterinfra.MustParseNillableDuration("24h"),
									Requirements: []karpenterinfra.NodeSelectorRequirementWithMinValues{
										{
											NodeSelectorRequirement: v1.NodeSelectorRequirement{
												Key:      "kubernetes.io/os",
												Operator: v1.NodeSelectorOpIn,
												Values:   []string{"linux"},
											},
										},
									},
									StartupTaints: []v1.Taint{
										{
											Key:    "karpenter.sh/test-startup-taint",
											Value:  "test-taint-value",
											Effect: v1.TaintEffectNoSchedule,
										},
									},
									Taints: []v1.Taint{
										{
											Key:    "karpenter.sh/test-taint",
											Value:  "test-taint-value",
											Effect: v1.TaintEffectNoSchedule,
										},
									},
									TerminationGracePeriod: &terminationGracePeriod,
								},
							},
							Disruption: karpenterinfra.Disruption{
								ConsolidateAfter:    karpenterinfra.MustParseNillableDuration("30s"),
								ConsolidationPolicy: karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized,
							},
							Limits: map[v1.ResourceName]resource.Quantity{
								v1.ResourceCPU:    resource.MustParse("1000m"),
								v1.ResourceMemory: resource.MustParse("1000Mi"),
							},
							Weight: &weight,
						},
					},
				}
				err = k8sClient.Create(ctx, karpenterMachinePool)
				Expect(err).NotTo(HaveOccurred())
			})
			When("there is no Cluster owning the MachinePool", func() {
				It("returns an error", func() {
					Expect(reconcileErr).To(MatchError(ContainSubstring("failed to get Cluster owning the MachinePool that owns the KarpenterMachinePool")))
				})
			})
			When("there is a Cluster that owns the MachinePool but it's paused", func() {
				BeforeEach(func() {
					cluster := &clusterv1.Cluster{
						ObjectMeta: ctrl.ObjectMeta{
							Namespace: namespace,
							Name:      ClusterName,
							Labels: map[string]string{
								clusterv1.ClusterNameLabel: ClusterName,
							},
						},
						Spec: clusterv1.ClusterSpec{
							Paused: ptr.To(true),
							ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "controlplane.cluster.x-k8s.io",
								Kind:     "KubeadmControlPlane",
								Name:     ClusterName,
							},
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "AWSCluster",
								Name:     ClusterName,
							},
						},
					}
					err := k8sClient.Create(ctx, cluster)
					Expect(err).NotTo(HaveOccurred())

					kubeadmControlPlane := &unstructured.Unstructured{}
					kubeadmControlPlane.Object = map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":      ClusterName,
							"namespace": namespace,
						},
						"spec": map[string]interface{}{
							"kubeadmConfigSpec": map[string]interface{}{},
							"machineTemplate": map[string]interface{}{
								"infrastructureRef": map[string]interface{}{},
							},
							"version": "v1.21.2",
						},
					}
					kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
						Group:   "controlplane.cluster.x-k8s.io",
						Kind:    "KubeadmControlPlane",
						Version: "v1beta1",
					})
					err = k8sClient.Create(ctx, kubeadmControlPlane)
					Expect(err).NotTo(HaveOccurred())
					err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": KubernetesVersion}, "status")
					Expect(err).NotTo(HaveOccurred())
					err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
					Expect(err).NotTo(HaveOccurred())

					clusterKubeconfigSecret := &v1.Secret{
						ObjectMeta: ctrl.ObjectMeta{
							Namespace: namespace,
							Name:      fmt.Sprintf("%s-kubeconfig", ClusterName),
						},
					}
					err = k8sClient.Create(ctx, clusterKubeconfigSecret)
					Expect(err).NotTo(HaveOccurred())
				})
				It("returns early", func() {
					Expect(reconcileErr).NotTo(HaveOccurred())
					Expect(s3Client.PutCallCount()).To(Equal(0))
				})
			})
			When("there is a Cluster that owns the MachinePool", func() {
				BeforeEach(func() {
					cluster := &clusterv1.Cluster{
						ObjectMeta: ctrl.ObjectMeta{
							Namespace: namespace,
							Name:      ClusterName,
							Labels: map[string]string{
								clusterv1.ClusterNameLabel: ClusterName,
							},
						},
						Spec: clusterv1.ClusterSpec{
							ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "controlplane.cluster.x-k8s.io",
								Kind:     "KubeadmControlPlane",
								Name:     ClusterName,
							},
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "AWSCluster",
								Name:     ClusterName,
							},
						},
					}
					err := k8sClient.Create(ctx, cluster)
					Expect(err).NotTo(HaveOccurred())

					kubeadmControlPlane := &unstructured.Unstructured{}
					kubeadmControlPlane.Object = map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":      ClusterName,
							"namespace": namespace,
						},
						"spec": map[string]interface{}{
							"kubeadmConfigSpec": map[string]interface{}{},
							"machineTemplate": map[string]interface{}{
								"infrastructureRef": map[string]interface{}{},
							},
							"version": "v1.21.2",
						},
					}
					kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
						Group:   "controlplane.cluster.x-k8s.io",
						Kind:    "KubeadmControlPlane",
						Version: "v1beta1",
					})
					err = k8sClient.Create(ctx, kubeadmControlPlane)
					Expect(err).NotTo(HaveOccurred())
					err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": KubernetesVersion}, "status")
					Expect(err).NotTo(HaveOccurred())
					err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
					Expect(err).NotTo(HaveOccurred())
				})
				When("there is no AWSCluster", func() {
					It("returns an error", func() {
						Expect(reconcileErr).To(MatchError(ContainSubstring("failed to get AWSCluster referenced in Cluster.spec.infrastructureRef")))
					})
				})
				When("the AWSCluster exists but there is no S3 bucket defined on it", func() {
					BeforeEach(func() {
						awsCluster := &capa.AWSCluster{
							ObjectMeta: ctrl.ObjectMeta{
								Namespace: namespace,
								Name:      ClusterName,
								Labels: map[string]string{
									clusterv1.ClusterNameLabel: ClusterName,
								},
							},
							Spec: capa.AWSClusterSpec{},
						}
						err := k8sClient.Create(ctx, awsCluster)
						Expect(err).NotTo(HaveOccurred())
					})
					It("returns an error", func() {
						Expect(reconcileErr).To(MatchError(errors.New("a cluster wide object storage configured at `AWSCluster.spec.s3Bucket` is required")))
					})
				})
				When("the AWSCluster exists and there is a S3 bucket defined on it", func() {
					When("it can't find the identity used by the AWSCluster", func() {
						BeforeEach(func() {
							awsCluster := &capa.AWSCluster{
								ObjectMeta: ctrl.ObjectMeta{
									Namespace: namespace,
									Name:      ClusterName,
								},
								Spec: capa.AWSClusterSpec{
									IdentityRef: &capa.AWSIdentityReference{
										Name: "not-referenced-by-test",
										Kind: capa.ClusterRoleIdentityKind,
									},
									S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
								},
							}
							err := k8sClient.Create(ctx, awsCluster)
							Expect(err).NotTo(HaveOccurred())
						})
						It("returns an error", func() {
							Expect(reconcileErr).To(MatchError(ContainSubstring("failed to get AWSClusterRoleIdentity referenced in AWSCluster")))
						})
					})
					When("it finds the identity used by the AWSCluster", func() {
						BeforeEach(func() {
							awsCluster := &capa.AWSCluster{
								ObjectMeta: ctrl.ObjectMeta{
									Namespace: namespace,
									Name:      ClusterName,
								},
								Spec: capa.AWSClusterSpec{
									AdditionalTags: map[string]string{
										"additional-tag-for-all-resources": "custom-tag",
									},
									IdentityRef: &capa.AWSIdentityReference{
										Name: "default",
										Kind: capa.ClusterRoleIdentityKind,
									},
									Region:   AWSRegion,
									S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
								},
							}
							err := k8sClient.Create(ctx, awsCluster)
							Expect(err).NotTo(HaveOccurred())

							awsClusterRoleIdentity := &capa.AWSClusterRoleIdentity{
								ObjectMeta: metav1.ObjectMeta{
									Name: "default",
								},
								Spec: capa.AWSClusterRoleIdentitySpec{
									AWSRoleSpec: capa.AWSRoleSpec{
										RoleArn: "arn:aws:iam::123456789012:role/test-role",
									},
								},
							}
							err = k8sClient.Create(ctx, awsClusterRoleIdentity)
							Expect(err).To(SatisfyAny(
								BeNil(),
								MatchError(ContainSubstring("already exists")),
							))
						})

						When("the bootstrap secret referenced in the dataSecretName field does not exist", func() {
							It("returns an error", func() {
								Expect(reconcileErr).To(MatchError(ContainSubstring("failed to get bootstrap secret in MachinePool.spec.template.spec.bootstrap.dataSecretName")))
							})
						})
						When("the bootstrap secret exists but it does not contain the 'value' key", func() {
							BeforeEach(func() {
								bootstrapSecret := &v1.Secret{
									ObjectMeta: ctrl.ObjectMeta{
										Namespace: namespace,
										Name:      DataSecretName,
									},
									Data: map[string][]byte{"not-what-we-expect": capiBootstrapSecretContent},
								}
								err := k8sClient.Create(ctx, bootstrapSecret)
								Expect(err).NotTo(HaveOccurred())
							})
							It("returns an error", func() {
								Expect(reconcileErr).To(MatchError(errors.New("error retrieving bootstrap data: secret value key is missing")))
							})
						})
						When("the bootstrap secret does exist with the right format", func() {
							BeforeEach(func() {
								bootstrapSecret := &v1.Secret{
									ObjectMeta: ctrl.ObjectMeta{
										Namespace: namespace,
										Name:      DataSecretName,
									},
									Data: map[string][]byte{"value": capiBootstrapSecretContent},
								}
								err := k8sClient.Create(ctx, bootstrapSecret)
								Expect(err).NotTo(HaveOccurred())
							})
							It("creates karpenter EC2NodeClass object in workload cluster", func() {
								Expect(reconcileErr).NotTo(HaveOccurred())

								ec2nodeclassList := &unstructured.UnstructuredList{}
								ec2nodeclassList.SetGroupVersionKind(schema.GroupVersionKind{
									Group:   controllers.EC2NodeClassAPIGroup,
									Kind:    "EC2NodeClassList",
									Version: "v1",
								})

								err := k8sClient.List(ctx, ec2nodeclassList)
								Expect(err).NotTo(HaveOccurred())
								Expect(ec2nodeclassList.Items).To(HaveLen(1))
								Expect(ec2nodeclassList.Items[0].GetName()).To(Equal(KarpenterMachinePoolName))

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "userData").To(Equal(fmt.Sprintf("{\"ignition\":{\"config\":{\"merge\":[{\"source\":\"s3://%s/karpenter-machine-pool/%s\",\"verification\":{}}],\"replace\":{\"verification\":{}}},\"proxy\":{},\"security\":{\"tls\":{}},\"timeouts\":{},\"version\":\"3.4.0\"},\"kernelArguments\":{},\"passwd\":{},\"storage\":{},\"systemd\":{}}", AWSClusterBucketName, KarpenterMachinePoolName)))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "instanceProfile").To(Equal(KarpenterNodesInstanceProfile))
								_, found, err := unstructured.NestedFieldNoCopy(ec2nodeclassList.Items[0].Object, "spec", "instanceStorePolicy")
								Expect(err).NotTo(HaveOccurred())
								Expect(found).To(BeFalse(), "expected no instanceStorePolicy when the KarpenterMachinePool does not set one")
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "tags").
									To(HaveKeyWithValue("additional-tag-for-all-resources", "custom-tag"))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "tags").
									To(HaveKeyWithValue("one-tag", "only-for-karpenter"))

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "blockDeviceMappings").To(HaveLen(1))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "blockDeviceMappings").To(
									ContainElement( // slice matcher: at least one element matches
										gstruct.MatchAllKeys(gstruct.Keys{ // map matcher: all these keys must match exactly
											"deviceName": Equal("/dev/xvda"),
											"rootVolume": BeTrue(),
											"ebs": gstruct.MatchAllKeys(gstruct.Keys{
												"deleteOnTermination": BeTrue(),
												"volumeSize":          Equal("8Gi"),
												"volumeType":          Equal("gp3"),
											}),
										}),
									),
								)

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "metadataOptions").
									To(HaveKeyWithValue("httpTokens", "required"))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "metadataOptions").
									To(HaveKeyWithValue("httpPutResponseHopLimit", int64(5)))

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "amiSelectorTerms").To(HaveLen(1))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "amiSelectorTerms").To(
									ContainElement( // slice matcher: at least one element matches
										gstruct.MatchAllKeys(gstruct.Keys{ // map matcher: all these keys must match exactly
											"name":  Equal(AMIName),
											"owner": Equal(AMIOwner),
										}),
									),
								)

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "securityGroupSelectorTerms").To(HaveLen(1))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "securityGroupSelectorTerms").To(
									ConsistOf(
										gstruct.MatchAllKeys(gstruct.Keys{
											// the top-level map has a single "tags" field,
											// whose value itself must be a map containing our SG name → value
											"tags": gstruct.MatchAllKeys(gstruct.Keys{
												"my-target-sg": Equal("is-this"),
											}),
										}),
									),
								)

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "subnetSelectorTerms").To(HaveLen(1))
								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "subnetSelectorTerms").To(
									ConsistOf(
										gstruct.MatchAllKeys(gstruct.Keys{
											"tags": gstruct.MatchAllKeys(gstruct.Keys{
												"my-target-subnet": Equal("is-that"),
											}),
										}),
									),
								)

								ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "kubelet").To(
									gstruct.MatchAllKeys(gstruct.Keys{
										"maxPods": BeEquivalentTo(110),
										"systemReserved": gstruct.MatchAllKeys(gstruct.Keys{
											"cpu":    Equal("100m"),
											"memory": Equal("256Mi"),
										}),
										"kubeReserved": gstruct.MatchAllKeys(gstruct.Keys{
											"cpu":    Equal("200m"),
											"memory": Equal("512Mi"),
										}),
										"evictionHard": gstruct.MatchAllKeys(gstruct.Keys{
											"memory.available": Equal("200Mi"),
										}),
									}),
								)
							})
							When("the KarpenterMachinePool belongs to a newer CAPA release", func() {
								BeforeEach(func() {
									setKarpenterMachinePoolReleaseLabel(ctx, ptr.To("37.1.0"))
								})
								It("passes the KarpenterMachinePool's kubelet configuration to the EC2NodeClass", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())
									ExpectUnstructured(getEC2NodeClass(ctx), "spec", "kubelet", "maxPods").To(BeEquivalentTo(110))
								})
							})
							When("the KarpenterMachinePool belongs to a CAPA release before v37.0.0", func() {
								BeforeEach(func() {
									setKarpenterMachinePoolReleaseLabel(ctx, ptr.To("36.3.0"))
								})
								It("keeps the hardcoded kubelet configuration on the EC2NodeClass", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())
									ExpectUnstructured(getEC2NodeClass(ctx), "spec", "kubelet").To(matchLegacyKubelet())
								})
							})
							When("the KarpenterMachinePool has no release label", func() {
								BeforeEach(func() {
									setKarpenterMachinePoolReleaseLabel(ctx, nil)
								})
								It("keeps the hardcoded kubelet configuration on the EC2NodeClass", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())
									ExpectUnstructured(getEC2NodeClass(ctx), "spec", "kubelet").To(matchLegacyKubelet())
								})
							})
							When("the KarpenterMachinePool has an invalid release label", func() {
								BeforeEach(func() {
									setKarpenterMachinePoolReleaseLabel(ctx, ptr.To("not-a-version"))
								})
								It("keeps the hardcoded kubelet configuration on the EC2NodeClass", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())
									ExpectUnstructured(getEC2NodeClass(ctx), "spec", "kubelet").To(matchLegacyKubelet())
								})
							})
							When("the KarpenterMachinePool sets an instance store policy", func() {
								BeforeEach(func() {
									karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
									err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, karpenterMachinePool)
									Expect(err).NotTo(HaveOccurred())

									instanceStorePolicy := karpenterinfra.InstanceStorePolicyRAID0
									karpenterMachinePool.Spec.EC2NodeClass.InstanceStorePolicy = &instanceStorePolicy
									err = k8sClient.Update(ctx, karpenterMachinePool)
									Expect(err).NotTo(HaveOccurred())
								})
								It("sets the instance store policy on the EC2NodeClass", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())

									ec2NodeClass := &unstructured.Unstructured{}
									ec2NodeClass.SetGroupVersionKind(schema.GroupVersionKind{
										Group:   controllers.EC2NodeClassAPIGroup,
										Kind:    "EC2NodeClass",
										Version: "v1",
									})
									err := k8sClient.Get(ctx, types.NamespacedName{Name: KarpenterMachinePoolName}, ec2NodeClass)
									Expect(err).NotTo(HaveOccurred())

									ExpectUnstructured(*ec2NodeClass, "spec", "instanceStorePolicy").To(Equal("RAID0"))
								})
							})
							When("the KarpenterMachinePool sets replicas for a static NodePool", func() {
								BeforeEach(func() {
									karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
									err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, karpenterMachinePool)
									Expect(err).NotTo(HaveOccurred())

									// Karpenter rejects weight and limits other than `nodes` on static NodePools
									replicas := int64(3)
									karpenterMachinePool.Spec.NodePool.Replicas = &replicas
									karpenterMachinePool.Spec.NodePool.Weight = nil
									karpenterMachinePool.Spec.NodePool.Limits = map[v1.ResourceName]resource.Quantity{
										"nodes": resource.MustParse("5"),
									}
									karpenterMachinePool.Spec.NodePool.Disruption.ConsolidationPolicy = karpenterinfra.ConsolidationPolicyBalanced
									err = k8sClient.Update(ctx, karpenterMachinePool)
									Expect(err).NotTo(HaveOccurred())
								})
								It("sets replicas and node limit on the NodePool", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())

									nodePool := &unstructured.Unstructured{}
									nodePool.SetGroupVersionKind(schema.GroupVersionKind{
										Group:   "karpenter.sh",
										Kind:    "NodePool",
										Version: "v1",
									})
									err := k8sClient.Get(ctx, types.NamespacedName{Name: KarpenterMachinePoolName}, nodePool)
									Expect(err).NotTo(HaveOccurred())

									ExpectUnstructured(*nodePool, "spec", "replicas").To(BeEquivalentTo(int64(3)))
									ExpectUnstructured(*nodePool, "spec", "limits").To(Equal(map[string]interface{}{"nodes": "5"}))
									ExpectUnstructured(*nodePool, "spec", "disruption", "consolidationPolicy").To(BeEquivalentTo(karpenterinfra.ConsolidationPolicyBalanced))
									_, found, err := unstructured.NestedFieldNoCopy(nodePool.Object, "spec", "weight")
									Expect(err).NotTo(HaveOccurred())
									Expect(found).To(BeFalse())
								})
							})
							It("creates karpenter NodePool object in workload cluster", func() {
								nodepoolList := &unstructured.UnstructuredList{}
								nodepoolList.SetGroupVersionKind(schema.GroupVersionKind{
									Group:   "karpenter.sh",
									Kind:    "NodePoolList",
									Version: "v1",
								})

								err := k8sClient.List(ctx, nodepoolList)
								Expect(err).NotTo(HaveOccurred())
								Expect(nodepoolList.Items).To(HaveLen(1))
								Expect(nodepoolList.Items[0].GetName()).To(Equal(KarpenterMachinePoolName))

								ExpectUnstructured(nodepoolList.Items[0], "spec", "disruption", "consolidateAfter").To(Equal("30s"))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "disruption", "consolidationPolicy").To(BeEquivalentTo(karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "limits").To(HaveKeyWithValue("cpu", "1"))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "limits").To(HaveKeyWithValue("memory", "1000Mi"))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "weight").To(BeEquivalentTo(int64(1)))
								_, found, err := unstructured.NestedFieldNoCopy(nodepoolList.Items[0].Object, "spec", "replicas")
								Expect(err).NotTo(HaveOccurred())
								Expect(found).To(BeFalse())
								ExpectUnstructured(nodepoolList.Items[0], "spec", "template", "spec", "expireAfter").To(BeEquivalentTo("24h"))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "template", "spec", "terminationGracePeriod").To(BeEquivalentTo("30s"))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "template", "spec", "startupTaints").To(BeEquivalentTo([]interface{}{
									map[string]interface{}{
										"key":    "karpenter.sh/test-startup-taint",
										"value":  "test-taint-value",
										"effect": "NoSchedule",
									},
								}))
								ExpectUnstructured(nodepoolList.Items[0], "spec", "template", "spec", "taints").To(BeEquivalentTo([]interface{}{
									map[string]interface{}{
										"key":    "karpenter.sh/test-taint",
										"value":  "test-taint-value",
										"effect": "NoSchedule",
									},
								}))
							})
							It("adds the finalizer to the KarpenterMachinePool", func() {
								Expect(reconcileErr).NotTo(HaveOccurred())
								updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
								err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
								Expect(err).NotTo(HaveOccurred())
								Expect(updatedKarpenterMachinePool.GetFinalizers()).To(ContainElement(controllers.KarpenterFinalizer))
							})
							It("writes the user data to S3", func() {
								Expect(s3Client.PutCallCount()).To(Equal(1))
								Expect(reconcileErr).NotTo(HaveOccurred())
								_, bucket, path, data := s3Client.PutArgsForCall(0)
								Expect(bucket).To(Equal(AWSClusterBucketName))
								Expect(path).To(Equal(fmt.Sprintf("%s/%s", controllers.S3ObjectPrefix, KarpenterMachinePoolName)))
								Expect(data).To(Equal(capiBootstrapSecretContent))
							})
							It("writes annotation containing bootstrap data hash", func() {
								Expect(reconcileErr).NotTo(HaveOccurred())
								updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
								err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
								Expect(err).NotTo(HaveOccurred())
								Expect(updatedKarpenterMachinePool.Annotations).To(HaveKeyWithValue(controllers.BootstrapDataHashAnnotation, Equal(capiBootstrapSecretHash)))
							})
							When("there are NodeClaim resources in the workload cluster", func() {
								var nodeClaim1, nodeClaim2 *unstructured.Unstructured
								BeforeEach(func() {
									nodeClaim1 = &unstructured.Unstructured{}
									nodeClaim1.Object = map[string]interface{}{
										"metadata": map[string]interface{}{
											"name": fmt.Sprintf("%s-%s-z9y8x", KarpenterMachinePoolName, namespace),
										},
										"spec": map[string]interface{}{
											"nodeClassRef": map[string]interface{}{
												"group": "karpenter.k8s.aws",
												"kind":  "EC2NodeClass",
												"name":  "default",
											},
											"requirements": []interface{}{
												map[string]interface{}{
													"key":      "kubernetes.io/arch",
													"operator": "In",
													"values":   []string{"amd64"},
												},
											},
										},
									}
									nodeClaim1.SetGroupVersionKind(schema.GroupVersionKind{
										Group:   "karpenter.sh",
										Kind:    "NodeClaim",
										Version: "v1",
									})
									nodeClaim1.SetLabels(map[string]string{
										"karpenter.sh/nodepool": KarpenterMachinePoolName,
									})
									err := k8sClient.Create(ctx, nodeClaim1)
									Expect(err).NotTo(HaveOccurred())
									err = unstructured.SetNestedField(nodeClaim1.Object, map[string]interface{}{"providerID": "aws:///us-west-2a/i-1234567890abcdef0"}, "status")
									Expect(err).NotTo(HaveOccurred())
									err = k8sClient.Status().Update(ctx, nodeClaim1)
									Expect(err).NotTo(HaveOccurred())

									nodeClaim2 = &unstructured.Unstructured{}
									nodeClaim2.Object = map[string]interface{}{
										"metadata": map[string]interface{}{
											"name": fmt.Sprintf("%s-%s-m0n1o", KarpenterMachinePoolName, namespace),
										},
										"spec": map[string]interface{}{
											"nodeClassRef": map[string]interface{}{
												"group": "karpenter.k8s.aws",
												"kind":  "EC2NodeClass",
												"name":  "default",
											},
											"requirements": []interface{}{
												map[string]interface{}{
													"key":      "kubernetes.io/arch",
													"operator": "In",
													"values":   []string{"amd64"},
												},
											},
										},
									}
									nodeClaim2.SetGroupVersionKind(schema.GroupVersionKind{
										Group:   "karpenter.sh",
										Kind:    "NodeClaim",
										Version: "v1",
									})
									nodeClaim2.SetLabels(map[string]string{
										"karpenter.sh/nodepool": KarpenterMachinePoolName,
									})
									err = k8sClient.Create(ctx, nodeClaim2)
									Expect(err).NotTo(HaveOccurred())
									err = unstructured.SetNestedField(nodeClaim2.Object, map[string]interface{}{"providerID": "aws:///us-west-2a/i-09876543219fedcba"}, "status")
									Expect(err).NotTo(HaveOccurred())
									err = k8sClient.Status().Update(ctx, nodeClaim2)
									Expect(err).NotTo(HaveOccurred())

									DeferCleanup(func() {
										_ = k8sClient.Delete(ctx, nodeClaim1)
										_ = k8sClient.Delete(ctx, nodeClaim2)
									})
								})
								AfterEach(func() {
									// Clean up cluster-scoped NodeClaim resources
									if nodeClaim1 != nil {
										_ = k8sClient.Delete(ctx, nodeClaim1)
									}
									if nodeClaim2 != nil {
										_ = k8sClient.Delete(ctx, nodeClaim2)
									}
								})
								It("updates the KarpenterMachinePool spec and status accordingly", func() {
									Expect(reconcileErr).NotTo(HaveOccurred())
									updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
									err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
									Expect(err).NotTo(HaveOccurred())

									// Check that the Ready condition is True
									Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("Ready", v1.ConditionTrue, "Ready", ""))
									Expect(updatedKarpenterMachinePool.Status.Ready).To(BeTrue())

									// Check karpenter machine pool spec and status
									Expect(updatedKarpenterMachinePool.Status.Replicas).To(Equal(int32(2)))
									Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).To(ContainElements("aws:///us-west-2a/i-1234567890abcdef0", "aws:///us-west-2a/i-09876543219fedcba"))
								})

								When("there are also NodeClaims belonging to a different NodePool", func() {
									var otherNodeClaim1, otherNodeClaim2, otherNodeClaim3, otherNodeClaim4 *unstructured.Unstructured
									BeforeEach(func() {
										// Create NodeClaims belonging to a different NodePool
										// These should NOT be counted by the KarpenterMachinePool being reconciled
										otherNodePoolName := "other-nodepool"

										otherNodeClaim1 = &unstructured.Unstructured{}
										otherNodeClaim1.Object = map[string]interface{}{
											"metadata": map[string]interface{}{
												"name": fmt.Sprintf("%s-%s-a1b2c", otherNodePoolName, namespace),
											},
											"spec": map[string]interface{}{
												"nodeClassRef": map[string]interface{}{
													"group": "karpenter.k8s.aws",
													"kind":  "EC2NodeClass",
													"name":  otherNodePoolName,
												},
												"requirements": []interface{}{
													map[string]interface{}{
														"key":      "kubernetes.io/arch",
														"operator": "In",
														"values":   []string{"amd64"},
													},
												},
											},
										}
										otherNodeClaim1.SetGroupVersionKind(schema.GroupVersionKind{
											Group:   "karpenter.sh",
											Kind:    "NodeClaim",
											Version: "v1",
										})
										otherNodeClaim1.SetLabels(map[string]string{
											"karpenter.sh/nodepool": otherNodePoolName,
										})
										err := k8sClient.Create(ctx, otherNodeClaim1)
										Expect(err).NotTo(HaveOccurred())
										err = unstructured.SetNestedField(otherNodeClaim1.Object, map[string]interface{}{"providerID": "aws:///us-west-2b/i-other111111111111"}, "status")
										Expect(err).NotTo(HaveOccurred())
										err = k8sClient.Status().Update(ctx, otherNodeClaim1)
										Expect(err).NotTo(HaveOccurred())

										otherNodeClaim2 = &unstructured.Unstructured{}
										otherNodeClaim2.Object = map[string]interface{}{
											"metadata": map[string]interface{}{
												"name": fmt.Sprintf("%s-%s-d3e4f", otherNodePoolName, namespace),
											},
											"spec": map[string]interface{}{
												"nodeClassRef": map[string]interface{}{
													"group": "karpenter.k8s.aws",
													"kind":  "EC2NodeClass",
													"name":  otherNodePoolName,
												},
												"requirements": []interface{}{
													map[string]interface{}{
														"key":      "kubernetes.io/arch",
														"operator": "In",
														"values":   []string{"amd64"},
													},
												},
											},
										}
										otherNodeClaim2.SetGroupVersionKind(schema.GroupVersionKind{
											Group:   "karpenter.sh",
											Kind:    "NodeClaim",
											Version: "v1",
										})
										otherNodeClaim2.SetLabels(map[string]string{
											"karpenter.sh/nodepool": otherNodePoolName,
										})
										err = k8sClient.Create(ctx, otherNodeClaim2)
										Expect(err).NotTo(HaveOccurred())
										err = unstructured.SetNestedField(otherNodeClaim2.Object, map[string]interface{}{"providerID": "aws:///us-west-2b/i-other222222222222"}, "status")
										Expect(err).NotTo(HaveOccurred())
										err = k8sClient.Status().Update(ctx, otherNodeClaim2)
										Expect(err).NotTo(HaveOccurred())

										otherNodeClaim3 = &unstructured.Unstructured{}
										otherNodeClaim3.Object = map[string]interface{}{
											"metadata": map[string]interface{}{
												"name": fmt.Sprintf("%s-%s-g5h6i", otherNodePoolName, namespace),
											},
											"spec": map[string]interface{}{
												"nodeClassRef": map[string]interface{}{
													"group": "karpenter.k8s.aws",
													"kind":  "EC2NodeClass",
													"name":  otherNodePoolName,
												},
												"requirements": []interface{}{
													map[string]interface{}{
														"key":      "kubernetes.io/arch",
														"operator": "In",
														"values":   []string{"amd64"},
													},
												},
											},
										}
										otherNodeClaim3.SetGroupVersionKind(schema.GroupVersionKind{
											Group:   "karpenter.sh",
											Kind:    "NodeClaim",
											Version: "v1",
										})
										otherNodeClaim3.SetLabels(map[string]string{
											"karpenter.sh/nodepool": otherNodePoolName,
										})
										err = k8sClient.Create(ctx, otherNodeClaim3)
										Expect(err).NotTo(HaveOccurred())
										err = unstructured.SetNestedField(otherNodeClaim3.Object, map[string]interface{}{"providerID": "aws:///us-west-2b/i-other333333333333"}, "status")
										Expect(err).NotTo(HaveOccurred())
										err = k8sClient.Status().Update(ctx, otherNodeClaim3)
										Expect(err).NotTo(HaveOccurred())

										otherNodeClaim4 = &unstructured.Unstructured{}
										otherNodeClaim4.Object = map[string]interface{}{
											"metadata": map[string]interface{}{
												"name": fmt.Sprintf("%s-%s-j7k8l", otherNodePoolName, namespace),
											},
											"spec": map[string]interface{}{
												"nodeClassRef": map[string]interface{}{
													"group": "karpenter.k8s.aws",
													"kind":  "EC2NodeClass",
													"name":  otherNodePoolName,
												},
												"requirements": []interface{}{
													map[string]interface{}{
														"key":      "kubernetes.io/arch",
														"operator": "In",
														"values":   []string{"amd64"},
													},
												},
											},
										}
										otherNodeClaim4.SetGroupVersionKind(schema.GroupVersionKind{
											Group:   "karpenter.sh",
											Kind:    "NodeClaim",
											Version: "v1",
										})
										otherNodeClaim4.SetLabels(map[string]string{
											"karpenter.sh/nodepool": otherNodePoolName,
										})
										err = k8sClient.Create(ctx, otherNodeClaim4)
										Expect(err).NotTo(HaveOccurred())
										err = unstructured.SetNestedField(otherNodeClaim4.Object, map[string]interface{}{"providerID": "aws:///us-west-2b/i-other444444444444"}, "status")
										Expect(err).NotTo(HaveOccurred())
										err = k8sClient.Status().Update(ctx, otherNodeClaim4)
										Expect(err).NotTo(HaveOccurred())

										DeferCleanup(func() {
											_ = k8sClient.Delete(ctx, otherNodeClaim1)
											_ = k8sClient.Delete(ctx, otherNodeClaim2)
											_ = k8sClient.Delete(ctx, otherNodeClaim3)
											_ = k8sClient.Delete(ctx, otherNodeClaim4)
										})
									})
									AfterEach(func() {
										// Clean up cluster-scoped NodeClaim resources
										if otherNodeClaim1 != nil {
											_ = k8sClient.Delete(ctx, otherNodeClaim1)
										}
										if otherNodeClaim2 != nil {
											_ = k8sClient.Delete(ctx, otherNodeClaim2)
										}
										if otherNodeClaim3 != nil {
											_ = k8sClient.Delete(ctx, otherNodeClaim3)
										}
										if otherNodeClaim4 != nil {
											_ = k8sClient.Delete(ctx, otherNodeClaim4)
										}
									})

									It("only counts NodeClaims belonging to its own NodePool", func() {
										Expect(reconcileErr).NotTo(HaveOccurred())
										updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
										err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
										Expect(err).NotTo(HaveOccurred())

										// Should only count 2 NodeClaims (belonging to KarpenterMachinePoolName),
										// NOT 6 (2 + 4 from other-nodepool)
										Expect(updatedKarpenterMachinePool.Status.Replicas).To(Equal(int32(2)))
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).To(HaveLen(2))
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).To(ContainElements(
											"aws:///us-west-2a/i-1234567890abcdef0",
											"aws:///us-west-2a/i-09876543219fedcba",
										))
										// Verify it does NOT contain the other NodePool's instances
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).NotTo(ContainElement("aws:///us-west-2b/i-other111111111111"))
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).NotTo(ContainElement("aws:///us-west-2b/i-other222222222222"))
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).NotTo(ContainElement("aws:///us-west-2b/i-other333333333333"))
										Expect(updatedKarpenterMachinePool.Spec.ProviderIDList).NotTo(ContainElement("aws:///us-west-2b/i-other444444444444"))
									})
								})
							})
							When("another controller removed its finalizer after the KarpenterMachinePool was read", func() {
								BeforeEach(func() {
									kmp := &karpenterinfra.KarpenterMachinePool{}
									Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, kmp)).To(Succeed())
									kmp.Finalizers = []string{OtherFinalizer}
									Expect(k8sClient.Update(ctx, kmp)).To(Succeed())

									reconciler = newReconcilerWithStaleRead(s3Client, ec2Client)
								})

								It("returns a conflict and does not add the other finalizer back", func() {
									Expect(k8serrors.IsConflict(reconcileErr)).To(BeTrue(), "expected a conflict, got %v", reconcileErr)

									actual := &karpenterinfra.KarpenterMachinePool{}
									Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, actual)).To(Succeed())
									Expect(actual.Finalizers).To(BeEmpty())
								})
							})
							When("the S3 API returns an error", func() {
								s3apiError := errors.New("some-error")
								BeforeEach(func() {
									s3Client.PutReturns(s3apiError)
								})
								It("returns the error", func() {
									Expect(reconcileErr).To(MatchError(s3apiError))
								})
							})
						})
					})
				})
			})
		})
	})
	When("the KarpenterMachinePool exists with a hash annotation signaling unchanged bootstrap data", func() {
		BeforeEach(func() {
			dataSecretName := DataSecretName
			kubernetesVersion := KubernetesVersion
			machinePool := &clusterv1.MachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ClusterName,
					Template: clusterv1.MachineTemplateSpec{
						ObjectMeta: clusterv1.ObjectMeta{},
						Spec: clusterv1.MachineSpec{
							ClusterName: ClusterName,
							Bootstrap: clusterv1.Bootstrap{
								ConfigRef: clusterv1.ContractVersionedObjectReference{
									APIGroup: "bootstrap.cluster.x-k8s.io",
									Kind:     "KubeadmConfig",
									Name:     fmt.Sprintf("%s-1a2b3c", KarpenterMachinePoolName),
								},
								DataSecretName: &dataSecretName,
							},
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "KarpenterMachinePool",
								Name:     KarpenterMachinePoolName,
							},
							Version: kubernetesVersion,
						},
					},
				},
			}
			err := k8sClient.Create(ctx, machinePool)
			Expect(err).NotTo(HaveOccurred())

			Eventually(komega.Get(machinePool), time.Second*10, time.Millisecond*250).Should(Succeed())

			karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Annotations: map[string]string{
						controllers.BootstrapDataHashAnnotation: capiBootstrapSecretHash,
					},
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cluster.x-k8s.io/v1beta1",
							Kind:       "MachinePool",
							Name:       KarpenterMachinePoolName,
							UID:        machinePool.GetUID(),
						},
					},
				},
				Spec: karpenterinfra.KarpenterMachinePoolSpec{
					EC2NodeClass: &karpenterinfra.EC2NodeClassSpec{
						AMISelectorTerms: []karpenterinfra.AMISelectorTerm{
							{
								Name:  AMIName,
								Owner: AMIOwner,
							},
						},
						InstanceProfile: &instanceProfile,
						SecurityGroupSelectorTerms: []karpenterinfra.SecurityGroupSelectorTerm{
							{
								Tags: map[string]string{"my-target-sg": "is-this"},
							},
						},
						SubnetSelectorTerms: []karpenterinfra.SubnetSelectorTerm{
							{
								Tags: map[string]string{"my-target-subnet": "is-that"},
							},
						},
					},
					NodePool: &karpenterinfra.NodePoolSpec{
						Template: karpenterinfra.NodeClaimTemplate{
							Spec: karpenterinfra.NodeClaimTemplateSpec{
								Requirements: []karpenterinfra.NodeSelectorRequirementWithMinValues{
									{
										NodeSelectorRequirement: v1.NodeSelectorRequirement{
											Key:      "kubernetes.io/os",
											Operator: v1.NodeSelectorOpIn,
											Values:   []string{"linux"},
										},
									},
								},
							},
						},
						Disruption: karpenterinfra.Disruption{
							ConsolidateAfter:    karpenterinfra.MustParseNillableDuration("30s"),
							ConsolidationPolicy: karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized,
						},
					},
				},
			}
			err = k8sClient.Create(ctx, karpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())

			kubeadmControlPlane := &unstructured.Unstructured{}
			kubeadmControlPlane.Object = map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":      ClusterName,
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"kubeadmConfigSpec": map[string]interface{}{},
					"machineTemplate": map[string]interface{}{
						"infrastructureRef": map[string]interface{}{},
					},
					"version": KubernetesVersion,
				},
			}
			kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "controlplane.cluster.x-k8s.io",
				Kind:    "KubeadmControlPlane",
				Version: "v1beta1",
			})
			err = k8sClient.Create(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())
			err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": KubernetesVersion}, "status")
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())

			cluster := &clusterv1.Cluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "controlplane.cluster.x-k8s.io",
						Kind:     "KubeadmControlPlane",
						Name:     ClusterName,
					},
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "infrastructure.cluster.x-k8s.io",
						Kind:     "AWSCluster",
						Name:     ClusterName,
					},
				},
			}
			err = k8sClient.Create(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			clusterKubeconfigSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-kubeconfig", ClusterName),
				},
			}
			err = k8sClient.Create(ctx, clusterKubeconfigSecret)
			Expect(err).NotTo(HaveOccurred())

			awsCluster := &capa.AWSCluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
				},
				Spec: capa.AWSClusterSpec{
					IdentityRef: &capa.AWSIdentityReference{
						Name: "default",
						Kind: capa.ClusterRoleIdentityKind,
					},
					S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
				},
			}
			err = k8sClient.Create(ctx, awsCluster)
			Expect(err).NotTo(HaveOccurred())

			awsClusterRoleIdentity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default",
				},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{
						RoleArn: "arn:aws:iam::123456789012:role/test-role",
					},
				},
			}
			err = k8sClient.Create(ctx, awsClusterRoleIdentity)
			Expect(err).To(SatisfyAny(
				BeNil(),
				MatchError(ContainSubstring("already exists")),
			))

			bootstrapSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      DataSecretName,
				},
				Data: map[string][]byte{"value": capiBootstrapSecretContent},
			}
			err = k8sClient.Create(ctx, bootstrapSecret)
			Expect(err).NotTo(HaveOccurred())
		})
		It("doesn't write the user data to S3 again", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())
			Expect(s3Client.PutCallCount()).To(Equal(0))
		})
	})

	When("creating the NodePool fails", func() {
		BeforeEach(func() {
			dataSecretName = DataSecretName
			kubernetesVersion := KubernetesVersion
			machinePool := &clusterv1.MachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ClusterName,
					Template: clusterv1.MachineTemplateSpec{
						Spec: clusterv1.MachineSpec{
							ClusterName: ClusterName,
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "KarpenterMachinePool",
								Name:     KarpenterMachinePoolName,
							},
							Version: kubernetesVersion,
							Bootstrap: clusterv1.Bootstrap{
								DataSecretName: &dataSecretName,
							},
						},
					},
				},
			}
			err := k8sClient.Create(ctx, machinePool)
			Expect(err).NotTo(HaveOccurred())

			// Get the created machinePool to access its UID
			err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, machinePool)
			Expect(err).NotTo(HaveOccurred())

			deviceName := "/dev/xvda"
			volumeType := "gp3"
			deleteOnTermination := true
			volumeSize, _ := resource.ParseQuantity("8Gi")
			kmp := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cluster.x-k8s.io/v1beta1",
							Kind:       "MachinePool",
							Name:       KarpenterMachinePoolName,
							UID:        machinePool.UID,
						},
					},
				},
				Spec: karpenterinfra.KarpenterMachinePoolSpec{
					EC2NodeClass: &karpenterinfra.EC2NodeClassSpec{
						InstanceProfile: &instanceProfile,
						AMISelectorTerms: []karpenterinfra.AMISelectorTerm{
							{
								Alias: "al2@latest",
							},
						},
						BlockDeviceMappings: []*karpenterinfra.BlockDeviceMapping{
							{
								DeviceName: &deviceName,
								RootVolume: true,
								EBS: &karpenterinfra.BlockDevice{
									VolumeSize:          &volumeSize,
									VolumeType:          &volumeType,
									DeleteOnTermination: &deleteOnTermination,
								},
							},
						},
						SecurityGroupSelectorTerms: []karpenterinfra.SecurityGroupSelectorTerm{
							{
								Tags: map[string]string{"Name": "foo"},
							},
						},
						SubnetSelectorTerms: []karpenterinfra.SubnetSelectorTerm{
							{
								Tags: map[string]string{"Name": "foo"},
							},
						},
						Tags: map[string]string{
							"one-tag": "only-for-karpenter",
						},
					},
					// NodePool spec omitted to focus on testing condition persistence
					// NodePool: nil,
				},
			}
			err = k8sClient.Create(ctx, kmp)
			Expect(err).NotTo(HaveOccurred())

			// Create Cluster resource
			cluster := &clusterv1.Cluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "controlplane.cluster.x-k8s.io",
						Kind:     "KubeadmControlPlane",
						Name:     ClusterName,
					},
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "infrastructure.cluster.x-k8s.io",
						Kind:     "AWSCluster",
						Name:     ClusterName,
					},
				},
			}
			err = k8sClient.Create(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			// Create AWSCluster resource
			awsCluster := &capa.AWSCluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
				},
				Spec: capa.AWSClusterSpec{
					AdditionalTags: map[string]string{
						"additional-tag-for-all-resources": "custom-tag",
					},
					IdentityRef: &capa.AWSIdentityReference{
						Name: "default",
						Kind: capa.ClusterRoleIdentityKind,
					},
					Region:   AWSRegion,
					S3Bucket: &capa.S3Bucket{Name: AWSClusterBucketName},
				},
			}
			err = k8sClient.Create(ctx, awsCluster)
			Expect(err).NotTo(HaveOccurred())

			// Create AWSClusterRoleIdentity resource
			awsClusterRoleIdentity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default",
				},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{
						RoleArn: "arn:aws:iam::123456789012:role/test-role",
					},
				},
			}
			err = k8sClient.Create(ctx, awsClusterRoleIdentity)
			Expect(err).To(SatisfyAny(
				BeNil(),
				MatchError(ContainSubstring("already exists")),
			))

			// Create bootstrap secret for successful reconciliation
			bootstrapSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      DataSecretName,
				},
				Data: map[string][]byte{"value": capiBootstrapSecretContent},
			}
			err = k8sClient.Create(ctx, bootstrapSecret)
			Expect(err).NotTo(HaveOccurred())

			// Create control plane with same version as machine pool for successful version skew validation
			kubeadmControlPlane := &unstructured.Unstructured{}
			kubeadmControlPlane.Object = map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":      ClusterName,
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"kubeadmConfigSpec": map[string]interface{}{},
					"machineTemplate": map[string]interface{}{
						"infrastructureRef": map[string]interface{}{},
					},
					"version": KubernetesVersion,
				},
			}
			kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "controlplane.cluster.x-k8s.io",
				Kind:    "KubeadmControlPlane",
				Version: "v1beta1",
			})
			err = k8sClient.Create(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())
			err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": KubernetesVersion}, "status")
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())

			reconcileResult, reconcileErr = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
				},
			})
		})

		It("updates conditions even when reconciliation fails", func() {
			Expect(reconcileErr).To(HaveOccurred())
			Expect(reconcileErr.Error()).To(ContainSubstring("failed to create or update NodePool"))

			// Get the updated KarpenterMachinePool
			updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())

			// This condition should be properly persisted even though reconciliation failed
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("EC2NodeClassCreated", v1.ConditionTrue, "EC2NodeClassCreated", ""))

			// Version skew should be valid since we use the same version
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("VersionSkewPolicySatisfied", v1.ConditionTrue, "VersionSkewValid", ""))

			// NodePoolCreated should be False since creation failed
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("NodePoolCreated", v1.ConditionFalse, "NodePoolCreationFailed", "failed to create or update NodePool"))
		})
	})

	When("version skew validation fails (node pool version newer than control plane)", func() {
		var controlPlaneVersion = "v1.29.0"
		var nodePoolVersion = "v1.30.0" // Newer than control plane - should violate version skew policy

		BeforeEach(func() {
			dataSecretName = DataSecretName
			machinePool := &clusterv1.MachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ClusterName,
					Template: clusterv1.MachineTemplateSpec{
						ObjectMeta: clusterv1.ObjectMeta{},
						Spec: clusterv1.MachineSpec{
							ClusterName: ClusterName,
							Bootstrap: clusterv1.Bootstrap{
								ConfigRef: clusterv1.ContractVersionedObjectReference{
									APIGroup: "bootstrap.cluster.x-k8s.io",
									Kind:     "KubeadmConfig",
									Name:     fmt.Sprintf("%s-1a2b3c", KarpenterMachinePoolName),
								},
								DataSecretName: &dataSecretName,
							},
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "KarpenterMachinePool",
								Name:     KarpenterMachinePoolName,
							},
							Version: nodePoolVersion, // Newer version than control plane
						},
					},
				},
			}
			err := k8sClient.Create(ctx, machinePool)
			Expect(err).NotTo(HaveOccurred())

			cluster := &clusterv1.Cluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "controlplane.cluster.x-k8s.io",
						Kind:     "KubeadmControlPlane",
						Name:     ClusterName,
					},
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "infrastructure.cluster.x-k8s.io",
						Kind:     "AWSCluster",
						Name:     ClusterName,
					},
				},
			}
			err = k8sClient.Create(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			// Create control plane with OLDER version than node pool
			kubeadmControlPlane := &unstructured.Unstructured{}
			kubeadmControlPlane.Object = map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":      ClusterName,
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"kubeadmConfigSpec": map[string]interface{}{},
					"machineTemplate": map[string]interface{}{
						"infrastructureRef": map[string]interface{}{},
					},
					"version": "v1.21.2", // Irrelevant for this test
				},
			}
			kubeadmControlPlane.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "controlplane.cluster.x-k8s.io",
				Kind:    "KubeadmControlPlane",
				Version: "v1beta1",
			})
			err = k8sClient.Create(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())

			// Set control plane status with OLDER version than node pool
			err = unstructured.SetNestedField(kubeadmControlPlane.Object, map[string]interface{}{"version": controlPlaneVersion}, "status")
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Status().Update(ctx, kubeadmControlPlane)
			Expect(err).NotTo(HaveOccurred())

			awsCluster := &capa.AWSCluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: capa.AWSClusterSpec{
					Region: AWSRegion,
					S3Bucket: &capa.S3Bucket{
						Name: AWSClusterBucketName,
					},
					IdentityRef: &capa.AWSIdentityReference{
						Kind: "AWSClusterRoleIdentity",
						Name: "aws-cluster-role-identity",
					},
					AdditionalTags: map[string]string{
						"additional-tag-for-all-resources": "custom-tag",
					},
				},
			}
			err = k8sClient.Create(ctx, awsCluster)
			Expect(err).NotTo(HaveOccurred())

			awsClusterRoleIdentity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: ctrl.ObjectMeta{
					Name: "aws-cluster-role-identity",
				},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{
						RoleArn: "arn:aws:iam::123456789012:role/test-role",
					},
				},
			}
			err = k8sClient.Create(ctx, awsClusterRoleIdentity)
			Expect(err).To(SatisfyAny(
				BeNil(),
				MatchError(ContainSubstring("already exists")),
			))

			// Create bootstrap secret
			bootstrapSecret := &v1.Secret{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      DataSecretName,
				},
				Data: map[string][]byte{"value": capiBootstrapSecretContent},
			}
			err = k8sClient.Create(ctx, bootstrapSecret)
			Expect(err).NotTo(HaveOccurred())

			karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cluster.x-k8s.io/v1beta1",
							Kind:       "MachinePool",
							Name:       KarpenterMachinePoolName,
							UID:        machinePool.GetUID(),
						},
					},
				},
				Spec: karpenterinfra.KarpenterMachinePoolSpec{},
			}
			err = k8sClient.Create(ctx, karpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns a version skew error", func() {
			Expect(reconcileResult.RequeueAfter).To(Equal(60 * time.Second))
		})

		It("persists the version skew conditions to the Kubernetes API", func() {
			// This test verifies that conditions ARE saved even when errors occur
			updatedKarpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, updatedKarpenterMachinePool)
			Expect(err).NotTo(HaveOccurred())

			// Verify that version skew condition was persisted with the correct state
			// Expect(versionSkewCondition.Message).To(ContainSubstring("control plane version v1.29.0 is older than node pool version v1.30.0"))
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("VersionSkewPolicySatisfied", v1.ConditionFalse, "VersionSkewBlocked", "Version skew policy violation: control plane version v1.29.0 is older than node pool version v1.30.0"))

			// Verify that EC2NodeClass condition was persisted with error state
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("EC2NodeClassCreated", v1.ConditionFalse, "VersionSkewBlocked", "Version skew policy violation: control plane version v1.29.0 is older than node pool version v1.30.0"))

			// Verify that NodePool condition was persisted with error state
			Expect(updatedKarpenterMachinePool.Status.Conditions).To(HaveCondition("NodePoolCreated", v1.ConditionFalse, "VersionSkewBlocked", "Version skew policy violation: control plane version v1.29.0 is older than node pool version v1.30.0"))
		})
	})

	When("the owner Cluster is an EKS cluster", func() {
		var roleIdentityName string

		BeforeEach(func() {
			Expect(eks.AddToScheme(scheme.Scheme)).To(Succeed())

			roleIdentityName = fmt.Sprintf("eks-identity-%s", namespace)
			roleIdentity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: roleIdentityName},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{
						RoleArn: "arn:aws:iam::123456789012:role/test-role",
					},
				},
			}
			Expect(k8sClient.Create(ctx, roleIdentity)).To(Succeed())

			cluster := &clusterv1.Cluster{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "controlplane.cluster.x-k8s.io",
						Kind:     "AWSManagedControlPlane",
						Name:     ClusterName,
					},
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "infrastructure.cluster.x-k8s.io",
						Kind:     "AWSManagedCluster",
						Name:     ClusterName,
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			version := KubernetesVersion
			managedControlPlane := &eks.AWSManagedControlPlane{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      ClusterName,
				},
				Spec: eks.AWSManagedControlPlaneSpec{
					EKSClusterName: ClusterName,
					IdentityRef: &capa.AWSIdentityReference{
						Name: roleIdentityName,
						Kind: capa.ClusterRoleIdentityKind,
					},
					Region: AWSRegion,
					AdditionalTags: capa.Tags{
						"additional-tag-for-all-resources": "custom-tag",
					},
				},
			}
			Expect(k8sClient.Create(ctx, managedControlPlane)).To(Succeed())
			managedControlPlane.Status.Version = &version
			Expect(k8sClient.Status().Update(ctx, managedControlPlane)).To(Succeed())

			// cluster-eks renders an empty dataSecretName because EKS nodes never get a KubeadmConfig
			emptyDataSecretName := ""
			machinePool := &clusterv1.MachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ClusterName,
					Template: clusterv1.MachineTemplateSpec{
						Spec: clusterv1.MachineSpec{
							ClusterName: ClusterName,
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Kind:     "KarpenterMachinePool",
								Name:     KarpenterMachinePoolName,
							},
							Bootstrap: clusterv1.Bootstrap{
								DataSecretName: &emptyDataSecretName,
							},
							Version: version,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, machinePool)).To(Succeed())

			alias := "al2023@latest"
			karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{
				ObjectMeta: ctrl.ObjectMeta{
					Namespace: namespace,
					Name:      KarpenterMachinePoolName,
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: ClusterName,
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cluster.x-k8s.io/v1beta1",
							Kind:       "MachinePool",
							Name:       KarpenterMachinePoolName,
							UID:        machinePool.GetUID(),
						},
					},
				},
				Spec: karpenterinfra.KarpenterMachinePoolSpec{
					EC2NodeClass: &karpenterinfra.EC2NodeClassSpec{
						AMISelectorTerms: []karpenterinfra.AMISelectorTerm{
							{Alias: alias},
						},
						InstanceProfile: &instanceProfile,
						SecurityGroupSelectorTerms: []karpenterinfra.SecurityGroupSelectorTerm{
							{Tags: map[string]string{"aws:eks:cluster-name": ClusterName}},
						},
						SubnetSelectorTerms: []karpenterinfra.SubnetSelectorTerm{
							{Tags: map[string]string{"karpenter.sh/discovery": ClusterName}},
						},
						Kubelet: &karpenterinfra.KubeletConfiguration{
							MaxPods: ptr.To(int32(110)),
						},
					},
					NodePool: &karpenterinfra.NodePoolSpec{
						Template: karpenterinfra.NodeClaimTemplate{
							Spec: karpenterinfra.NodeClaimTemplateSpec{
								Requirements: []karpenterinfra.NodeSelectorRequirementWithMinValues{
									{
										NodeSelectorRequirement: v1.NodeSelectorRequirement{
											Key:      "kubernetes.io/os",
											Operator: v1.NodeSelectorOpIn,
											Values:   []string{"linux"},
										},
									},
								},
								StartupTaints: []v1.Taint{
									{
										Key:    "node.cilium.io/agent-not-ready",
										Value:  "true",
										Effect: v1.TaintEffectNoExecute,
									},
								},
							},
						},
						Disruption: karpenterinfra.Disruption{
							ConsolidateAfter:    karpenterinfra.MustParseNillableDuration("30s"),
							ConsolidationPolicy: karpenterinfra.ConsolidationPolicyWhenEmptyOrUnderutilized,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, karpenterMachinePool)).To(Succeed())
		})

		AfterEach(func() {
			roleIdentity := &capa.AWSClusterRoleIdentity{ObjectMeta: metav1.ObjectMeta{Name: roleIdentityName}}
			_ = k8sClient.Delete(ctx, roleIdentity)
		})

		It("reconciles without an AWSCluster or an S3 bucket", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())
		})

		It("lets karpenter render the node userdata from the AL2023 family", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())

			ec2nodeclassList := &unstructured.UnstructuredList{}
			ec2nodeclassList.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   controllers.EC2NodeClassAPIGroup,
				Kind:    "EC2NodeClassList",
				Version: "v1",
			})

			Expect(k8sClient.List(ctx, ec2nodeclassList)).To(Succeed())
			Expect(ec2nodeclassList.Items).To(HaveLen(1))

			ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "amiFamily").To(Equal("AL2023"))
			ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "amiSelectorTerms").To(
				ConsistOf(
					gstruct.MatchAllKeys(gstruct.Keys{
						"alias": Equal("al2023@latest"),
					}),
				),
			)
			ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "tags").
				To(HaveKeyWithValue("additional-tag-for-all-resources", "custom-tag"))

			_, found, err := unstructured.NestedString(ec2nodeclassList.Items[0].Object, "spec", "userData")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("carries maxPods to the EC2NodeClass", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())

			ec2nodeclassList := &unstructured.UnstructuredList{}
			ec2nodeclassList.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   controllers.EC2NodeClassAPIGroup,
				Kind:    "EC2NodeClassList",
				Version: "v1",
			})

			Expect(k8sClient.List(ctx, ec2nodeclassList)).To(Succeed())
			Expect(ec2nodeclassList.Items).To(HaveLen(1))

			ExpectUnstructured(ec2nodeclassList.Items[0], "spec", "kubelet", "maxPods").To(BeEquivalentTo(110))
		})

		When("the KarpenterMachinePool belongs to a CAPA release before v37.0.0", func() {
			BeforeEach(func() {
				setKarpenterMachinePoolReleaseLabel(ctx, ptr.To("36.3.0"))
			})

			It("still passes the KarpenterMachinePool's kubelet configuration to the EC2NodeClass", func() {
				Expect(reconcileErr).NotTo(HaveOccurred())
				ExpectUnstructured(getEC2NodeClass(ctx), "spec", "kubelet").To(
					gstruct.MatchAllKeys(gstruct.Keys{
						"maxPods": BeEquivalentTo(110),
					}),
				)
			})
		})

		When("the KarpenterMachinePool sets no kubelet configuration", func() {
			BeforeEach(func() {
				karpenterMachinePool := &karpenterinfra.KarpenterMachinePool{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, karpenterMachinePool)).To(Succeed())
				karpenterMachinePool.Spec.EC2NodeClass.Kubelet = nil
				Expect(k8sClient.Update(ctx, karpenterMachinePool)).To(Succeed())
			})

			It("does not set a kubelet configuration on the EC2NodeClass", func() {
				Expect(reconcileErr).NotTo(HaveOccurred())

				ec2nodeclassList := &unstructured.UnstructuredList{}
				ec2nodeclassList.SetGroupVersionKind(schema.GroupVersionKind{
					Group:   controllers.EC2NodeClassAPIGroup,
					Kind:    "EC2NodeClassList",
					Version: "v1",
				})

				Expect(k8sClient.List(ctx, ec2nodeclassList)).To(Succeed())
				Expect(ec2nodeclassList.Items).To(HaveLen(1))

				_, found, err := unstructured.NestedFieldNoCopy(ec2nodeclassList.Items[0].Object, "spec", "kubelet")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeFalse(), "expected no kubelet configuration when the KarpenterMachinePool sets none")
			})
		})

		It("does not write any bootstrap data to S3", func() {
			Expect(reconcileErr).NotTo(HaveOccurred())
			Expect(s3Client.PutCallCount()).To(BeZero())
		})

		When("the MachinePool has a bootstrap config, like Flatcar pools with an EKSConfig", func() {
			const eksBucketName = "eks-cluster-bucket"
			eksBootstrapContent := []byte(`{"ignition":{"version":"3.4.0"}}`)
			var dataSecretName string

			BeforeEach(func() {
				dataSecretName = fmt.Sprintf("%s-flatcar", KarpenterMachinePoolName)

				machinePool := &clusterv1.MachinePool{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, machinePool)).To(Succeed())
				machinePool.Spec.Template.Spec.Bootstrap = clusterv1.Bootstrap{
					ConfigRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "bootstrap.cluster.x-k8s.io",
						Kind:     "EKSConfig",
						Name:     dataSecretName,
					},
				}
				Expect(k8sClient.Update(ctx, machinePool)).To(Succeed())
			})

			When("the AWSManagedControlPlane has no S3 bucket", func() {
				It("returns an error", func() {
					Expect(reconcileErr).To(MatchError(ContainSubstring("AWSManagedControlPlane.spec.s3Bucket")))
				})
			})

			When("the AWSManagedControlPlane has an S3 bucket", func() {
				BeforeEach(func() {
					setAWSManagedControlPlaneS3Bucket(ctx, namespace, ClusterName, eksBucketName)
				})

				It("waits for the bootstrap data secret", func() {
					Expect(reconcileErr).NotTo(HaveOccurred())
					Expect(reconcileResult.RequeueAfter).NotTo(BeZero())
					Expect(s3Client.PutCallCount()).To(BeZero())
				})

				When("the bootstrap data secret exists", func() {
					BeforeEach(func() {
						bootstrapSecret := &v1.Secret{
							ObjectMeta: ctrl.ObjectMeta{Namespace: namespace, Name: dataSecretName},
							Data:       map[string][]byte{"value": eksBootstrapContent, "format": []byte("ignition")},
						}
						Expect(k8sClient.Create(ctx, bootstrapSecret)).To(Succeed())

						machinePool := &clusterv1.MachinePool{}
						Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KarpenterMachinePoolName}, machinePool)).To(Succeed())
						machinePool.Spec.Template.Spec.Bootstrap.DataSecretName = &dataSecretName
						Expect(k8sClient.Update(ctx, machinePool)).To(Succeed())
					})

					It("writes the bootstrap data to the cluster bucket", func() {
						Expect(reconcileErr).NotTo(HaveOccurred())
						Expect(s3Client.PutCallCount()).To(Equal(1))
						_, bucket, key, data := s3Client.PutArgsForCall(0)
						Expect(bucket).To(Equal(eksBucketName))
						Expect(key).To(Equal(fmt.Sprintf("%s/%s", controllers.S3ObjectPrefix, KarpenterMachinePoolName)))
						Expect(data).To(Equal(eksBootstrapContent))
					})

					It("gives the EC2NodeClass the Custom AMI family and an Ignition stub", func() {
						Expect(reconcileErr).NotTo(HaveOccurred())
						ec2NodeClass := getEC2NodeClass(ctx)
						ExpectUnstructured(ec2NodeClass, "spec", "amiFamily").To(Equal("Custom"))
						ExpectUnstructured(ec2NodeClass, "spec", "userData").To(ContainSubstring(
							fmt.Sprintf(`"source":"s3://%s/karpenter-machine-pool/%s"`, eksBucketName, KarpenterMachinePoolName)))
						ExpectUnstructured(ec2NodeClass, "spec", "kubelet", "maxPods").To(BeEquivalentTo(110))
					})
				})
			})
		})
	})
})

// setAWSManagedControlPlaneS3Bucket sets AWSManagedControlPlane.spec.s3Bucket.name. The field is
// newer than the CAPA CRDs the tests install, so the CRD schema gets it first.
func setAWSManagedControlPlaneS3Bucket(ctx context.Context, namespace, name, bucketName string) {
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	Eventually(func() error {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "awsmanagedcontrolplanes.controlplane.cluster.x-k8s.io"}, crd); err != nil {
			return err
		}
		versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
		if err != nil {
			return err
		}
		for i := range versions {
			version := versions[i].(map[string]interface{})
			if version["name"] != "v1beta2" {
				continue
			}
			if err := unstructured.SetNestedField(version, map[string]interface{}{
				"type":                                 "object",
				"x-kubernetes-preserve-unknown-fields": true,
			}, "schema", "openAPIV3Schema", "properties", "spec", "properties", "s3Bucket"); err != nil {
				return err
			}
		}
		if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
			return err
		}
		return k8sClient.Update(ctx, crd)
	}).Should(Succeed())

	// The API server applies the new schema asynchronously, so retry until the field is kept.
	Eventually(func(g Gomega) {
		controlPlane := &unstructured.Unstructured{}
		controlPlane.SetGroupVersionKind(eks.GroupVersion.WithKind("AWSManagedControlPlane"))
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, controlPlane)).To(Succeed())
		g.Expect(unstructured.SetNestedField(controlPlane.Object, bucketName, "spec", "s3Bucket", "name")).To(Succeed())
		g.Expect(k8sClient.Update(ctx, controlPlane)).To(Succeed())
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, controlPlane)).To(Succeed())
		got, _, _ := unstructured.NestedString(controlPlane.Object, "spec", "s3Bucket", "name")
		g.Expect(got).To(Equal(bucketName))
	}).Should(Succeed())
}

// ExpectUnstructured digs into u.Object at the given path, asserts that it was found and error‐free, and returns
// a GomegaAssertion on the raw interface{} value.
func ExpectUnstructured(u unstructured.Unstructured, fields ...string) Assertion {
	v, found, err := unstructured.NestedFieldNoCopy(u.Object, fields...)
	Expect(found).To(BeTrue(), "expected to find field %v", fields)
	Expect(err).NotTo(HaveOccurred(), "error retrieving %v: %v", fields, err)
	return Expect(v)
}

// HaveCondition checks for a Condition with the given Type, Status, and Reason.
func HaveCondition(condType clusterv1beta1.ConditionType, status v1.ConditionStatus, reason, message string) gomegatypes.GomegaMatcher {
	return WithTransform(func(conditions clusterv1beta1.Conditions) *clusterv1beta1.Condition {
		for i := range conditions {
			if conditions[i].Type == condType {
				return &conditions[i]
			}
		}
		return nil
	}, And(
		Not(BeNil()),
		WithTransform(func(c *clusterv1beta1.Condition) v1.ConditionStatus {
			return c.Status
		}, Equal(status)),
		WithTransform(func(c *clusterv1beta1.Condition) string {
			return c.Reason
		}, Equal(reason)),
		WithTransform(func(c *clusterv1beta1.Condition) string {
			return c.Message
		}, ContainSubstring(message)),
	))
}
