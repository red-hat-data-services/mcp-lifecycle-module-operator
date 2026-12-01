/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformcommon "github.com/opendatahub-io/odh-platform-utilities/api/common"
	libconditions "github.com/opendatahub-io/odh-platform-utilities/pkg/controller/conditions"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/gc"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/deploy"
	odhLabels "github.com/opendatahub-io/odh-platform-utilities/pkg/metadata/labels"

	v1alpha1 "github.com/opendatahub-io/mcp-lifecycle-module-operator/api/v1alpha1"
	"github.com/opendatahub-io/mcp-lifecycle-module-operator/internal/manifests"
)

// MCPLifecycleOperatorReconciler reconciles a MCPLifecycleOperator object.
type MCPLifecycleOperatorReconciler struct {
	client.Client
	Scheme                 *runtime.Scheme
	Deployer               *deploy.Deployer
	DynamicClient          dynamic.Interface
	DiscoveryClient        discovery.DiscoveryInterface
	DynamicInformerFactory dynamicinformer.DynamicSharedInformerFactory
	ManifestProvider       manifests.Provider
	OperatorVersion        string
	PodNamespace           string
	OperandImage           string

	controller         ctrlcontroller.Controller
	enqueueComponentCR handler.EventHandler
	watchMCPGEOnce     sync.Once
	watchGatewayOnce   sync.Once
}

const (
	defaultRequeueDelay = 10 * time.Second

	platformConfigName     = "odh-" + v1alpha1.MCPLifecycleOperatorServiceName + "-config"
	platformVersionKey     = "platformVersion"
	distributionNameKey    = "distribution.name"
	distributionVersionKey = "distribution.version"
	platformReleaseName    = "platform"

	distributionStandalone = "Standalone"

	// certManagerCertificateCRDName is the cert-manager Certificate CRD. The
	// operand Deployment mounts cert-manager-minted serving certificates
	// (webhook and metrics) as required volumes, so it can only run on a cluster
	// where cert-manager serves this API.
	certManagerCertificateCRDName = "certificates.cert-manager.io"

	// conversionCheckPageLimit bounds each page of the conversion-health LIST so
	// the check stays cheap even with many stored MCPServer objects.
	conversionCheckPageLimit int64 = 500

	// conversionCheckMaxRestarts caps how many times a single checkConversionHealth
	// call restarts pagination after an expired continue token (HTTP 410) before it
	// gives up and requeues, so a persistently churning cluster cannot spin the
	// reconcile worker in an unbounded in-process loop.
	conversionCheckMaxRestarts = 3

	// reasonConversionCheckPending is set on MCPLifecycleOperatorAvailable when
	// the MCPServer CRD or a required served version is not ready (transient).
	reasonConversionCheckPending = "ConversionCheckPending"
	// reasonConversionCheckFailed is set when listing either served version fails
	// for any other reason, i.e. the conversion webhook is unhealthy.
	reasonConversionCheckFailed = "ConversionCheckFailed"
	// A new reason distinguishes this two-version check from the previous
	// v1beta1-only check, whose durable condition may already be True.
	reasonV1ConversionVerified = "V1ConversionVerified"
)

// MCPServers may still be stored at v1alpha1 or v1beta1 after v1 becomes the
// storage version. Listing at both served versions exercises conversion for
// stored objects regardless of which version they were written at.
var mcpServerV1GVR = schema.GroupVersionResource{
	Group:    "mcp.x-k8s.io",
	Version:  "v1",
	Resource: "mcpservers",
}

var mcpServerGVR = schema.GroupVersionResource{
	Group:    "mcp.x-k8s.io",
	Version:  "v1beta1",
	Resource: "mcpservers",
}

type platformConfig struct {
	Available           bool
	DistributionName    string
	DistributionVersion string
}

// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=mcplifecycleoperators,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=mcplifecycleoperators/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=mcplifecycleoperators/finalizers,verbs=update
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// The operand's ClusterRole grants read access to these workload types for its
// bring-your-own workload feature. The module operator applies that ClusterRole,
// so its own ServiceAccount must hold these too (RBAC escalation prevention).
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services;serviceaccounts;namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings;clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpservers,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpservers/finalizers,verbs=update
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpservers/status,verbs=get;update;patch
// The operand's ClusterRole grants the rules below. The module operator applies
// that ClusterRole, so its own ServiceAccount must hold a superset (RBAC
// escalation prevention), otherwise applying the operand manifests is denied.
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpgatewaybindings,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpgatewaybindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpgatewaybindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mcp.kuadrant.io,resources=mcpgatewayextensions,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.kuadrant.io,resources=mcpserverregistrations,verbs=get;list;watch;create;update;patch;delete
// The operand ships a cert-manager Certificate/Issuer and a
// ValidatingWebhookConfiguration; the module operator must be able to apply them.
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers;certificates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:urls=/metrics,verbs=get
// The reconciler drives a StorageVersionMigration to re-encode stored MCPServer
// objects to v1 (migration.k8s.io, provided on OpenShift by the
// storage-version migrator).
// +kubebuilder:rbac:groups=migration.k8s.io,resources=storageversionmigrations,verbs=create;delete;get

func (r *MCPLifecycleOperatorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	cr := &v1alpha1.MCPLifecycleOperator{}
	if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
		if k8serr.IsNotFound(err) {
			log.V(1).Info("MCPLifecycleOperator resource not found, skipping reconciliation")

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	log.Info("Reconciling MCPLifecycleOperator",
		"generation", cr.Generation,
		"managementState", cr.Spec.ManagementState,
	)

	orig := cr.DeepCopy()

	result, reconcileErr := r.reconcile(ctx, cr)

	if patchErr := r.patchStatus(ctx, orig, cr); patchErr != nil {
		log.Error(patchErr, "Failed to patch MCPLifecycleOperator status")
		if reconcileErr != nil {
			return ctrl.Result{}, errors.Join(reconcileErr, patchErr)
		}

		return ctrl.Result{}, patchErr
	}

	if reconcileErr == nil {
		log.Info("Reconciliation complete", "phase", cr.Status.Status.Phase)
	}

	return result, reconcileErr
}

func (r *MCPLifecycleOperatorReconciler) reconcile(ctx context.Context, cr *v1alpha1.MCPLifecycleOperator) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	pc := r.getPlatformConfig(ctx)

	defer r.updateBaseStatus(cr, cm, pc)
	// A successful v1beta1-era migration does not prove objects were rewritten
	// to v1. Clear the legacy success before any gate can return, so observers
	// cannot mistake it for completion of the new migration.
	if condition := libconditions.FindStatusCondition(cr, v1alpha1.ConditionMCPServerStorageMigrated); condition != nil &&
		condition.Status == metav1.ConditionTrue && condition.Reason != reasonStorageMigrationSucceeded {
		cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationPending,
			"v1 storage migration has not completed")
	}

	if cr.Spec.ManagementState == platformcommon.Removed {
		return r.handleRemoved(ctx, cr, cm)
	}

	// The operand Deployment mounts cert-manager-minted serving certificates
	// (webhook and metrics) as required volumes, so it cannot become ready on a
	// cluster where the cert-manager Certificate API is absent. Check for the CRD
	// up front - before any TLS resolution or manifest rendering - so no expensive
	// work runs while cert-manager is missing. This guards against cert-manager not
	// being installed; CRD presence only means the API is registered, not that
	// cert-manager is healthy or able to issue certificates. The
	// CustomResourceDefinition watch re-triggers this reconcile once the CRD
	// appears, so the operand recovers automatically without manual intervention.
	certManagerAvailable, err := r.crdAvailable(ctx, certManagerCertificateCRDName)
	if err != nil {
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"CertManagerCheckFailed", fmt.Sprintf("Failed to check cert-manager availability: %v", err))
		cm.AggregateReady()

		return ctrl.Result{}, fmt.Errorf("checking cert-manager CRD availability: %w", err)
	}
	if !certManagerAvailable {
		log.Info("cert-manager is not installed, deferring operand deployment")
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"CertManagerNotInstalled",
			"cert-manager is not installed: the operand requires cert-manager (certificates.cert-manager.io) "+
				"to mint its webhook and metrics serving certificates. Install cert-manager; the operand will "+
				"deploy automatically once it is available.")
		cm.AggregateReady()

		return ctrl.Result{RequeueAfter: defaultRequeueDelay}, nil
	}

	gateways, err := r.discoverMCPGateways(ctx)
	if err != nil {
		log.Error(err, "Failed to discover MCP gateways, preserving prior status")
	} else {
		cr.Status.AvailableMCPGateways = gateways
	}

	r.tryRegisterGatewayWatches(ctx)

	tlsConfig, err := ResolveTLSConfig(ctx, r.Client)
	if err != nil {
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"TLSConfigFetchFailed", fmt.Sprintf("Failed to fetch TLS config: %v", err))
		cm.AggregateReady()

		return ctrl.Result{}, fmt.Errorf("fetching TLS config: %w", err)
	}
	tlsMinVersion := tlsConfig.MinVersion
	tlsCipherSuites := tlsConfig.CipherSuites
	tlsGroups := tlsConfig.Groups

	log.V(1).Info("TLS configuration resolved", "minVersion", tlsMinVersion, "groups", tlsGroups)

	desired, err := r.ManifestProvider.Manifests(ctx, manifests.Params{
		OperandNamespace: r.PodNamespace,
		OperandImage:     r.OperandImage,
		TLSMinVersion:    tlsMinVersion,
		TLSCipherSuites:  tlsCipherSuites,
		TLSGroups:        tlsGroups,
	})
	if err != nil {
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"ManifestRenderFailed", fmt.Sprintf("Failed to render operand manifests: %v", err))
		cm.AggregateReady()

		return ctrl.Result{}, fmt.Errorf("rendering operand manifests: %w", err)
	}

	log.V(1).Info("Rendered operand manifests", "resourceCount", len(desired))

	if err := r.applyResources(ctx, cr, desired); err != nil {
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"DeployFailed", fmt.Sprintf("Failed to apply operand resources: %v", err))
		cm.AggregateReady()

		return ctrl.Result{}, fmt.Errorf("applying operand resources: %w", err)
	}

	log.V(1).Info("Applied operand resources", "resourceCount", len(desired))

	if err := r.collectGarbage(ctx, cr, r.PodNamespace, desired); err != nil {
		cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
			"GarbageCollectionFailed", fmt.Sprintf("Failed to collect garbage: %v", err))
		cm.AggregateReady()
		log.Error(err, "Garbage collection encountered errors")

		return ctrl.Result{}, fmt.Errorf("collecting garbage: %w", err)
	}

	if result, ready := r.checkDeploymentsReady(ctx, desired, cm); !ready {
		if tlsConfig.UsedTransientFallback && result.RequeueAfter == 0 {
			result.RequeueAfter = defaultRequeueDelay
		}
		return result, nil
	}

	// Gate the platform-version handshake on conversion health: only advance the
	// recorded version once stored MCPServer objects are served at v1 and v1beta1.
	// Skip the (cluster-wide) MCPServer LIST once the handshake has settled -
	// i.e. status.distribution already matches the desired platform config AND
	// this controller has recorded that it verified the conversion - so
	// steady-state reconciles do not re-run the conversion webhook over every
	// stored object on each pass. The check re-runs whenever the desired version
	// moves ahead of the recorded one (the actual upgrade window) or when the
	// verified marker is absent or has a reason other than
	// V1ConversionVerified (for example, after a v1beta1-only check).
	if !conversionHandshakeSettled(cr, pc) {
		if result, healthy := r.checkConversionHealth(ctx, cm); !healthy {
			return result, nil
		}

		// Record that THIS controller verified conversion for the desired
		// version. This durable marker is what lets a later steady-state
		// reconcile skip the LIST. The versioned reason ensures an older
		// v1beta1-only marker cannot skip this two-version check.
		cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerConversionVerified, reasonV1ConversionVerified)
	}

	cm.MarkTrue(v1alpha1.ConditionMCPLifecycleOperatorAvailable)
	cm.AggregateReady()

	if pc.Available {
		r.setDistributionStatus(cr, pc)
	}

	// Drive the storage-version migration of stored MCPServer objects to
	// v1. This runs last and is deliberately independent of operand
	// readiness: reconcileStorageMigration only sets its own
	// MCPServerStorageMigrated condition (excluded from AggregateReady) and
	// never returns an error, so a pending/running/failed migration never
	// degrades Ready/Degraded. It returns a requeue while the migration is in
	// progress and zero once it has succeeded.
	result := r.reconcileStorageMigration(ctx, cr, cm)
	if tlsConfig.UsedTransientFallback && result.RequeueAfter == 0 {
		result.RequeueAfter = defaultRequeueDelay
	}
	return result, nil
}

// updateBaseStatus is deferred in every reconcile to ensure observedGeneration,
// phase, and release metadata are always written — regardless of whether the
// reconciliation succeeded or failed.
func (r *MCPLifecycleOperatorReconciler) updateBaseStatus(cr *v1alpha1.MCPLifecycleOperator, cm *v1alpha1.ConditionsManager, pc platformConfig) {
	cr.Status.Status.ObservedGeneration = cr.Generation
	cr.Status.Status.Phase = cm.Phase()

	if pc.Available {
		r.setReleases(cr)
	}
}

// setReleases populates the status.releases array with the module's own
// release and, once committed, the platform distribution version.
//
// The platform release version is taken from status.distribution (the gated,
// committed value) rather than the desired platform config, so
// status.releases.platform - the field the platform operator reads to track
// upgrade completion - only advances once the conversion-health handshake has
// passed, in lockstep with status.distribution. On a pending or failed
// reconcile the previously committed version is preserved (not advanced, not
// wiped), because setDistributionStatus leaves status.distribution untouched
// and this deferred call runs after it.
func (r *MCPLifecycleOperatorReconciler) setReleases(cr *v1alpha1.MCPLifecycleOperator) {
	releases := []platformcommon.ComponentRelease{{
		Name:    v1alpha1.MCPLifecycleOperatorServiceName,
		RepoURL: "https://github.com/opendatahub-io/mcp-lifecycle-module-operator",
		Version: r.OperatorVersion,
	}}

	if v := cr.Status.Distribution.Version; v != "" {
		releases = append(releases, platformcommon.ComponentRelease{
			Name:    platformReleaseName,
			Version: v,
		})
	}

	cr.SetReleaseStatus(platformcommon.ComponentReleaseStatus{
		Releases: releases,
	})
}

// setDistributionStatus sets status.distribution to match the platform
// ConfigMap values. Called only after a fully successful reconcile so the
// ODH operator can compare ConfigMap (desired) vs status (current) to
// track upgrade completion.
func (r *MCPLifecycleOperatorReconciler) setDistributionStatus(cr *v1alpha1.MCPLifecycleOperator, pc platformConfig) {
	cr.Status.Distribution = v1alpha1.Distribution{
		Name:    pc.DistributionName,
		Version: pc.DistributionVersion,
	}
}

// conversionHandshakeSettled reports whether the platform-version handshake has
// already completed for the desired platform config: the config is available,
// status.distribution already matches it, AND this controller has recorded the
// MCPServerConversionVerified marker with the current reason. The reason is
// required because an earlier controller may have advanced status.distribution
// and marked the condition True after checking only v1beta1. A freshly rolled
// out controller must check both served versions before it can skip the lists.
func conversionHandshakeSettled(cr *v1alpha1.MCPLifecycleOperator, pc platformConfig) bool {
	verified := libconditions.FindStatusCondition(cr, v1alpha1.ConditionMCPServerConversionVerified)
	return pc.Available &&
		cr.Status.Distribution.Name == pc.DistributionName &&
		cr.Status.Distribution.Version == pc.DistributionVersion &&
		verified != nil && verified.Status == metav1.ConditionTrue && verified.Reason == reasonV1ConversionVerified
}

func (r *MCPLifecycleOperatorReconciler) handleRemoved(ctx context.Context, cr *v1alpha1.MCPLifecycleOperator, cm *v1alpha1.ConditionsManager) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	log.Info("ManagementState is Removed, deleting all owned resources")

	if err := r.deleteAllOwned(ctx, cr); err != nil {
		log.Error(err, "Failed to delete owned resources, will retry on next reconcile")

		return ctrl.Result{RequeueAfter: defaultRequeueDelay}, fmt.Errorf("deleting owned resources: %w", err)
	}

	// deleteAllOwned garbage-collects by the PlatformPartOf label scoped to the
	// operand namespace. The StorageVersionMigration is cluster-scoped and not
	// carrying that label, so it is invisible to that sweep and would linger on
	// Removed (its ownerReference only fires on CR deletion, not on Removed).
	// Delete both the current and legacy migration objects explicitly.
	if err := r.deleteStorageMigrationsOnRemoval(ctx, cr); err != nil {
		log.Error(err, "Failed to delete the storage-version migration, will retry on next reconcile")

		return ctrl.Result{RequeueAfter: defaultRequeueDelay}, fmt.Errorf("deleting storage-version migration: %w", err)
	}

	log.Info("Successfully deleted all owned resources")

	cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable, "Removed", "MCPLifecycleOperator is in Removed state")
	cm.MarkFalse(string(platformcommon.ConditionTypeReady), "Removed", "MCPLifecycleOperator is in Removed state")
	cm.MarkFalse(string(platformcommon.ConditionTypeProvisioningSucceeded), "Removed", "MCPLifecycleOperator is in Removed state")
	cm.MarkFalse(string(platformcommon.ConditionTypeDegraded), "NotDegraded", "")

	return ctrl.Result{}, nil
}

func (r *MCPLifecycleOperatorReconciler) applyResources(ctx context.Context, cr *v1alpha1.MCPLifecycleOperator, desired []unstructured.Unstructured) error {
	return r.Deployer.Deploy(ctx, deploy.DeployInput{
		Client:    r.Client,
		Owner:     cr,
		Release:   deploy.ReleaseInfo{Type: "OpenDataHub", Version: r.OperatorVersion},
		Resources: desired,
	})
}

func (r *MCPLifecycleOperatorReconciler) checkDeploymentsReady(ctx context.Context, desired []unstructured.Unstructured, cm *v1alpha1.ConditionsManager) (ctrl.Result, bool) {
	log := logf.FromContext(ctx)

	for _, dn := range findDeploymentNames(desired) {
		operandDeployment := &appsv1.Deployment{}
		if err := r.Get(ctx, dn, operandDeployment); err != nil {
			cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
				"DeploymentNotFound", fmt.Sprintf("Operand deployment %s not found: %v", dn.Name, err))
			cm.AggregateReady()

			return ctrl.Result{RequeueAfter: defaultRequeueDelay}, false
		}

		desiredReplicas := int32(1)
		if operandDeployment.Spec.Replicas != nil {
			desiredReplicas = *operandDeployment.Spec.Replicas
		}

		if operandDeployment.Status.AvailableReplicas < desiredReplicas {
			msg := fmt.Sprintf("Operand deployment %s has %d/%d available replicas",
				dn.Name, operandDeployment.Status.AvailableReplicas, desiredReplicas)
			// Prefer ReplicaFailure over Available as it carries actionable diagnostics.
			// K8s does not guarantee condition ordering.
			for _, c := range operandDeployment.Status.Conditions {
				if c.Type == appsv1.DeploymentReplicaFailure && c.Message != "" {
					msg = c.Message

					break
				}

				if c.Type == appsv1.DeploymentAvailable && c.Message != "" {
					msg = c.Message
				}
			}

			log.Info("Operand deployment not ready, requeueing",
				"deployment", dn.Name,
				"availableReplicas", operandDeployment.Status.AvailableReplicas,
				"desiredReplicas", desiredReplicas,
			)

			cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable, "DeploymentNotReady", msg)
			cm.AggregateReady()

			return ctrl.Result{RequeueAfter: defaultRequeueDelay}, false
		}
	}

	return ctrl.Result{}, true
}

// checkConversionHealth verifies that already-stored MCPServer objects can be
// served at both v1 and v1beta1. v1alpha1 is no longer served, but objects may
// still be stored in it and are converted when listed at either served version.
// Objects stored at v1beta1 require conversion for the v1 list; objects stored
// at v1 require conversion for the v1beta1 list.
// It follows the checkDeploymentsReady contract: on a non-healthy outcome it
// marks MCPLifecycleOperatorAvailable false, aggregates readiness, and returns
// a requeue result with ready=false so the caller returns (result, nil). A
// successful pair of lists (including empty ones) leaves the condition to the
// caller's MarkTrue. Each list is read-only, spans all namespaces, and is paged; an
// expired continue token restarts pagination up to conversionCheckMaxRestarts
// times and then requeues, so a single call always does bounded work regardless
// of how many MCPServers are stored or how fast they churn.
func (r *MCPLifecycleOperatorReconciler) checkConversionHealth(ctx context.Context, cm *v1alpha1.ConditionsManager) (ctrl.Result, bool) {
	for _, gvr := range []schema.GroupVersionResource{mcpServerV1GVR, mcpServerGVR} {
		if result, healthy := r.checkConversionHealthAtVersion(ctx, cm, gvr); !healthy {
			return result, false
		}
	}
	return ctrl.Result{}, true
}

func (r *MCPLifecycleOperatorReconciler) checkConversionHealthAtVersion(
	ctx context.Context, cm *v1alpha1.ConditionsManager, gvr schema.GroupVersionResource,
) (ctrl.Result, bool) {
	log := logf.FromContext(ctx)

	continueToken := ""
	restarts := 0
	for {
		list, err := r.DynamicClient.Resource(gvr).List(ctx, metav1.ListOptions{
			Limit:    conversionCheckPageLimit,
			Continue: continueToken,
		})
		if err != nil {
			// The MCPServer CRD or requested version may not be served yet
			// (e.g. early in rollout or before conversion-webhook cert injection
			// completes). The dynamic client issues raw REST calls with no
			// RESTMapper or scheme, so an unserved resource surfaces as a 404
			// NotFound rather than a no-match error. A LIST of a served resource
			// with no objects returns an empty list (not NotFound), so NotFound
			// here unambiguously means "not served" - unlike the .Get() in
			// storageMigrationAPIServed, no discovery probe is needed to
			// disambiguate. Treat it, along with the scheme/mapper variants, as a
			// transient pending state distinct from a genuine conversion failure.
			if k8serr.IsNotFound(err) || meta.IsNoMatchError(err) || isNotRegisteredError(err) {
				log.Info("MCPServer API not served, deferring platform-version handshake", "version", gvr.Version)
				cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
					reasonConversionCheckPending,
					fmt.Sprintf("MCPServer CRD absent or %s API not yet served; deferring until the conversion path is ready", gvr.Version))
				cm.AggregateReady()

				return ctrl.Result{RequeueAfter: defaultRequeueDelay}, false
			}

			// A continue token can expire between pages on a large, churning
			// cluster (HTTP 410 Gone). That is an expected pagination event, not a
			// conversion failure. Restart the listing from the first page a bounded
			// number of times; if expiry keeps recurring, requeue and let
			// controller-runtime re-drive rather than spinning this worker in an
			// unbounded in-process loop.
			if k8serr.IsResourceExpired(err) {
				if restarts < conversionCheckMaxRestarts {
					restarts++
					continueToken = ""

					continue
				}

				log.Info("MCPServer conversion-check continue token kept expiring, deferring", "restarts", restarts)
				cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
					reasonConversionCheckPending,
					"MCPServer conversion check could not complete: list pagination kept expiring; retrying")
				cm.AggregateReady()

				return ctrl.Result{RequeueAfter: defaultRequeueDelay}, false
			}

			// Any other error means the conversion webhook could not convert the
			// stored objects. Surface the raw error so operators can see the
			// underlying webhook/cert cause, and hold the platform version back.
			log.Info("MCPServer conversion check failed, not advancing platform version", "version", gvr.Version, "error", err.Error())
			cm.MarkFalse(v1alpha1.ConditionMCPLifecycleOperatorAvailable,
				reasonConversionCheckFailed, fmt.Sprintf("MCPServer %s conversion check failed: %v", gvr.Version, err))
			cm.AggregateReady()

			return ctrl.Result{RequeueAfter: defaultRequeueDelay}, false
		}

		continueToken = list.GetContinue()
		if continueToken == "" {
			break
		}
	}

	return ctrl.Result{}, true
}

// isNotRegisteredError reports whether the error chain contains a
// runtime.IsNotRegisteredError, which the dynamic client surfaces for kinds
// absent from the server's scheme.
func isNotRegisteredError(err error) bool {
	for err != nil {
		if runtime.IsNotRegisteredError(err) {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

func findDeploymentNames(resources []unstructured.Unstructured) []types.NamespacedName {
	var names []types.NamespacedName
	for i := range resources {
		obj := &resources[i]
		if obj.GetKind() == "Deployment" {
			names = append(names, types.NamespacedName{
				Namespace: obj.GetNamespace(),
				Name:      obj.GetName(),
			})
		}
	}
	return names
}

type resourceKey struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

func (r *MCPLifecycleOperatorReconciler) collectGarbage(ctx context.Context, cr *v1alpha1.MCPLifecycleOperator, operandNamespace string, desired []unstructured.Unstructured) error {
	desiredSet := make(map[resourceKey]struct{}, len(desired))
	for i := range desired {
		obj := &desired[i]
		desiredSet[resourceKey{
			gvk:       obj.GroupVersionKind(),
			namespace: obj.GetNamespace(),
			name:      obj.GetName(),
		}] = struct{}{}
	}

	collector := gc.New(
		gc.WithOnlyCollectOwned(false),
		gc.WithLabel(odhLabels.PlatformPartOf, v1alpha1.MCPLifecycleOperatorServiceName),
		gc.InNamespace(operandNamespace),
		gc.WithObjectPredicate(func(_ gc.RunParams, obj unstructured.Unstructured) (bool, error) {
			k := resourceKey{
				gvk:       obj.GroupVersionKind(),
				namespace: obj.GetNamespace(),
				name:      obj.GetName(),
			}
			_, inDesired := desiredSet[k]
			return !inDesired, nil
		}),
	)

	return collector.Run(ctx, gc.RunParams{
		Client:          r.Client,
		DynamicClient:   r.DynamicClient,
		DiscoveryClient: r.DiscoveryClient,
		Owner:           cr,
		Version:         r.OperatorVersion,
		PlatformType:    "OpenDataHub",
	})
}

func (r *MCPLifecycleOperatorReconciler) deleteAllOwned(ctx context.Context, cr *v1alpha1.MCPLifecycleOperator) error {
	operandNamespace := r.resolveOperandNamespace()

	collector := gc.New(
		gc.WithOnlyCollectOwned(false),
		gc.WithLabel(odhLabels.PlatformPartOf, v1alpha1.MCPLifecycleOperatorServiceName),
		gc.InNamespace(operandNamespace),
		gc.WithObjectPredicate(func(_ gc.RunParams, _ unstructured.Unstructured) (bool, error) {
			return true, nil
		}),
	)

	return collector.Run(ctx, gc.RunParams{
		Client:          r.Client,
		DynamicClient:   r.DynamicClient,
		DiscoveryClient: r.DiscoveryClient,
		Owner:           cr,
		Version:         r.OperatorVersion,
		PlatformType:    "OpenDataHub",
	})
}

func (r *MCPLifecycleOperatorReconciler) getPlatformConfig(ctx context.Context) platformConfig {
	log := logf.FromContext(ctx)

	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.PodNamespace, Name: platformConfigName}, cm); err != nil {
		if !k8serr.IsNotFound(err) {
			log.Error(err, "Failed to read platform config ConfigMap", "name", platformConfigName)

			return platformConfig{}
		}

		return platformConfig{
			Available:           true,
			DistributionName:    distributionStandalone,
			DistributionVersion: r.OperatorVersion,
		}
	}

	name := cm.Data[distributionNameKey]
	if name == "" {
		name = distributionStandalone
	}

	version := cm.Data[distributionVersionKey]
	if version == "" {
		version = cm.Data[platformVersionKey]
	}
	if version == "" {
		version = r.OperatorVersion
	}

	return platformConfig{
		Available:           true,
		DistributionName:    name,
		DistributionVersion: version,
	}
}

func (r *MCPLifecycleOperatorReconciler) resolveOperandNamespace() string {
	return r.PodNamespace
}

func (r *MCPLifecycleOperatorReconciler) patchStatus(ctx context.Context, orig, updated *v1alpha1.MCPLifecycleOperator) error {
	patch := client.MergeFrom(orig)
	return r.Status().Patch(ctx, updated, patch)
}

// isWatchedCRD reports whether a CustomResourceDefinition name is one the
// controller watches to re-trigger reconciliation: the gateway CRDs plus the
// cert-manager Certificate CRD that gates operand deployment.
func isWatchedCRD(name string) bool {
	return name == mcpGatewayExtensionCRDName ||
		name == gatewayCRDName ||
		name == certManagerCertificateCRDName
}

// SetupWithManager registers the controller with the manager.
func (r *MCPLifecycleOperatorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.enqueueComponentCR = handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{
			{NamespacedName: types.NamespacedName{Name: v1alpha1.MCPLifecycleOperatorInstanceName}},
		}
	})

	managedPredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[odhLabels.PlatformPartOf] == v1alpha1.MCPLifecycleOperatorServiceName
	})

	platformConfigPredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == platformConfigName && obj.GetNamespace() == r.PodNamespace
	})

	crdWatchPredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return isWatchedCRD(obj.GetName())
	})

	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MCPLifecycleOperator{}).
		Watches(&corev1.ConfigMap{}, r.enqueueComponentCR, builder.WithPredicates(platformConfigPredicate)).
		Watches(&appsv1.Deployment{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&corev1.ServiceAccount{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&corev1.Service{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&rbacv1.ClusterRole{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&rbacv1.ClusterRoleBinding{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&rbacv1.Role{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&rbacv1.RoleBinding{}, r.enqueueComponentCR, builder.WithPredicates(managedPredicate)).
		Watches(&extv1.CustomResourceDefinition{}, r.enqueueComponentCR, builder.WithPredicates(predicate.Or(managedPredicate, crdWatchPredicate)))

	if isOpenShiftCluster(mgr) {
		b = b.Watches(&configv1.APIServer{}, r.enqueueComponentCR)
	}

	var err error
	r.controller, err = b.Build(r)

	return err
}
