package controller

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	nodesv1alpha1 "github.com/norseto/taint-remover/api/v1alpha1"
)

var unitTestScheme = runtime.NewScheme()

func init() {
	_ = corev1.AddToScheme(unitTestScheme)
	_ = nodesv1alpha1.AddToScheme(unitTestScheme)
}

type erroringClient struct {
	client.Client
	listErr  error
	getErr   error
	patchErr error
	listHook func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
}

type conflictingPatchClient struct {
	client.Client
	concurrentTaint           corev1.Taint
	patchCalls                int
	sawResourceVersionInPatch bool
}

func (c *conflictingPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.patchCalls++
	patchData, err := patch.Data(obj)
	if err != nil {
		return err
	}
	if bytes.Contains(patchData, []byte(`"resourceVersion"`)) {
		c.sawResourceVersionInPatch = true
	}
	if c.patchCalls == 1 {
		latest := &corev1.Node{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		latest.Spec.Taints = append(latest.Spec.Taints, c.concurrentTaint)
		if err := c.Client.Update(ctx, latest); err != nil {
			return err
		}
		return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(), errors.New("concurrent taint update"))
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c *erroringClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.listHook != nil {
		if err := c.listHook(ctx, list, opts...); err != nil {
			return err
		}
	}
	if c.listErr != nil {
		return c.listErr
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *erroringClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.getErr != nil {
		return c.getErr
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *erroringClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.patchErr != nil {
		return c.patchErr
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestReconcileReturnsErrorWhenGettingTaintsFails(t *testing.T) {
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).Build()
	c := &erroringClient{Client: baseClient, getErr: errors.New("get failure")}

	reconciler := &TaintRemoverReconciler{Client: c}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: "requested"}}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil {
		t.Fatalf("expected error when getting the requested taint remover fails")
	}
}

func TestReconcileReturnsWithoutTaints(t *testing.T) {
	remover := &nodesv1alpha1.TaintRemover{ObjectMeta: metav1.ObjectMeta{Name: "empty"}}
	reconciler := &TaintRemoverReconciler{Client: fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(remover).Build()}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: remover.Name}}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("did not expect error with no taints: %v", err)
	}
}

func TestReconcileHandlesNodeListError(t *testing.T) {
	remover := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "r"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(remover).Build()
	c := &erroringClient{Client: baseClient, listHook: func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		switch list.(type) {
		case *corev1.NodeList:
			return errors.New("node list failure")
		default:
			return nil
		}
	}}

	reconciler := &TaintRemoverReconciler{Client: c}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: remover.Name}}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil {
		t.Fatalf("expected error when node listing fails")
	}
}

func TestReconcilePatchError(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	remover := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy(), remover).Build()
	c := &erroringClient{Client: baseClient, patchErr: errors.New("patch failure")}

	reconciler := &TaintRemoverReconciler{Client: c}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: remover.Name}}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil {
		t.Fatalf("expected error when patching nodes fails")
	}
}

func TestReconcileOnlyUsesRequestedRemover(t *testing.T) {
	requestedTaint := corev1.Taint{Key: "requested", Effect: corev1.TaintEffectNoSchedule}
	otherTaint := corev1.Taint{Key: "other", Effect: corev1.TaintEffectNoExecute}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "target"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{requestedTaint, otherTaint}},
	}
	requested := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "requested"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{requestedTaint}},
	}
	other := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{otherTaint}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node, requested, other).Build()
	c := &erroringClient{Client: baseClient, listHook: func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		if _, ok := list.(*nodesv1alpha1.TaintRemoverList); ok {
			return errors.New("unexpected global taint remover list")
		}
		return nil
	}}

	reconciler := &TaintRemoverReconciler{Client: c}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: requested.Name}}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	updated := &corev1.Node{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Name: node.Name}, updated); err != nil {
		t.Fatalf("failed to fetch node: %v", err)
	}
	if len(updated.Spec.Taints) != 1 || updated.Spec.Taints[0].Key != otherTaint.Key {
		t.Fatalf("expected only the requested remover's taint to be removed, got %v", updated.Spec.Taints)
	}
}

func TestReconcileRejectsOversizedLegacyRemover(t *testing.T) {
	taints := make([]corev1.Taint, maxTaintsPerRemover+1)
	for i := range taints {
		taints[i] = corev1.Taint{Key: "oversized", Effect: corev1.TaintEffectNoSchedule}
	}
	remover := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "oversized"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: taints},
	}
	reconciler := &TaintRemoverReconciler{
		Client: &erroringClient{Client: fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(remover).Build(), listErr: errors.New("unexpected list")},
	}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: remover.Name}}

	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("oversized policy should stop before listing nodes, without retry: %v", err)
	}
}

func TestReconcileNodePropagatesGetError(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).Build()
	c := &erroringClient{Client: baseClient, getErr: errors.New("get failure")}

	r := &TaintRemoverReconciler{Client: c}
	if _, err := r.reconcileNode(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}}); err == nil {
		t.Fatalf("expected error when node retrieval fails")
	}
}

func TestReconcileNodePatchError(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "patch"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	remover := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "patch"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy(), remover).Build()
	c := &erroringClient{Client: baseClient, patchErr: errors.New("patch failure")}

	r := &TaintRemoverReconciler{Client: c}
	if _, err := r.reconcileNode(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}}); err == nil {
		t.Fatalf("expected error when patching node fails")
	}
}

func TestMakeNewTaintsForNodeHandlesNilAndRemovals(t *testing.T) {
	if taints, removed := makeNewTaintsForNode(nil, nil); taints != nil || removed {
		t.Fatalf("expected nil and false for nil target")
	}

	node := &corev1.Node{
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{Key: "k", Value: "v", Effect: corev1.TaintEffectNoSchedule}},
		},
	}
	target := []*corev1.Taint{{Key: "k", Value: "v", Effect: corev1.TaintEffectNoSchedule}}
	taints, removed := makeNewTaintsForNode(node, target)
	if !removed {
		t.Fatalf("expected taint removal to be reported")
	}
	if len(taints) != 0 {
		t.Fatalf("expected all taints removed, got %d", len(taints))
	}
}

func TestMakeNewTaintsForNodeNoMatches(t *testing.T) {
	node := &corev1.Node{
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "other", Effect: corev1.TaintEffectNoSchedule}}},
	}
	result, removed := makeNewTaintsForNode(node, []*corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}})
	if removed {
		t.Fatalf("expected no removals when taint does not exist")
	}
	if len(result) != 1 {
		t.Fatalf("expected taints to remain unchanged")
	}
}

func TestMakeNewTaintsForNodeMatchesKeyAndEffect(t *testing.T) {
	node := &corev1.Node{
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{
			{Key: "k", Value: "original", Effect: corev1.TaintEffectNoSchedule},
			{Key: "k", Value: "preserved", Effect: corev1.TaintEffectNoExecute},
		}},
	}
	targets := []*corev1.Taint{{Key: "k", Value: "different", Effect: corev1.TaintEffectNoSchedule}}

	result, removed := makeNewTaintsForNode(node, targets)
	if !removed {
		t.Fatalf("expected the matching key and effect to be removed")
	}
	if len(result) != 1 || result[0].Effect != corev1.TaintEffectNoExecute {
		t.Fatalf("expected the different effect to be preserved, got %v", result)
	}
}

func TestPatchNodesToRemoveTaintsContinuesOnError(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy()).Build()
	c := &erroringClient{Client: baseClient, patchErr: errors.New("patch failure")}

	removed, err := patchNodesToRemoveTaints(context.Background(), c, []*corev1.Node{node}, []*corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}})
	if err == nil {
		t.Fatalf("expected error to be returned when patching fails")
	}
	if removed != 0 {
		t.Fatalf("expected no nodes patched successfully, got %d", removed)
	}
}

func TestGetAllTaintsToRemoveDeduplicates(t *testing.T) {
	remover := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "tr"},
		Spec: nodesv1alpha1.TaintRemoverSpec{
			Taints: []corev1.Taint{
				{Key: "k", Effect: corev1.TaintEffectNoSchedule},
				{Key: "k", Effect: corev1.TaintEffectNoSchedule},
			},
		},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(remover).Build()

	taints, err := getAllTaintsToRemove(context.Background(), baseClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(taints) != 1 {
		t.Fatalf("expected duplicate taints to be coalesced, got %d", len(taints))
	}
}

func TestGetTaintedNodesFiltersAndErrors(t *testing.T) {
	nodeWith := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "with"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}}}
	nodeWithout := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "without"}}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(nodeWith, nodeWithout).Build()

	nodes, err := getTaintedNodes(context.Background(), baseClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "with" {
		t.Fatalf("expected only tainted node to be returned")
	}

	failingClient := &erroringClient{Client: baseClient, listErr: errors.New("list failure")}
	if _, err := getTaintedNodes(context.Background(), failingClient); err == nil {
		t.Fatalf("expected error when listing nodes fails")
	}
}

func TestNodeTaintChangePredicate(t *testing.T) {
	filter := nodeTaintChangePredicate()
	original := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "event"},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{Key: "existing", Effect: corev1.TaintEffectNoSchedule}},
		},
	}
	statusOnly := original.DeepCopy()
	statusOnly.Status.Conditions = []corev1.NodeCondition{{
		Type:   corev1.NodeReady,
		Status: corev1.ConditionTrue,
	}}

	if filter.Update(event.UpdateEvent{ObjectOld: original, ObjectNew: statusOnly}) {
		t.Fatal("expected status-only update to be filtered")
	}

	taintsChanged := statusOnly.DeepCopy()
	taintsChanged.Spec.Taints = append(taintsChanged.Spec.Taints, corev1.Taint{
		Key:    "new",
		Effect: corev1.TaintEffectNoExecute,
	})
	if !filter.Update(event.UpdateEvent{ObjectOld: statusOnly, ObjectNew: taintsChanged}) {
		t.Fatal("expected taint update to pass the filter")
	}
	if filter.Delete(event.DeleteEvent{Object: original}) || filter.Generic(event.GenericEvent{Object: original}) {
		t.Fatal("expected delete and generic Node events to be filtered")
	}
	if !filter.Create(event.CreateEvent{Object: original}) {
		t.Fatal("expected node creation to pass the filter")
	}
}

func TestPatchNodeReturnsPatchErrors(t *testing.T) {
	ctx := context.Background()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "patch-error"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	client := &erroringClient{
		Client:   fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy()).Build(),
		patchErr: errors.New("patch failure"),
	}

	if err := patchNode(ctx, client, node, []*corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}); err == nil {
		t.Fatalf("expected patch error to be returned")
	}
}

func TestPatchNodePreservesConcurrentTaint(t *testing.T) {
	targetTaint := corev1.Taint{Key: "remove", Effect: corev1.TaintEffectNoSchedule}
	protectedTaint := corev1.Taint{Key: "protected", Effect: corev1.TaintEffectNoExecute}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "concurrent", ResourceVersion: "1"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{targetTaint}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy()).Build()
	client := &conflictingPatchClient{Client: baseClient, concurrentTaint: protectedTaint}

	if err := patchNode(context.Background(), client, node, []*corev1.Taint{&targetTaint}); err != nil {
		t.Fatalf("unexpected error resolving patch conflict: %v", err)
	}
	if client.patchCalls != 2 {
		t.Fatalf("expected one conflict retry, got %d patch calls", client.patchCalls)
	}
	if !client.sawResourceVersionInPatch {
		t.Fatalf("expected optimistic-lock patch to include resourceVersion")
	}

	updated := &corev1.Node{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Name: node.Name}, updated); err != nil {
		t.Fatalf("failed to fetch node: %v", err)
	}
	if len(updated.Spec.Taints) != 1 || updated.Spec.Taints[0] != protectedTaint {
		t.Fatalf("expected only concurrent protection taint to remain, got %#v", updated.Spec.Taints)
	}
}

func TestReconcileDeletedNode(t *testing.T) {
	r := &TaintRemoverReconciler{Client: fake.NewClientBuilder().WithScheme(unitTestScheme).Build()}
	result, err := r.reconcileNode(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "deleted"}})
	if err != nil || !result.IsZero() {
		t.Fatalf("unexpected retry for deleted Node: %v, %v", result, err)
	}
}

func TestReconcileNodeNoTaints(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "without"}}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node).Build()

	r := &TaintRemoverReconciler{Client: baseClient}
	if _, err := r.reconcileNode(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}}); err != nil {
		t.Fatalf("did not expect error when node has no taints: %v", err)
	}
}

func TestReconcileNodeProcessesOnlyRequestedNodeAndValidPolicies(t *testing.T) {
	ctx := context.Background()
	target := corev1.Taint{Key: "spot", Effect: corev1.TaintEffectNoSchedule}
	protected := corev1.Taint{Key: "protected", Effect: corev1.TaintEffectNoExecute}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{target, protected}},
	}
	other := node.DeepCopy()
	other.Name = "worker-2"
	valid := &nodesv1alpha1.TaintRemover{
		ObjectMeta: metav1.ObjectMeta{Name: "spot-policy"},
		Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{target}},
	}
	legacy := &nodesv1alpha1.TaintRemover{ObjectMeta: metav1.ObjectMeta{Name: node.Name}}
	for range maxTaintsPerRemover + 1 {
		legacy.Spec.Taints = append(legacy.Spec.Taints, protected)
	}
	c := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node, other, valid, legacy).Build()
	r := &TaintRemoverReconciler{Client: &erroringClient{Client: c, listHook: func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		if _, ok := list.(*corev1.NodeList); ok {
			return errors.New("Node events must not scan all nodes")
		}
		return nil
	}}}
	if _, err := r.reconcileNode(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]corev1.Taint{node.Name: {protected}, other.Name: {target, protected}} {
		updated := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: name}, updated); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(updated.Spec.Taints, want) {
			t.Errorf("%s: got taints %v, want %v", name, updated.Spec.Taints, want)
		}
	}
}

func TestPatchNodesToRemoveTaintsSuccess(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "patched", ResourceVersion: "1"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}},
	}
	baseClient := fake.NewClientBuilder().WithScheme(unitTestScheme).WithObjects(node.DeepCopy()).Build()

	removed, err := patchNodesToRemoveTaints(context.Background(), baseClient, []*corev1.Node{node}, []*corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected one node to be patched, got %d", removed)
	}

	// Verify taint removed in cluster
	updated := &corev1.Node{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Name: "patched"}, updated); err != nil {
		t.Fatalf("failed to fetch node: %v", err)
	}
	for _, tnt := range updated.Spec.Taints {
		if tnt.Key == "k" {
			t.Fatalf("expected taint to be removed")
		}
	}
}
