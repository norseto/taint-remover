/*
MIT License

Copyright (c) 2023-2025 Norihiro Seto

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package controller

import (
	"context"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controlleroptions "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	nodesv1alpha1 "github.com/norseto/taint-remover/api/v1alpha1"
)

// TaintRemoverReconciler reconciles a TaintRemover object
type TaintRemoverReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// maxTaintsPerRemover must match the CRD validation limit.
const maxTaintsPerRemover = 32

type taintIdentity struct {
	key    string
	effect corev1.TaintEffect
}

//+kubebuilder:rbac:groups=nodes.peppy-ratio.dev,resources=taintremovers,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.16.0/pkg/reconcile
func (r *TaintRemoverReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	remover := &nodesv1alpha1.TaintRemover{}
	if err := r.Get(ctx, req.NamespacedName, remover); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if len(remover.Spec.Taints) > maxTaintsPerRemover {
		logger.Info("Skipping oversized TaintRemover", "name", remover.Name, "taints", len(remover.Spec.Taints), "limit", maxTaintsPerRemover)
		return ctrl.Result{}, nil
	}
	if len(remover.Spec.Taints) == 0 {
		return ctrl.Result{}, nil
	}
	taints := ConvertToPointerArray(remover.Spec.Taints)

	nodes, err := getTaintedNodes(ctx, r.Client)
	if err != nil {
		logger.Error(err, "Failed to get nodes")
		return ctrl.Result{}, err
	}
	if len(nodes) < 1 {
		return reconcile.Result{}, nil
	}
	logger.V(1).Info("Got nodes", "tainted nodes", len(nodes))
	removed, err := patchNodesToRemoveTaints(ctx, r.Client, nodes, taints)
	if err != nil {
		logger.Error(err, "Failed to remove taints")
	}
	logger.V(1).Info("removed taints", "removed", removed)

	return ctrl.Result{}, err
}

// SetupWithManager sets up the controller with the Manager.
func (r *TaintRemoverReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&nodesv1alpha1.TaintRemover{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r); err != nil {
		return err
	}

	// A separate queue keeps Node and policy requests distinct even when names match.
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Node{}, builder.WithPredicates(nodeTaintChangePredicate())).
		WithOptions(controlleroptions.Options{
			MaxConcurrentReconciles: 1,
			RateLimiter:             workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
		}).
		Complete(reconcile.Func(r.reconcileNode))
}

func nodeTaintChangePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(evt event.UpdateEvent) bool {
			oldNode, oldOK := evt.ObjectOld.(*corev1.Node)
			newNode, newOK := evt.ObjectNew.(*corev1.Node)
			return oldOK && newOK && !reflect.DeepEqual(oldNode.Spec.Taints, newNode.Spec.Taints)
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func (r *TaintRemoverReconciler) reconcileNode(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	node := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if len(node.Spec.Taints) == 0 {
		return ctrl.Result{}, nil
	}
	taints, err := getAllTaintsToRemove(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	_, err = patchNodesToRemoveTaints(ctx, r.Client, []*corev1.Node{node}, taints)
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// getAllTaintsToRemove retrieves the list of taints from the TaintRemover objects in the cluster.
func getAllTaintsToRemove(ctx context.Context, c client.Client) ([]*corev1.Taint, error) {
	logger := log.FromContext(ctx)

	removers := &nodesv1alpha1.TaintRemoverList{}
	err := c.List(ctx, removers)
	if err != nil {
		logger.Error(err, "Failed to get Remover")
		return nil, err
	}
	if len(removers.Items) < 1 {
		return nil, nil
	}

	uniqueTaintKeys := sets.New[taintIdentity]()
	var taints []corev1.Taint

	for i := range removers.Items {
		remover := &removers.Items[i]
		if len(remover.Spec.Taints) > maxTaintsPerRemover {
			continue
		}
		for _, taint := range remover.Spec.Taints {
			identity := taintIdentity{key: taint.Key, effect: taint.Effect}
			if uniqueTaintKeys.Has(identity) {
				continue
			}
			uniqueTaintKeys.Insert(identity)
			taints = append(taints, taint)
		}
	}

	return ConvertToPointerArray(taints), nil
}

// ConvertToPointerArray converts a slice of type T to a slice of pointers to T
func ConvertToPointerArray[T any](arr []T) []*T {
	result := make([]*T, len(arr))
	for i := range arr {
		result[i] = &arr[i]
	}
	return result
}

// getTaintedNodes retrieves a list of nodes that have taints applied.
// It queries the cluster for all nodes and checks if each node has any taints.
// If a node has taints, it adds a deep copy of the node to the list of target nodes.
//
// This function returns the list of target nodes and an error, if any.
// If the cluster query fails, it returns a nil slice of nodes and the error.
func getTaintedNodes(ctx context.Context, c client.Client) ([]*corev1.Node, error) {
	var nodes []*corev1.Node

	list := &corev1.NodeList{}
	err := c.List(ctx, list)
	if err != nil {
		return nil, err
	}

	for _, v := range list.Items {
		if len(v.Spec.Taints) > 0 {
			nodes = append(nodes, v.DeepCopy())
		}
	}

	return nodes, err
}

// patchNodesToRemoveTaints applies patches to target nodes to remove the specified taints.
// It processes all nodes even if errors occur for some, returning the last encountered error.
func patchNodesToRemoveTaints(ctx context.Context, c client.Client, nodes []*corev1.Node, taints []*corev1.Taint) (int, error) {
	logger := log.FromContext(ctx)
	removed := 0
	var lastErr error // Keep track of the last error encountered

	for _, node := range nodes {
		if _, needPatch := makeNewTaintsForNode(node, taints); !needPatch {
			continue
		}
		logger.Info("Removing taints from node", "node", node.Name)
		if err := patchNode(ctx, c, node, taints); err != nil {
			logger.Error(err, "Failed to patch node", "node", node.Name)
			lastErr = err // Store the error and continue
			// Continue processing other nodes, but ensure we return the error
			// at the end so the reconcile loop retries.
			continue
		}
		removed++
	}
	// Return the number of nodes successfully patched and the last error encountered (if any)
	return removed, lastErr
}

// makeNewTaintsForNode removes the specified taints from the target node.
// It returns the updated list of taints after removing the specified taints,
// as well as a boolean indicating whether any taints were removed.
func makeNewTaintsForNode(target *corev1.Node, taints []*corev1.Taint) ([]corev1.Taint, bool) {
	if target == nil {
		return nil, false
	}
	taintsToRemove := sets.New[taintIdentity]()
	for _, taint := range taints {
		if taint == nil {
			continue
		}
		taintsToRemove.Insert(taintIdentity{key: taint.Key, effect: taint.Effect})
	}

	nodeTaints := make([]corev1.Taint, 0, len(target.Spec.Taints))
	deleted := false
	for _, taint := range target.Spec.Taints {
		identity := taintIdentity{key: taint.Key, effect: taint.Effect}
		if taintsToRemove.Has(identity) {
			deleted = true
			continue
		}
		nodeTaints = append(nodeTaints, taint)
	}
	return nodeTaints, deleted
}

// patchNode removes the specified taints using the latest version of the node.
func patchNode(ctx context.Context, c client.Client, node *corev1.Node, taints []*corev1.Taint) error {
	logger := log.FromContext(ctx)
	key := types.NamespacedName{Name: node.Name}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &corev1.Node{}
		if err := c.Get(ctx, key, current); err != nil {
			return err
		}

		newTaints, needPatch := makeNewTaintsForNode(current, taints)
		if !needPatch {
			return nil
		}

		updated := current.DeepCopy()
		updated.Spec.Taints = newTaints
		patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
		logger.Info("Apply node patch", "node", current.Name, "resourceVersion", current.ResourceVersion)
		return c.Patch(ctx, updated, patch)
	})
}
