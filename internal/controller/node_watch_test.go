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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	nodesv1alpha1 "github.com/norseto/taint-remover/api/v1alpha1"
)

var _ = Describe("Controller watches", func() {
	It("removes a taint when the policy is created and when the Node is tainted again", func(ctx SpecContext) {
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  k8sClient.Scheme(),
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())
		r := &TaintRemoverReconciler{Client: mgr.GetClient()}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(runCtx) }()
		defer func() {
			cancel()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		}()
		Expect(mgr.GetCache().WaitForCacheSync(runCtx)).To(BeTrue())

		target := corev1.Taint{Key: "spot", Effect: corev1.TaintEffectNoSchedule}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{target}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), node)
		rule := &nodesv1alpha1.TaintRemover{
			ObjectMeta: metav1.ObjectMeta{Name: "spot-policy"},
			Spec:       nodesv1alpha1.TaintRemoverSpec{Taints: []corev1.Taint{target}},
		}
		Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), rule)
		expectTargetRemoved := func() {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
				g.Expect(node.Spec.Taints).NotTo(ContainElement(target))
			}, 10*time.Second).Should(Succeed())
		}
		expectTargetRemoved()
		node.Spec.Taints = append(node.Spec.Taints, target)
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		expectTargetRemoved()
	}, SpecTimeout(45*time.Second))

	It("admits 32 rules and rejects a 33rd rule", func(ctx SpecContext) {
		rule := &nodesv1alpha1.TaintRemover{ObjectMeta: metav1.ObjectMeta{Name: "limit-test"}}
		taint := corev1.Taint{Key: "spot", Effect: corev1.TaintEffectNoSchedule}
		for range 32 {
			rule.Spec.Taints = append(rule.Spec.Taints, taint)
		}
		Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), rule)
		rule.Spec.Taints = append(rule.Spec.Taints, taint)
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, rule))).To(BeTrue())
	})
})
