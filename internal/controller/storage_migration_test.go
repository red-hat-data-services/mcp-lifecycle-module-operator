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
	"strconv"
	"strings"
	"testing"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformcommon "github.com/opendatahub-io/odh-platform-utilities/api/common"

	v1alpha1 "github.com/opendatahub-io/mcp-lifecycle-module-operator/api/v1alpha1"
)

// storageMigrationListKinds maps the StorageVersionMigration GVR to its list
// kind so the fake dynamic client can serve get/create/delete for the
// unstructured migration.k8s.io type, which is absent from testScheme.
var storageMigrationListKinds = map[schema.GroupVersionResource]string{
	storageVersionMigrationGVR: "StorageVersionMigrationList",
}

func newStorageMigrationDynamicClient(objs ...runtime.Object) *fakedynamic.FakeDynamicClient {
	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(testScheme, storageMigrationListKinds, objs...)
}

// newStorageMigrationDiscovery returns a discovery client that either serves the
// migration.k8s.io/v1alpha1 storageversionmigrations resource (served) or does
// not (the migrator-absent case).
func newStorageMigrationDiscovery(served bool) discovery.DiscoveryInterface {
	cs := kubefake.NewSimpleClientset()
	fd, _ := cs.Discovery().(*fakediscovery.FakeDiscovery)
	if served {
		fd.Resources = []*metav1.APIResourceList{
			{
				GroupVersion: storageVersionMigrationGVR.GroupVersion().String(),
				APIResources: []metav1.APIResource{
					{Name: storageVersionMigrationGVR.Resource, Namespaced: false, Kind: "StorageVersionMigration"},
				},
			},
		}
	}
	return cs.Discovery()
}

// newStorageMigrationReconciler builds a reconciler wired with only the fields
// reconcileStorageMigration touches (the dynamic and discovery clients).
func newStorageMigrationReconciler(dyn *fakedynamic.FakeDynamicClient, served bool) *MCPLifecycleOperatorReconciler {
	crd := &extv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "mcpservers.mcp.x-k8s.io"},
		Spec: extv1.CustomResourceDefinitionSpec{Versions: []extv1.CustomResourceDefinitionVersion{
			{Name: "v1", Storage: true},
			{Name: "v1beta1", Storage: false},
		}},
	}
	return &MCPLifecycleOperatorReconciler{
		Client:          fake.NewClientBuilder().WithScheme(testScheme).WithObjects(crd).Build(),
		Scheme:          testScheme,
		DynamicClient:   dyn,
		DiscoveryClient: newStorageMigrationDiscovery(served),
		OperatorVersion: testOperatorVersion,
		PodNamespace:    testPodNamespace,
	}
}

// svmCondition builds one entry for a StorageVersionMigration status.conditions
// list. An empty message is omitted.
func svmCondition(condType, status, message string) map[string]interface{} {
	c := map[string]interface{}{
		"type":   condType,
		"status": status,
	}
	if message != "" {
		c["message"] = message
	}
	return c
}

// newSVM builds an unstructured StorageVersionMigration named
// storageMigrationName carrying the given status.conditions.
func newSVM(conditions ...map[string]interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": storageVersionMigrationGVR.Group + "/" + storageVersionMigrationGVR.Version,
		"kind":       "StorageVersionMigration",
		"metadata": map[string]interface{}{
			"name": storageMigrationName,
		},
		"spec": map[string]interface{}{
			"resource": map[string]interface{}{
				"group":    "mcp.x-k8s.io",
				"version":  "v1",
				"resource": "mcpservers",
			},
		},
	}}

	if len(conditions) > 0 {
		conds := make([]interface{}, 0, len(conditions))
		for _, c := range conditions {
			conds = append(conds, c)
		}
		if err := unstructured.SetNestedSlice(obj.Object, conds, "status", "conditions"); err != nil {
			panic(err)
		}
	}

	return obj
}

// withStorageMigrationAttempt stamps the attempt annotation this operator uses
// to bound the delete-and-recreate retry budget onto an SVM.
func withStorageMigrationAttempt(obj *unstructured.Unstructured, attempt int) *unstructured.Unstructured {
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[storageMigrationAttemptAnnotation] = strconv.Itoa(attempt)
	obj.SetAnnotations(ann)
	return obj
}

func countStorageMigrationVerb(dyn *fakedynamic.FakeDynamicClient, verb string) int {
	n := 0
	for _, a := range dyn.Actions() {
		if a.GetVerb() == verb && a.GetResource().Resource == "storageversionmigrations" {
			n++
		}
	}
	return n
}

func storageMigrationExists(t *testing.T, dyn *fakedynamic.FakeDynamicClient) bool {
	t.Helper()
	_, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), storageMigrationName, metav1.GetOptions{})
	if err == nil {
		return true
	}
	if k8serr.IsNotFound(err) {
		return false
	}
	t.Fatalf("unexpected error getting migration: %v", err)
	return false
}

// --- API-availability probe (finding #1) ---

func TestStorageMigrationAPIServed(t *testing.T) {
	t.Run("served when resource present", func(t *testing.T) {
		r := newStorageMigrationReconciler(newStorageMigrationDynamicClient(), true)
		if !r.storageMigrationAPIServed() {
			t.Error("expected API to be reported as served")
		}
	})
	t.Run("not served when group absent", func(t *testing.T) {
		r := newStorageMigrationReconciler(newStorageMigrationDynamicClient(), false)
		if r.storageMigrationAPIServed() {
			t.Error("expected API to be reported as absent")
		}
	})
}

// --- US1: happy-path drive-and-observe (contract rows C1, C3, C4, C5) ---

// C1: an already-succeeded migration is steady state; no migration.k8s.io API
// call is made.
func TestReconcileStorageMigration_SettledSkipsAPICalls(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	dyn.PrependReactor("*", "storageversionmigrations", func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("no migration.k8s.io API call expected once the migration has succeeded")
		return true, nil, nil
	})

	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
	cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationSucceeded)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != 0 {
		t.Errorf("settled migration must not requeue, got RequeueAfter=%s", res.RequeueAfter)
	}
}

// A v1beta1-era success marker must trigger a new v1 migration without
// deleting the completed migration for the previous storage version.
func TestReconcileStorageMigration_LegacySuccessStartsV1Migration(t *testing.T) {
	old := newSVM(svmCondition(svmConditionSucceeded, "True", ""))
	old.SetName("mcpservers-v1beta1")
	if err := unstructured.SetNestedField(old.Object, "v1beta1", "spec", "resource", "version"); err != nil {
		t.Fatal(err)
	}
	dyn := newStorageMigrationDynamicClient(old)
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
	cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, "StorageMigrationSucceeded")

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)
	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue for new v1 migration, got %s", res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationRunning)
	if got := countStorageMigrationVerb(dyn, "create"); got != 1 {
		t.Errorf("expected one v1 migration create, got %d", got)
	}
	if !storageMigrationExists(t, dyn) {
		t.Error("expected the new v1 migration to exist")
	}
	if _, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), old.GetName(), metav1.GetOptions{}); err != nil {
		t.Errorf("previous v1beta1 migration was removed: %v", err)
	}

	newMigration, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), storageMigrationName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(newMigration.Object,
		[]interface{}{svmCondition(svmConditionSucceeded, "True", "")}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(storageVersionMigrationGVR).Update(context.Background(), newMigration, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	res = r.reconcileStorageMigration(context.Background(), cr, cm)
	if res.RequeueAfter != 0 {
		t.Errorf("completed v1 migration should not requeue, got %s", res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionTrue, reasonStorageMigrationSucceeded)
	if !storageMigrationSettled(cr) {
		t.Error("v1 migration should be settled after the new migration succeeds")
	}
}

func TestReconcile_DemotesLegacyMigrationBeforeEarlyReturn(t *testing.T) {
	cr := newTestCR()
	v1alpha1.NewConditionsManager(cr, cr.Generation).
		MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, "StorageMigrationSucceeded")
	r := newTestReconciler(fake.NewClientBuilder().WithScheme(testScheme).Build(), nil, "")
	// The missing cert-manager CRD returns before the migration step.
	if _, err := r.reconcile(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationPending)
}

func TestDeleteStorageMigrationsOnRemoval(t *testing.T) {
	cr := newTestCR()
	cr.UID = "cr-uid"
	owner := *metav1.NewControllerRef(cr, v1alpha1.GroupVersion.WithKind("MCPLifecycleOperator"))
	current := newSVM()
	current.SetUID(types.UID("v1-migration-uid"))
	current.SetOwnerReferences([]metav1.OwnerReference{owner})
	legacy := newSVM()
	legacy.SetName(legacyStorageMigrationName)
	legacy.SetUID(types.UID("v1beta1-migration-uid"))
	legacy.SetOwnerReferences([]metav1.OwnerReference{owner})
	dyn := newStorageMigrationDynamicClient(current, legacy)
	wantUIDs := map[string]types.UID{
		storageMigrationName:       current.GetUID(),
		legacyStorageMigrationName: legacy.GetUID(),
	}
	dyn.PrependReactor("delete", "storageversionmigrations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		deletion := action.(clienttesting.DeleteAction)
		preconditions := deletion.GetDeleteOptions().Preconditions
		if preconditions == nil || preconditions.UID == nil || *preconditions.UID != wantUIDs[deletion.GetName()] {
			t.Errorf("delete of %s did not require its inspected UID", deletion.GetName())
		}
		return false, nil, nil
	})
	r := newStorageMigrationReconciler(dyn, true)

	if err := r.deleteStorageMigrationsOnRemoval(context.Background(), cr); err != nil {
		t.Fatalf("removing migrations: %v", err)
	}
	for _, name := range []string{storageMigrationName, legacyStorageMigrationName} {
		_, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), name, metav1.GetOptions{})
		if !k8serr.IsNotFound(err) {
			t.Errorf("migration %s still exists or get failed unexpectedly: %v", name, err)
		}
	}
	if err := r.deleteStorageMigrationsOnRemoval(context.Background(), cr); err != nil {
		t.Errorf("repeated removal should tolerate missing migrations: %v", err)
	}
}

func TestDeleteStorageMigrationsOnRemoval_PreservesManualObject(t *testing.T) {
	manual := newSVM()
	dyn := newStorageMigrationDynamicClient(manual)
	r := newStorageMigrationReconciler(dyn, true)
	if err := r.deleteStorageMigrationsOnRemoval(context.Background(), newTestCR()); err != nil {
		t.Fatal(err)
	}
	if !storageMigrationExists(t, dyn) {
		t.Error("manually applied migration should remain")
	}
}

func TestDeleteStorageMigrationsOnRemoval_ContinuesAfterDeleteError(t *testing.T) {
	cr := newTestCR()
	cr.UID = "cr-uid"
	owner := *metav1.NewControllerRef(cr, v1alpha1.GroupVersion.WithKind("MCPLifecycleOperator"))
	current := newSVM()
	current.SetOwnerReferences([]metav1.OwnerReference{owner})
	legacy := newSVM()
	legacy.SetName(legacyStorageMigrationName)
	legacy.SetOwnerReferences([]metav1.OwnerReference{owner})
	dyn := newStorageMigrationDynamicClient(current, legacy)
	dyn.PrependReactor("delete", "storageversionmigrations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.DeleteAction).GetName() == storageMigrationName {
			return true, nil, errors.New("delete denied")
		}
		return false, nil, nil
	})
	r := newStorageMigrationReconciler(dyn, true)
	if err := r.deleteStorageMigrationsOnRemoval(context.Background(), cr); err == nil || !strings.Contains(err.Error(), "delete denied") {
		t.Errorf("expected v1 deletion failure, got %v", err)
	}
	if _, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), legacyStorageMigrationName, metav1.GetOptions{}); !k8serr.IsNotFound(err) {
		t.Errorf("legacy migration was not deleted after v1 deletion failed: %v", err)
	}
}

func TestReconcile_RemovedDeletesBothStorageMigrations(t *testing.T) {
	cr := newTestCR()
	cr.UID = "cr-uid"
	cr.Spec.ManagementState = platformcommon.Removed
	owner := *metav1.NewControllerRef(cr, v1alpha1.GroupVersion.WithKind("MCPLifecycleOperator"))
	current := newSVM()
	current.SetOwnerReferences([]metav1.OwnerReference{owner})
	legacy := newSVM()
	legacy.SetName(legacyStorageMigrationName)
	legacy.SetOwnerReferences([]metav1.OwnerReference{owner})
	dyn := newStorageMigrationDynamicClient(current, legacy)
	r := newTestReconcilerFull(nil, "", cr)
	r.DynamicClient = dyn

	if _, err := r.reconcile(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{storageMigrationName, legacyStorageMigrationName} {
		if _, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), name, metav1.GetOptions{}); !k8serr.IsNotFound(err) {
			t.Errorf("migration %s still exists or get failed unexpectedly: %v", name, err)
		}
	}
}

// C3: the migration is absent -> create it (owned by the CR) and report Running
// with a requeue.
func TestReconcileStorageMigration_CreatesWhenAbsent(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	cr := newTestCR()
	cr.UID = "cr-uid-123"
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue after %s, got %s", storageMigrationRequeueDelay, res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationRunning)

	got, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), storageMigrationName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected StorageVersionMigration to have been created: %v", err)
	}
	spec, _, _ := unstructured.NestedMap(got.Object, "spec", "resource")
	if spec["group"] != "mcp.x-k8s.io" || spec["version"] != "v1" || spec["resource"] != "mcpservers" {
		t.Errorf("unexpected spec.resource: %v", spec)
	}

	owners := got.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "MCPLifecycleOperator" || owners[0].Name != cr.Name || string(owners[0].UID) != "cr-uid-123" {
		t.Errorf("expected an owner reference to the CR, got %v", owners)
	}
}

// C3 (idempotency): a second reconcile does not create a duplicate migration.
func TestReconcileStorageMigration_CreateIsIdempotent(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
	r := newStorageMigrationReconciler(dyn, true)

	r.reconcileStorageMigration(context.Background(), cr, cm)
	r.reconcileStorageMigration(context.Background(), cr, cm)

	if got := countStorageMigrationVerb(dyn, "create"); got != 1 {
		t.Errorf("expected exactly one create across two reconciles, got %d", got)
	}
	// Second reconcile observed the existing (condition-less) migration.
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationRunning)
}

// C4: the migration exists but has not reported a terminal condition -> Running.
func TestReconcileStorageMigration_RunningWhileInProgress(t *testing.T) {
	dyn := newStorageMigrationDynamicClient(newSVM())
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue after %s, got %s", storageMigrationRequeueDelay, res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationRunning)
	if got := countStorageMigrationVerb(dyn, "create"); got != 0 {
		t.Errorf("must not create when the migration already exists, got %d creates", got)
	}
}

// C5: the migrator reports Succeeded=True -> mark complete, no requeue.
func TestReconcileStorageMigration_SucceededMarksComplete(t *testing.T) {
	dyn := newStorageMigrationDynamicClient(newSVM(svmCondition(svmConditionSucceeded, "True", "")))
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != 0 {
		t.Errorf("succeeded migration must not requeue, got %s", res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionTrue, reasonStorageMigrationSucceeded)
}

// C5 (vacuous): a cluster with zero stored MCPServers still reports Succeeded;
// there is no distinct "nothing to migrate" branch.
func TestReconcileStorageMigration_VacuousSuccess(t *testing.T) {
	dyn := newStorageMigrationDynamicClient(newSVM(svmCondition(svmConditionSucceeded, "True", "")))
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	r.reconcileStorageMigration(context.Background(), cr, cm)

	if !storageMigrationSucceeded(cr) {
		t.Error("vacuous (zero-object) success must still assert the completion signal")
	}
}

// --- US2: environment-dependent failure classification (rows C2, C6, C7) ---

// C2: the migration.k8s.io API is not served (migrator absent) -> Pending, and
// no dynamic client call is attempted.
func TestReconcileStorageMigration_PendingWhenAPIAbsent(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, false)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue after %s, got %s", storageMigrationRequeueDelay, res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationPending)
	if len(dyn.Actions()) != 0 {
		t.Errorf("must not touch the dynamic client when the API is absent, got %v", dyn.Actions())
	}
}

func TestReconcileStorageMigration_WaitsForV1Storage(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	r := newStorageMigrationReconciler(dyn, true)
	crd := &extv1.CustomResourceDefinition{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "mcpservers.mcp.x-k8s.io"}, crd); err != nil {
		t.Fatal(err)
	}
	crd.Spec.Versions[0].Storage = false
	crd.Spec.Versions[1].Storage = true
	if err := r.Update(context.Background(), crd); err != nil {
		t.Fatal(err)
	}
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)
	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue while v1 is not storage, got %s", res.RequeueAfter)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationPending)
	if got := countStorageMigrationVerb(dyn, "create"); got != 0 {
		t.Errorf("created migration before v1 became storage: %d", got)
	}

	crd.Spec.Versions[0].Storage = true
	crd.Spec.Versions[1].Storage = false
	if err := r.Update(context.Background(), crd); err != nil {
		t.Fatal(err)
	}
	r.reconcileStorageMigration(context.Background(), cr, cm)
	if got := countStorageMigrationVerb(dyn, "create"); got != 1 {
		t.Errorf("expected migration after v1 became storage, got %d creates", got)
	}
}

func TestReconcileStorageMigration_CRDReadErrorHasCheckReason(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	r := newStorageMigrationReconciler(dyn, true)
	r.Client = fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("CRD read denied")
		},
	}).Build()
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)
	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected retry after CRD read error, got %s", res.RequeueAfter)
	}
	condition := assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageVersionCheckFailed)
	if !strings.Contains(condition.Message, "CRD read denied") {
		t.Errorf("condition message does not identify the read error: %q", condition.Message)
	}
	if got := countStorageMigrationVerb(dyn, "create"); got != 0 {
		t.Errorf("created migration after CRD check failed: %d", got)
	}
}

// C6: the migrator reports Failed=True -> delete the terminal migration and
// recreate a fresh one in the same reconcile (self-heal), within the budget.
func TestReconcileStorageMigration_FailedRecreatesForRetry(t *testing.T) {
	const msg = "conversion webhook for mcpservers.mcp.x-k8s.io refused connection"
	dyn := newStorageMigrationDynamicClient(newSVM(svmCondition(svmConditionFailed, "True", msg)))
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue after %s, got %s", storageMigrationRequeueDelay, res.RequeueAfter)
	}
	// The terminal migration is deleted and a fresh one recreated in the same
	// reconcile, so it is Running again and still present.
	if got := countStorageMigrationVerb(dyn, "delete"); got != 1 {
		t.Errorf("expected the failed migration to be deleted once, got %d deletes", got)
	}
	if got := countStorageMigrationVerb(dyn, "create"); got != 1 {
		t.Errorf("expected a fresh migration to be recreated once, got %d creates", got)
	}
	assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationRunning)
	if !storageMigrationExists(t, dyn) {
		t.Error("expected a fresh migration to have been recreated")
	}
	// The recreated migration carries the incremented attempt so the budget holds.
	obj, err := dyn.Resource(storageVersionMigrationGVR).Get(context.Background(), storageMigrationName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting recreated migration: %v", err)
	}
	if got := storageMigrationAttempt(obj); got != 1 {
		t.Errorf("expected recreated migration to carry attempt 1, got %d", got)
	}
}

// C6 (bound): once the retry budget is spent, a persistently failing migration
// is left in place and surfaced as needing manual intervention - no more churn.
func TestReconcileStorageMigration_GivesUpAfterMaxRetries(t *testing.T) {
	const msg = "conversion webhook permanently unavailable"
	failed := withStorageMigrationAttempt(newSVM(svmCondition(svmConditionFailed, "True", msg)), maxStorageMigrationRetries)
	dyn := newStorageMigrationDynamicClient(failed)
	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != 0 {
		t.Errorf("expected no requeue once the retry budget is spent, got %s", res.RequeueAfter)
	}
	if got := countStorageMigrationVerb(dyn, "delete"); got != 0 {
		t.Errorf("expected no delete after giving up, got %d", got)
	}
	if got := countStorageMigrationVerb(dyn, "create"); got != 0 {
		t.Errorf("expected no recreate after giving up, got %d", got)
	}
	c := assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationFailed)
	if !strings.Contains(c.Message, msg) || !strings.Contains(c.Message, "manual intervention") {
		t.Errorf("expected the migrator message and a manual-intervention note in %q", c.Message)
	}
	if !storageMigrationExists(t, dyn) {
		t.Error("expected the terminal migration to be left in place as evidence")
	}
}

// C7: an unexpected API error -> Failed, self-heals on the next requeue.
func TestReconcileStorageMigration_UnexpectedErrorFails(t *testing.T) {
	dyn := newStorageMigrationDynamicClient()
	dyn.PrependReactor("get", "storageversionmigrations", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcdserver: request timed out")
	})

	cr := newTestCR()
	cm := v1alpha1.NewConditionsManager(cr, cr.Generation)

	r := newStorageMigrationReconciler(dyn, true)
	res := r.reconcileStorageMigration(context.Background(), cr, cm)

	if res.RequeueAfter != storageMigrationRequeueDelay {
		t.Errorf("expected requeue after %s, got %s", storageMigrationRequeueDelay, res.RequeueAfter)
	}
	c := assertMigrationCondition(t, cr, metav1.ConditionFalse, reasonStorageMigrationFailed)
	if c.Message != "etcdserver: request timed out" {
		t.Errorf("expected the raw error as message, got %q", c.Message)
	}
}

// --- US3: completion signal + readiness independence (FR-007, FR-008) ---

// The completion signal is asserted only when the migration has succeeded, so
// the (out-of-scope) v1alpha1-removal step can never proceed prematurely.
func TestStorageMigrationSucceeded_OnlyOnSuccess(t *testing.T) {
	cases := []struct {
		name  string
		apply func(cm *v1alpha1.ConditionsManager)
		want  bool
	}{
		{"absent", func(*v1alpha1.ConditionsManager) {}, false},
		{"pending", func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationPending, "x")
		}, false},
		{"running", func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationRunning, "x")
		}, false},
		{"failed", func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationFailed, "x")
		}, false},
		{"succeeded", func(cm *v1alpha1.ConditionsManager) {
			cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationSucceeded)
		}, true},
		{"legacy v1beta1 success", func(cm *v1alpha1.ConditionsManager) {
			cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, "StorageMigrationSucceeded")
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cr := newTestCR()
			cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
			tc.apply(cm)

			if got := storageMigrationSucceeded(cr); got != tc.want {
				t.Errorf("storageMigrationSucceeded() = %v, want %v", got, tc.want)
			}
			if got := storageMigrationSettled(cr); got != tc.want {
				t.Errorf("storageMigrationSettled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The migration condition is excluded from AggregateReady: no migration state
// changes Ready / Degraded / ProvisioningSucceeded once the operand is
// available.
func TestStorageMigration_ReadinessIndependence(t *testing.T) {
	type readiness struct{ ready, degraded, provisioned *platformcommon.Condition }

	aggregate := func(apply func(cm *v1alpha1.ConditionsManager)) readiness {
		cr := newTestCR()
		cm := v1alpha1.NewConditionsManager(cr, cr.Generation)
		cm.MarkTrue(v1alpha1.ConditionMCPLifecycleOperatorAvailable)
		apply(cm)
		cm.AggregateReady()

		return readiness{
			ready:       findCondition(cr, string(platformcommon.ConditionTypeReady)),
			degraded:    findCondition(cr, string(platformcommon.ConditionTypeDegraded)),
			provisioned: findCondition(cr, string(platformcommon.ConditionTypeProvisioningSucceeded)),
		}
	}

	baseline := aggregate(func(*v1alpha1.ConditionsManager) {})

	states := map[string]func(cm *v1alpha1.ConditionsManager){
		"succeeded": func(cm *v1alpha1.ConditionsManager) {
			cm.MarkTrueWithReason(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationSucceeded)
		},
		"pending": func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationPending, "x")
		},
		"running": func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationRunning, "x")
		},
		"failed": func(cm *v1alpha1.ConditionsManager) {
			cm.MarkFalse(v1alpha1.ConditionMCPServerStorageMigrated, reasonStorageMigrationFailed, "x")
		},
	}

	for name, apply := range states {
		t.Run(name, func(t *testing.T) {
			got := aggregate(apply)
			assertSameStatus(t, "Ready", baseline.ready, got.ready)
			assertSameStatus(t, "Degraded", baseline.degraded, got.degraded)
			assertSameStatus(t, "ProvisioningSucceeded", baseline.provisioned, got.provisioned)
		})
	}
}

func assertMigrationCondition(t *testing.T, cr *v1alpha1.MCPLifecycleOperator, status metav1.ConditionStatus, reason string) *platformcommon.Condition {
	t.Helper()
	c := findCondition(cr, v1alpha1.ConditionMCPServerStorageMigrated)
	if c == nil {
		t.Fatalf("condition %s not set", v1alpha1.ConditionMCPServerStorageMigrated)
	}
	if c.Status != status {
		t.Errorf("condition status = %s, want %s", c.Status, status)
	}
	if c.Reason != reason {
		t.Errorf("condition reason = %s, want %s", c.Reason, reason)
	}
	return c
}

func assertSameStatus(t *testing.T, label string, want, got *platformcommon.Condition) {
	t.Helper()
	if want == nil || got == nil {
		if want != got {
			t.Errorf("%s presence differs: baseline=%v migration-state=%v", label, want, got)
		}
		return
	}
	if want.Status != got.Status {
		t.Errorf("%s status changed with migration state: baseline=%s, got=%s", label, want.Status, got.Status)
	}
}
