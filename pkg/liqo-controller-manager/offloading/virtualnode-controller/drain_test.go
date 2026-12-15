// Copyright 2019-2026 The Liqo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package virtualnodectrl

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/liqotech/liqo/pkg/utils/indexer"
)

var _ = Describe("Drain remote cleanup", func() {
	const (
		nodeName  = "virtual-node"
		namespace = "default"
	)

	var (
		testCtx    context.Context
		testCancel context.CancelFunc
		testScheme *runtime.Scheme
		pod        *corev1.Pod
		cl         client.Client
	)

	BeforeEach(func() {
		testCtx, testCancel = context.WithTimeout(context.Background(), time.Second)
		testScheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(testScheme)).To(Succeed())
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "daemonset-pod", Namespace: namespace, UID: types.UID("daemonset-pod-uid"),
				Labels:          map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
				OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "daemonset"}},
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
	})

	AfterEach(func() {
		testCancel()
	})

	It("separates eviction candidates from daemonset and mirror pods", func() {
		regular := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "regular-pod", Namespace: namespace, UID: types.UID("regular-pod-uid"),
				Labels: map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
		mirror := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mirror-pod", Namespace: namespace, UID: types.UID("mirror-pod-uid"),
				Labels:      map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
				Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "mirror"},
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
		cl = controllerfake.NewClientBuilder().WithScheme(testScheme).
			WithIndex(&corev1.Pod{}, indexer.FieldNodeNameFromPod, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).WithObjects(regular, pod, mirror).Build()

		podsToEvict, podsToCleanup, err := getPodsForDeletion(testCtx, cl,
			&offloadingv1beta1.VirtualNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		Expect(err).NotTo(HaveOccurred())
		Expect(podsToEvict.Items).To(HaveLen(1))
		Expect(podsToEvict.Items[0].Name).To(Equal("regular-pod"))
		Expect(podsToCleanup.Items).To(ConsistOf(
			WithTransform(func(pod corev1.Pod) string { return pod.Name }, Equal("daemonset-pod")),
			WithTransform(func(pod corev1.Pod) string { return pod.Name }, Equal("mirror-pod")),
		))
	})

	It("requests cleanup and waits for its completion annotation", func() {
		cl = controllerfake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
		pods := &corev1.PodList{Items: []corev1.Pod{*pod}}

		Expect(requestShadowPodCleanup(testCtx, cl, pods)).To(Succeed())
		Expect(cl.Get(testCtx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		Expect(pod.Annotations).To(HaveKeyWithValue(consts.ShadowPodCleanupRequestedAnnotationKey,
			consts.ShadowPodCleanupAnnotationValueTrue))

		pod.Annotations[consts.ShadowPodCleanupCompletedAnnotationKey] = consts.ShadowPodCleanupAnnotationValueTrue
		Expect(cl.Update(testCtx, pod)).To(Succeed())
		Expect(waitPodsForShadowPodCleanup(testCtx, cl, pods)).To(Succeed())
	})

	It("returns an error when a pod disappears before acknowledgment", func() {
		cl = controllerfake.NewClientBuilder().WithScheme(testScheme).Build()
		pods := &corev1.PodList{Items: []corev1.Pod{*pod}}

		err := waitPodsForShadowPodCleanup(testCtx, cl, pods)
		Expect(err).To(MatchError(ContainSubstring("disappeared before remote cleanup acknowledgment")))
	})

	It("returns an error when a pod is recreated before acknowledgment", func() {
		replacement := pod.DeepCopy()
		replacement.UID = types.UID("replacement-pod-uid")
		cl = controllerfake.NewClientBuilder().WithScheme(testScheme).WithObjects(replacement).Build()
		pods := &corev1.PodList{Items: []corev1.Pod{*pod}}

		err := waitPodsForShadowPodCleanup(testCtx, cl, pods)
		Expect(err).To(MatchError(ContainSubstring("was recreated before remote cleanup acknowledgment")))
	})

	It("returns an error when the cleanup wait is canceled", func() {
		cl = controllerfake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
		pods := &corev1.PodList{Items: []corev1.Pod{*pod}}
		cancelCtx, cancel := context.WithCancel(testCtx)
		cancel()

		err := waitPodsForShadowPodCleanup(cancelCtx, cl, pods)
		Expect(err).To(MatchError(ContainSubstring("context canceled")))
	})
})
